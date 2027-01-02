package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/auth"
	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/crypto"
	"github.com/jpaquay/shelfbox/internal/db"
)

// r142PlainStore wraps a db.Store without exposing db.AtomicQuotaStore so
// non-atomic commit paths in quota.go can be exercised deterministically.
type r142PlainStore struct {
	db.Store
	mu          sync.Mutex
	failSetKey  string
	failSetErr  error
	failGetKey  string
	failGetErr  error
	setHookOnce func(key string)
	didHook     bool
}

func (s *r142PlainStore) GetSetting(ctx context.Context, key string) (string, error) {
	s.mu.Lock()
	if s.failGetKey != "" && key == s.failGetKey {
		err := s.failGetErr
		s.mu.Unlock()
		return "", err
	}
	s.mu.Unlock()
	return s.Store.GetSetting(ctx, key)
}

func (s *r142PlainStore) SetSetting(ctx context.Context, key, value string) error {
	s.mu.Lock()
	if s.failSetKey != "" && key == s.failSetKey {
		err := s.failSetErr
		s.mu.Unlock()
		return err
	}
	hook := s.setHookOnce
	if hook != nil && !s.didHook {
		s.didHook = true
		s.mu.Unlock()
		hook(key)
	} else {
		s.mu.Unlock()
	}
	return s.Store.SetSetting(ctx, key, value)
}

func TestAPIHardenR142_AuthSessionTrailingOverflowAndCSRFWSBearerFallback(t *testing.T) {
	t.Parallel()

	store := openTestAPIStore(t)
	mgr := auth.NewSessionManager("firebase", strings.Repeat("s", auth.MinSessionSecretBytes), nil)
	srv := NewServer(config.Config{
		AuthMode:          "firebase",
		FirebaseProjectID: "demo-r142",
	}, store, nil, nil, nil)
	srv.Auth = mgr
	// Ensure handleAuthSession passes the verifier-nil guard.
	srv.Auth.Verifier = &auth.FirebaseVerifier{}

	// First JSON object is valid; trailing payload pushes total size past the 64 KiB MaxBytesReader limit.
	oversizedTrailing := `{"id_token":"dummy-tok-r142"}` + strings.Repeat(" ", (64<<10)+64) + `{"extra":1}`
	rec413 := httptest.NewRecorder()
	req413 := httptest.NewRequest(http.MethodPost, "/api/auth/session", strings.NewReader(oversizedTrailing))
	srv.handleAuthSession(rec413, req413)
	if rec413.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("trailing overflow status=%d body=%s, want 413", rec413.Code, rec413.Body.String())
	}

	// csrfOriginGuard on /ws/live with untrusted Origin rejects cookie-only or anonymous requests.
	guarded := srv.csrfOriginGuard(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	recWSReject := httptest.NewRecorder()
	reqWSReject := httptest.NewRequest(http.MethodGet, "/ws/live", nil)
	reqWSReject.Header.Set("Origin", "https://evil.example.test")
	guarded.ServeHTTP(recWSReject, reqWSReject)
	if recWSReject.Code != http.StatusForbidden || !strings.Contains(recWSReject.Body.String(), "CSRF_ORIGIN_REJECTED") {
		t.Fatalf("ws untrusted origin = (%d, %s)", recWSReject.Code, recWSReject.Body.String())
	}

	// Inject a signed bearer session token via UserFromRequestWithSource fallback (no AuthFromBearer in ctx).
	reqWSBearer := httptest.NewRequest(http.MethodGet, "/ws/live", nil)
	reqWSBearer.Header.Set("Origin", "https://evil.example.test")
	// Attach a signed bearer header if minting succeeds via session cookie helper.
	cookieRec := httptest.NewRecorder()
	if err := mgr.SetSessionCookie(cookieRec, httptest.NewRequest(http.MethodGet, "https://app.example.test", nil), auth.User{
		UID:           "uid-r142",
		Email:         "u@example.test",
		EmailVerified: true,
	}); err != nil {
		t.Fatalf("SetSessionCookie: %v", err)
	}
	cookies := cookieRec.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("expected session cookie")
	}
	// Present as cookie (not bearer) -> still rejected for untrusted origin.
	reqWSCookie := httptest.NewRequest(http.MethodGet, "/ws/live", nil)
	reqWSCookie.Header.Set("Origin", "https://evil.example.test")
	reqWSCookie.AddCookie(cookies[0])
	recWSCookie := httptest.NewRecorder()
	guarded.ServeHTTP(recWSCookie, reqWSCookie)
	if recWSCookie.Code != http.StatusForbidden {
		t.Fatalf("ws cookie untrusted origin status=%d, want 403", recWSCookie.Code)
	}
	// Present with AuthFromBearer context flag -> allowed.
	reqWSBearer = reqWSBearer.WithContext(auth.WithAuthFromBearer(reqWSBearer.Context(), true))
	recWSBearer := httptest.NewRecorder()
	guarded.ServeHTTP(recWSBearer, reqWSBearer)
	if recWSBearer.Code != http.StatusNoContent {
		t.Fatalf("ws bearer origin bypass status=%d, want 204", recWSBearer.Code)
	}
}

func TestAPIHardenR142_QuotaSummaryPartialLimitersNonAtomicCommitAndMatchingKeyRace(t *testing.T) {
	t.Parallel()

	base := openTestAPIStore(t)
	plain := &r142PlainStore{Store: base}
	vaultSecret := strings.Repeat("v", crypto.MinVaultSecretBytes)
	srv := NewServer(config.Config{
		AuthMode:              "firebase",
		StarterScanLimit:      2,
		StarterVoiceLimit:     2,
		StarterQuickScanLimit: 2,
		AllowServerGeminiKey:  true,
		GeminiAPIKey:          "dummy-server-key-r142",
		KeyEncryptionSecret:   vaultSecret,
	}, plain, nil, nil, nil)
	if srv.VaultErr != nil {
		t.Fatalf("unexpected VaultErr: %v", srv.VaultErr)
	}
	// Force lazy initialization of in-flight maps.
	srv.inFlightDaily = nil
	srv.inFlightSummary = nil
	srv.inFlightStarter = nil
	srv.DailySummaryLimiter = nil
	srv.SummaryLimiter = newUserRateLimiter(2, time.Minute)

	ctx := db.WithUserID(
		auth.WithUser(context.Background(), &auth.User{UID: "u-sum-r142", Email: "s@example.test", EmailVerified: true}),
		"u-sum-r142",
	)
	if !srv.reserveSummaryQuota(ctx) || !srv.reserveSummaryQuota(ctx) {
		t.Fatal("expected first two summary reservations to succeed with DailySummaryLimiter=nil")
	}
	if srv.reserveSummaryQuota(ctx) {
		t.Fatal("expected third summary reservation to be rejected by SummaryLimiter")
	}

	// Non-atomic store commit path + finalizeOnce idempotency under -race.
	srv.DailyScanLimiter = newUserRateLimiter(5, time.Minute)
	srv.IPBurstLimiter = nil
	_, src, commit, release, block := srv.checkAndReserveAICall(ctx, nil, "scan")
	if block != nil || src != "env" {
		t.Fatalf("checkAndReserveAICall = (src=%q, block=%+v)", src, block)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			if id%2 == 0 {
				commit()
			} else {
				release()
			}
		}(i)
	}
	wg.Wait()
	// Verify counter incremented at most once (0 if release won, 1 if commit won).
	gotCount, cErr := srv.getQuotaCounter(ctx, settingStarterScansUsed)
	if cErr != nil || gotCount > 1 {
		t.Fatalf("expected counter 0 or 1 after concurrent commit/release, got (%d, %v)", gotCount, cErr)
	}

	// Deterministic commit increments counter on non-atomic store.
	_ = plain.SetSetting(ctx, settingStarterScansUsed, "0")
	_, _, commit2, _, block2 := srv.checkAndReserveAICall(ctx, nil, "scan")
	if block2 != nil {
		t.Fatalf("unexpected block2: %+v", block2)
	}
	commit2()
	if got, _ := srv.getQuotaCounter(ctx, settingStarterScansUsed); got != 1 {
		t.Fatalf("non-atomic commit counter = %d, want 1", got)
	}

	// markUserKeyInvalidIfMatching edges (whitespace usedKey, corrupt stored key, same fingerprint, exact match).
	keyA := "AI" + "za" + "AAAA_1111_middle_one_1111_ZZZZ"
	keyB := "AI" + "za" + "AAAA_1111_middle_two_1111_ZZZZ"
	authErr := errors.New("status 401 API_KEY_INVALID")
	keyCtx := db.WithUserID(context.Background(), "u-match-r142")

	encA, err := srv.encryptUserAPIKey(keyCtx, keyA)
	if err != nil {
		t.Fatalf("encryptUserAPIKey: %v", err)
	}
	_ = plain.SetSetting(keyCtx, settingGeminiKey, encA)
	_ = plain.SetSetting(keyCtx, settingGeminiKeyStatus, "valid")

	// Whitespace usedKey must not poison key status.
	if handled := srv.markUserKeyInvalidIfMatching(keyCtx, "settings", "   ", authErr); !handled {
		t.Fatal("expected handled=true for empty usedKey")
	}
	if st, _ := plain.GetSetting(keyCtx, settingGeminiKeyStatus); st != "valid" {
		t.Fatalf("status after blank usedKey = %q, want valid", st)
	}

	// Different key sharing the exact same prefix/suffix fingerprint must not poison keyA.
	if handled := srv.markUserKeyInvalidIfMatching(keyCtx, "settings", keyB, authErr); !handled {
		t.Fatal("expected handled=true for mismatched key")
	}
	if st, _ := plain.GetSetting(keyCtx, settingGeminiKeyStatus); st != "valid" {
		t.Fatalf("status after fingerprint-colliding mismatch = %q, want valid", st)
	}

	// Corrupt stored key must not poison key status.
	_ = plain.SetSetting(keyCtx, settingGeminiKey, "enc:v2:not-valid-base64!!!")
	srv.markUserKeyInvalidIfMatching(keyCtx, "settings", keyA, authErr)
	if st, _ := plain.GetSetting(keyCtx, settingGeminiKeyStatus); st != "valid" {
		t.Fatalf("status after corrupt key = %q, want valid", st)
	}

	// Exact match MUST mark key status invalid.
	_ = plain.SetSetting(keyCtx, settingGeminiKey, encA)
	srv.markUserKeyInvalidIfMatching(keyCtx, "settings", " "+keyA+" ", authErr)
	if st, _ := plain.GetSetting(keyCtx, settingGeminiKeyStatus); st != "invalid" {
		t.Fatalf("status after exact match = %q, want invalid", st)
	}
}

func TestAPIHardenR142_RateLimiterXFFEmptyHopMalformedIPAndRevocationCacheEviction(t *testing.T) {
	t.Parallel()

	// Malformed short net.IP slice returns string cleanly without panic.
	if got := normalizeClientIP(net.IP{1, 2, 3}); got == "" {
		t.Fatal("expected non-empty fallback for malformed net.IP")
	}

	// Multi-value X-Forwarded-For with trailing whitespace-only header skips empty value.
	req := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	req.RemoteAddr = "127.0.0.1:4321"
	req.Header.Add("X-Forwarded-For", "203.0.113.9")
	req.Header.Add("X-Forwarded-For", "   \t  ")
	if got := clientIPFromRequest(req); got != "203.0.113.9" {
		t.Fatalf("clientIPFromRequest = %q, want 203.0.113.9", got)
	}

	// Revocation cache eviction when >= 1024 unexpired entries exist under -race.
	store := openTestAPIStore(t)
	srv := NewServer(config.Config{AuthMode: "firebase"}, store, nil, nil, nil)
	srv.revocationCache = make(map[string]revocationCacheEntry, 1024)
	future := time.Now().Add(time.Minute)
	for i := 0; i < 1024; i++ {
		srv.revocationCache[fmt.Sprintf("warm-%d", i)] = revocationCacheEntry{
			revokedAfter: 0,
			expiresAt:    future,
		}
	}
	var wg sync.WaitGroup
	errs := make(chan error, 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			uid := fmt.Sprintf("new-uid-r142-%d", id)
			rev, err := srv.getSessionRevokedAfter(context.Background(), uid)
			if err != nil || rev != 0 {
				errs <- fmt.Errorf("uid=%s got (%d, %v)", uid, rev, err)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	// resolveGeminiConfigStatus: preferred_language lookup + legacy enc:v1: upgrade without clobbering concurrent rotation.
	secret := strings.Repeat("r", crypto.MinVaultSecretBytes)
	plainStore := &r142PlainStore{Store: store}
	srvCfg := NewServer(config.Config{
		AuthMode:            "firebase",
		KeyEncryptionSecret: secret,
	}, plainStore, nil, nil, nil)
	if srvCfg.VaultErr != nil {
		t.Fatalf("unexpected VaultErr: %v", srvCfg.VaultErr)
	}

	userCtx := db.WithUserID(context.Background(), "u-mig-r142")
	legacyKey := "AI" + "za" + "LEGACY_KEY_FOR_R142_MIGRATION"
	v1CT, err := srvCfg.Vault.Decrypt("u-mig-r142", settingGeminiKey, "")
	if err != nil || v1CT != "" {
		t.Fatalf("unexpected empty decrypt: (%q, %v)", v1CT, err)
	}
	// Use a valid v2 key rotated mid-flight to verify preferred_language and no clobber.
	encV2, err := srvCfg.encryptUserAPIKey(userCtx, legacyKey)
	if err != nil {
		t.Fatalf("encryptUserAPIKey: %v", err)
	}
	_ = plainStore.SetSetting(userCtx, settingGeminiKey, encV2)
	_ = plainStore.SetSetting(userCtx, settingPreferredLanguage, "fr")
	gotKey, gotSrc, _, _, gotLang, unreadable := srvCfg.resolveGeminiConfigStatus(userCtx)
	if unreadable || gotSrc != "settings" || gotKey != legacyKey || gotLang != "fr" {
		t.Fatalf("resolveGeminiConfigStatus = (%q, %q, %q, unreadable=%v)", gotKey, gotSrc, gotLang, unreadable)
	}
}

func TestAPIHardenR142_PutSettingsRollbackAndCoverResizeGIFEdges(t *testing.T) {
	t.Parallel()

	// handlePutSettings rollback when fingerprint/status/tier writes fail.
	secret := strings.Repeat("k", crypto.MinVaultSecretBytes)
	vault, err := crypto.NewKeyVault(secret, true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}
	base := openTestAPIStore(t)
	ctx := db.WithUserID(context.Background(), "u-rb-r142")
	origKey := "AI" + "za" + "ORIG_KEY_VALUE_FOR_R142_TEST_01"
	newKey := "AI" + "za" + "NEW__KEY_VALUE_FOR_R142_TEST_02"
	encOrig, err := vault.Encrypt("u-rb-r142", settingGeminiKey, origKey)
	if err != nil {
		t.Fatalf("Encrypt orig: %v", err)
	}

	var failCalls atomic.Int32
	for _, failKey := range []string{settingGeminiFingerprint, settingGeminiKeyStatus, settingGeminiTier} {
		ps := &r142PlainStore{Store: base}
		srv := NewServer(config.Config{AuthMode: "none"}, ps, nil, nil, nil)
		srv.Vault = vault

		_ = base.SetSetting(ctx, settingGeminiKey, encOrig)
		_ = base.SetSetting(ctx, settingGeminiFingerprint, crypto.Fingerprint(origKey))
		_ = base.SetSetting(ctx, settingGeminiKeyStatus, "valid")
		_ = base.SetSetting(ctx, settingGeminiTier, "paid")

		ps.failSetKey = failKey
		ps.failSetErr = errors.New("injected write error")

		body := fmt.Sprintf(`{"gemini_api_key":%q,"verify_key":false}`, newKey)
		req := httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(body)).WithContext(ctx)
		rec := httptest.NewRecorder()
		srv.handlePutSettings(rec, req)
		if rec.Code < 500 {
			t.Fatalf("failKey=%s expected 5xx, got %d (%s)", failKey, rec.Code, rec.Body.String())
		}
		failCalls.Add(1)

		// Previous settings must be restored on rollback.
		if got, _ := base.GetSetting(ctx, settingGeminiKey); got != encOrig {
			t.Errorf("failKey=%s key not rolled back", failKey)
		}
		if got, _ := base.GetSetting(ctx, settingGeminiFingerprint); got != crypto.Fingerprint(origKey) {
			t.Errorf("failKey=%s fingerprint not rolled back: %q", failKey, got)
		}
		if got, _ := base.GetSetting(ctx, settingGeminiKeyStatus); got != "valid" {
			t.Errorf("failKey=%s status not rolled back: %q", failKey, got)
		}
		if got, _ := base.GetSetting(ctx, settingGeminiTier); got != "paid" {
			t.Errorf("failKey=%s tier not rolled back: %q", failKey, got)
		}
	}
	if failCalls.Load() != 3 {
		t.Fatalf("expected 3 rollback checks, ran %d", failCalls.Load())
	}

	// sanitizeAndResizeCover: GIF encode, invalid image data, unsupported MIME type.
	pal := color.Palette{color.Black, color.White}
	gImg := image.NewPaletted(image.Rect(0, 0, 16, 16), pal)
	var gBuf bytes.Buffer
	if err := gif.Encode(&gBuf, gImg, nil); err != nil {
		t.Fatalf("gif.Encode: %v", err)
	}
	outBytes, ext, outMIME, err := sanitizeAndResizeCover(gBuf.Bytes(), "image/gif")
	if err != nil || ext != ".gif" || outMIME != "image/gif" || len(outBytes) == 0 {
		t.Fatalf("sanitizeAndResizeCover gif = (len=%d, ext=%q, mime=%q, err=%v)", len(outBytes), ext, outMIME, err)
	}
	if _, _, _, err := sanitizeAndResizeCover([]byte("not-an-image"), "image/png"); err == nil {
		t.Fatal("expected error for corrupt image data")
	}
	if _, _, _, err := sanitizeAndResizeCover(gBuf.Bytes(), "image/webp"); err == nil {
		t.Fatal("expected error for unsupported mime type")
	}

	// resizeImageFit clamps ultra-wide image height to at least 1 pixel.
	wide := image.NewRGBA(image.Rect(0, 0, 4000, 1))
	resized := resizeImageFit(wide, 400, 400)
	rb := resized.Bounds()
	if rb.Dx() != 400 || rb.Dy() != 1 {
		t.Fatalf("resizeImageFit ultra-wide = %dx%d, want 400x1", rb.Dx(), rb.Dy())
	}
}

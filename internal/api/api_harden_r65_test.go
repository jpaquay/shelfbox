package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jpaquay/shelfbox/internal/aiclient"
	"github.com/jpaquay/shelfbox/internal/auth"
	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/db"
	"github.com/jpaquay/shelfbox/internal/enrich"
)

func TestAuthModeNormalizationEnforcesQuotaVaultVoiceAndEnrichR65(t *testing.T) {
	store := openTestAPIStore(t)
	unverifiedCtx := auth.WithUser(db.WithUserID(context.Background(), "uid-unverified-r65"), &auth.User{
		UID:           "uid-unverified-r65",
		Email:         "user-unverified@example.test",
		EmailVerified: false,
	})
	verifiedCtx := auth.WithUser(db.WithUserID(context.Background(), "uid-verified-r65"), &auth.User{
		UID:           "uid-verified-r65",
		Email:         "user-verified@example.test",
		EmailVerified: true,
	})

	enr := &enrich.Service{}
	srv, err := NewServerWithError(config.Config{
		AuthMode:             "  FiReBaSe  ",
		FirebaseProjectID:    "proj-r65",
		StorageBackend:       "  FiReStOrE  ",
		AllowServerGeminiKey: true,
		GeminiAPIKey:         "dummy-server-key-r65",
		SessionSecret:        strings.Repeat("s", 32),
		KeyEncryptionSecret:  strings.Repeat("k", 32),
		StarterScanLimit:     1,
		StarterVoiceLimit:    1,
		ServerDailyScanCap:   10,
		ServerDailyVoiceCap:  10,
		UnlimitedEmails:      []string{"vip@example.test"},
		UserQuotaOverrides: map[string]config.UserQuotaOverride{
			"user-verified@example.test": {Scans: 3, Voice: 2, QuickScans: 4},
		},
	}, store, nil, enr, nil)
	if err != nil {
		t.Fatalf("NewServerWithError: %v", err)
	}
	srv.ServerTarget = aiclient.ForAPIKey("dummy-server-key-r65")

	// 1. Quota status reports enforced and applies normalized overrides / unlimited checks.
	qs := srv.getQuotaStatus(verifiedCtx)
	if !qs.QuotaEnforced {
		t.Fatalf("expected QuotaEnforced=true for padded mixed-case AuthMode")
	}
	if qs.StarterScansLimit != 3 || qs.StarterVoiceLimit != 2 || qs.StarterQuickScansLimit != 4 {
		t.Fatalf("expected normalized UserQuotaOverrides (3,2,4), got (%d,%d,%d)",
			qs.StarterScansLimit, qs.StarterVoiceLimit, qs.StarterQuickScansLimit)
	}
	vipCtx := auth.WithUser(db.WithUserID(context.Background(), "uid-vip-r65"), &auth.User{
		UID:           "uid-vip-r65",
		Email:         "vip@example.test",
		EmailVerified: true,
	})
	if !srv.isUnlimitedUser(vipCtx) {
		t.Fatalf("expected isUnlimitedUser=true for normalized AuthMode")
	}

	// 2. Unverified user is blocked across checkAndReserveAICall, Enrich resolvers, and handleEnrichMissing.
	if _, _, _, _, block := srv.checkAndReserveAICall(unverifiedCtx, nil, "scan"); block == nil || block.HTTPStatus != http.StatusForbidden || block.Code != "EMAIL_NOT_VERIFIED" {
		t.Fatalf("expected 403 EMAIL_NOT_VERIFIED, got %+v", block)
	}
	if key, _ := srv.Enrich.ResolveGemini(unverifiedCtx); key != "" {
		t.Fatalf("expected ResolveGemini to reject unverified user under normalized AuthMode")
	}
	if tgt, _ := srv.Enrich.ResolveGeminiTarget(unverifiedCtx); tgt.IsConfigured() {
		t.Fatalf("expected ResolveGeminiTarget to reject unverified user under normalized AuthMode")
	}

	reqEnrich := httptest.NewRequest(http.MethodPost, "https://shelfbox.example.test/api/enrich/missing", nil).WithContext(unverifiedCtx)
	recEnrich := httptest.NewRecorder()
	srv.handleEnrichMissing(recEnrich, reqEnrich)
	if recEnrich.Code != http.StatusForbidden || !strings.Contains(recEnrich.Body.String(), "EMAIL_NOT_VERIFIED") {
		t.Fatalf("handleEnrichMissing status=%d body=%s, want 403 EMAIL_NOT_VERIFIED", recEnrich.Code, recEnrich.Body.String())
	}

	// 3. Vault == nil must fail closed for mixed-case / padded AuthMode or StorageBackend.
	noVaultAuthSrv := &Server{Cfg: config.Config{AuthMode: "  FIREBASE ", StorageBackend: "sqlite"}}
	if _, err := noVaultAuthSrv.encryptUserAPIKey(verifiedCtx, "dummy-user-val"); err == nil {
		t.Fatal("encryptUserAPIKey must fail closed when Vault is nil and AuthMode is padded FIREBASE")
	}
	if _, err := noVaultAuthSrv.decryptUserAPIKey(verifiedCtx, "dummy-user-val"); err == nil {
		t.Fatal("decryptUserAPIKey must fail closed when Vault is nil and AuthMode is padded FIREBASE")
	}
	noVaultStoreSrv := &Server{Cfg: config.Config{AuthMode: "none", StorageBackend: "  Firestore "}}
	if _, err := noVaultStoreSrv.encryptUserAPIKey(verifiedCtx, "dummy-user-val"); err == nil {
		t.Fatal("encryptUserAPIKey must fail closed when Vault is nil and StorageBackend is padded Firestore")
	}
	if _, err := noVaultStoreSrv.decryptUserAPIKey(verifiedCtx, "dummy-user-val"); err == nil {
		t.Fatal("decryptUserAPIKey must fail closed when Vault is nil and StorageBackend is padded Firestore")
	}

	// 4. Voice HandleWS enforces VoiceLimiter and CheckRevoked under normalized AuthMode.
	revokedCtx := auth.WithSessionIssuedAt(verifiedCtx, time.Now().Add(-time.Hour).UnixNano())
	if err := store.SetSetting(verifiedCtx, settingSessionRevokedAfter, "9999999999999999999"); err != nil {
		t.Fatalf("SetSetting revokedAfter: %v", err)
	}
	srv.invalidateRevocationCache("uid-verified-r65")
	reqWSRevoked := httptest.NewRequest(http.MethodGet, "https://shelfbox.example.test/ws/voice", nil).WithContext(revokedCtx)
	recWSRevoked := httptest.NewRecorder()
	srv.Voice.HandleWS(recWSRevoked, reqWSRevoked)
	if recWSRevoked.Code != http.StatusUnauthorized {
		t.Fatalf("Voice HandleWS with revoked session under normalized AuthMode = %d body=%s, want 401", recWSRevoked.Code, recWSRevoked.Body.String())
	}

	// Clear revocation and verify VoiceLimiter blocks on HandleWS with 429 RATE_LIMITED.
	if err := store.SetSetting(verifiedCtx, settingSessionRevokedAfter, "0"); err != nil {
		t.Fatalf("SetSetting clear revokedAfter: %v", err)
	}
	srv.invalidateRevocationCache("uid-verified-r65")
	srv.VoiceLimiter = newUserRateLimiter(0, time.Hour)
	reqWSLimited := httptest.NewRequest(http.MethodGet, "https://shelfbox.example.test/ws/voice", nil).WithContext(verifiedCtx)
	recWSLimited := httptest.NewRecorder()
	srv.Voice.HandleWS(recWSLimited, reqWSLimited)
	if recWSLimited.Code != http.StatusTooManyRequests || !strings.Contains(recWSLimited.Body.String(), "RATE_LIMITED") {
		t.Fatalf("Voice HandleWS with exhausted VoiceLimiter = %d body=%s, want 429 RATE_LIMITED", recWSLimited.Code, recWSLimited.Body.String())
	}

	// 5. Concurrent -race verification: starter cap (3) cannot be exceeded for verified user.
	srv.IPBurstLimiter = newUserRateLimiter(100, time.Hour)
	var wg sync.WaitGroup
	var allowedCount atomic.Int32
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, commit, release, block := srv.checkAndReserveAICall(verifiedCtx, nil, "scan")
			if block == nil {
				allowedCount.Add(1)
				commit()
			} else if release != nil {
				release()
			}
		}()
	}
	wg.Wait()
	if got := allowedCount.Load(); got != 3 {
		t.Fatalf("concurrent scan reservations allowed = %d, want 3", got)
	}
}

func TestHandleStaticBlocksGoSourceOnCustomFSR65(t *testing.T) {
	customFS := fstest.MapFS{
		"index.html":     {Data: []byte("<!doctype html><html><body>ok</body></html>")},
		"embed.go":       {Data: []byte("package web\n// secret-source-sentinel\n")},
		"views/extra.go": {Data: []byte("package views\n// nested-source-sentinel\n")},
		"views/item.js":  {Data: []byte("export const item = 1;")},
	}
	store := openTestAPIStore(t)
	srv := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, customFS)
	h := srv.Handler()

	for _, p := range []string{"/embed.go", "/views/extra.go", "/views/EXTRA.GO"} {
		req := httptest.NewRequest(http.MethodGet, "https://shelfbox.example.test"+p, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s status = %d body=%q, want 404", p, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "sentinel") {
			t.Errorf("GET %s leaked Go source contents", p)
		}
	}

	okReq := httptest.NewRequest(http.MethodGet, "https://shelfbox.example.test/views/item.js", nil)
	okRec := httptest.NewRecorder()
	h.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusOK || !strings.Contains(okRec.Body.String(), "export const item = 1;") {
		t.Fatalf("GET /views/item.js status=%d body=%q, want 200", okRec.Code, okRec.Body.String())
	}
}

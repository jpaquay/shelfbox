package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/auth"
	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/db"
	"github.com/jpaquay/shelfbox/internal/enrich"
)

type countingEnrichStoreR75 struct {
	db.Store
	listCalls atomic.Int32
	failKeySt atomic.Bool
}

func (s *countingEnrichStoreR75) ListItemsNeedingEnrichment(ctx context.Context, limit int) ([]string, error) {
	s.listCalls.Add(1)
	return s.Store.ListItemsNeedingEnrichment(ctx, limit)
}

func (s *countingEnrichStoreR75) GetSetting(ctx context.Context, key string) (string, error) {
	if key == settingGeminiKeyStatus && s.failKeySt.Load() {
		return "", errors.New("simulated status read error")
	}
	return s.Store.GetSetting(ctx, key)
}

func TestHandleEnrichMissingRejectsBrokenKeysAndChecksAuthBeforeRateLimitR75(t *testing.T) {
	base := openTestAPIStore(t)
	store := &countingEnrichStoreR75{Store: base}
	enr := enrich.NewService(store, t.TempDir(), "", config.DefaultSummaryModel, nil)

	srv, err := NewServerWithError(config.Config{
		AuthMode:                "firebase",
		FirebaseProjectID:       "proj-r75",
		StorageBackend:          "firestore",
		AllowServerGeminiKey:    true,
		GeminiAPIKey:            "dummy-server-val-r75",
		SessionSecret:           strings.Repeat("s", 32),
		KeyEncryptionSecret:     strings.Repeat("k", 32),
		EnrichMissingBatchLimit: 5,
		ServerDailyEnrichCap:    10,
	}, store, nil, enr, nil)
	if err != nil {
		t.Fatalf("NewServerWithError: %v", err)
	}
	srv.EnrichLimiter = newUserRateLimiter(1, time.Hour)

	unverifiedCtx := auth.WithUser(db.WithUserID(context.Background(), "uid-unv-r75"), &auth.User{
		UID:           "uid-unv-r75",
		Email:         "user-unv@example.test",
		EmailVerified: false,
	})
	verifiedCtx := auth.WithUser(db.WithUserID(context.Background(), "uid-ver-r75"), &auth.User{
		UID:           "uid-ver-r75",
		Email:         "user-ver@example.test",
		EmailVerified: true,
	})

	// 1. Unverified user gets 403 EMAIL_NOT_VERIFIED without querying DB or consuming EnrichLimiter.
	rec := httptest.NewRecorder()
	srv.handleEnrichMissing(rec, httptest.NewRequest(http.MethodPost, "/api/enrich/missing", nil).WithContext(unverifiedCtx))
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "EMAIL_NOT_VERIFIED") {
		t.Fatalf("unverified enrich/missing = %d body=%s, want 403 EMAIL_NOT_VERIFIED", rec.Code, rec.Body.String())
	}
	if got := store.listCalls.Load(); got != 0 {
		t.Fatalf("unverified enrich/missing queried ListItemsNeedingEnrichment %d times, want 0", got)
	}
	if rem := srv.EnrichLimiter.Remaining("enrich:uid-unv-r75"); rem != 1 {
		t.Fatalf("unverified enrich/missing consumed EnrichLimiter slot (remaining=%d, want 1)", rem)
	}

	// 2. Unreadable BYOK key returns 428 USER_KEY_UNREADABLE without querying DB or consuming limiter.
	if err := base.SetSetting(verifiedCtx, settingGeminiKey, "enc:v2:corrupt-payload"); err != nil {
		t.Fatalf("SetSetting corrupt: %v", err)
	}
	rec = httptest.NewRecorder()
	srv.handleEnrichMissing(rec, httptest.NewRequest(http.MethodPost, "/api/enrich/missing", nil).WithContext(verifiedCtx))
	if rec.Code != http.StatusPreconditionRequired || !strings.Contains(rec.Body.String(), "USER_KEY_UNREADABLE") {
		t.Fatalf("unreadable key enrich/missing = %d body=%s, want 428 USER_KEY_UNREADABLE", rec.Code, rec.Body.String())
	}
	if got := store.listCalls.Load(); got != 0 {
		t.Fatalf("unreadable key enrich/missing queried DB %d times, want 0", got)
	}
	if rem := srv.EnrichLimiter.Remaining("enrich:uid-ver-r75"); rem != 1 {
		t.Fatalf("unreadable key enrich/missing consumed EnrichLimiter slot (remaining=%d, want 1)", rem)
	}

	// 3. Status read error fails closed with 503 QUOTA_UNAVAILABLE without consuming limiter.
	enc, err := srv.encryptUserAPIKey(verifiedCtx, "dummy-user-val-r75")
	if err != nil {
		t.Fatalf("encryptUserAPIKey: %v", err)
	}
	if err := base.SetSetting(verifiedCtx, settingGeminiKey, enc); err != nil {
		t.Fatalf("SetSetting valid enc: %v", err)
	}
	store.failKeySt.Store(true)
	rec = httptest.NewRecorder()
	srv.handleEnrichMissing(rec, httptest.NewRequest(http.MethodPost, "/api/enrich/missing", nil).WithContext(verifiedCtx))
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "QUOTA_UNAVAILABLE") {
		t.Fatalf("status read error enrich/missing = %d body=%s, want 503 QUOTA_UNAVAILABLE", rec.Code, rec.Body.String())
	}
	store.failKeySt.Store(false)
	if rem := srv.EnrichLimiter.Remaining("enrich:uid-ver-r75"); rem != 1 {
		t.Fatalf("status error enrich/missing consumed EnrichLimiter slot (remaining=%d, want 1)", rem)
	}

	// 4. Validly encrypted but invalid BYOK key returns 428 USER_KEY_INVALID without querying DB or consuming limiter.
	if err := base.SetSetting(verifiedCtx, settingGeminiKeyStatus, "invalid"); err != nil {
		t.Fatalf("SetSetting status invalid: %v", err)
	}
	rec = httptest.NewRecorder()
	srv.handleEnrichMissing(rec, httptest.NewRequest(http.MethodPost, "/api/enrich/missing", nil).WithContext(verifiedCtx))
	if rec.Code != http.StatusPreconditionRequired || !strings.Contains(rec.Body.String(), "USER_KEY_INVALID") {
		t.Fatalf("invalid key enrich/missing = %d body=%s, want 428 USER_KEY_INVALID", rec.Code, rec.Body.String())
	}
	if got := store.listCalls.Load(); got != 0 {
		t.Fatalf("invalid key enrich/missing queried DB %d times, want 0", got)
	}
	if rem := srv.EnrichLimiter.Remaining("enrich:uid-ver-r75"); rem != 1 {
		t.Fatalf("invalid key enrich/missing consumed EnrichLimiter slot (remaining=%d, want 1)", rem)
	}

	// 5. Concurrent valid BYOK calls enforce EnrichLimiter exactly once under -race.
	if err := base.SetSetting(verifiedCtx, settingGeminiKeyStatus, "valid"); err != nil {
		t.Fatalf("SetSetting status valid: %v", err)
	}
	var wg sync.WaitGroup
	var accepted, limited atomic.Int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := httptest.NewRecorder()
			srv.handleEnrichMissing(r, httptest.NewRequest(http.MethodPost, "/api/enrich/missing", nil).WithContext(verifiedCtx))
			switch r.Code {
			case http.StatusAccepted:
				accepted.Add(1)
			case http.StatusTooManyRequests:
				limited.Add(1)
			default:
				t.Errorf("unexpected concurrent status=%d body=%s", r.Code, r.Body.String())
			}
		}()
	}
	wg.Wait()
	if accepted.Load() != 1 || limited.Load() != 7 {
		t.Fatalf("concurrent enrich/missing accepted=%d limited=%d, want 1 and 7", accepted.Load(), limited.Load())
	}
}

func TestGetQuotaStatusNilStoreAndNoStaleMetadataR75(t *testing.T) {
	// 1. Nil store must not panic.
	nilSrv := &Server{
		Cfg: config.Config{
			AuthMode:             "firebase",
			AllowServerGeminiKey: true,
			GeminiAPIKey:         "dummy-server-val-r75",
			StarterScanLimit:     4,
			StarterVoiceLimit:    2,
		},
	}
	qsNil := nilSrv.getQuotaStatus(context.Background())
	if qsNil.HasUserKey || qsNil.UserKeyFingerprint != "" || qsNil.UserKeyStatus != "" || !qsNil.ServerKeyAvailable {
		t.Fatalf("unexpected nil-store quota status: %+v", qsNil)
	}

	// 2. Stale fingerprint/tier/status must not leak when no user key is stored.
	store := openTestAPIStore(t)
	ctx := db.WithUserID(context.Background(), "uid-stale-meta-r75")
	_ = store.SetSetting(ctx, settingGeminiKey, "")
	_ = store.SetSetting(ctx, settingGeminiFingerprint, "MASK...1234")
	_ = store.SetSetting(ctx, settingGeminiTier, "paid")
	_ = store.SetSetting(ctx, settingGeminiKeyStatus, "invalid")

	srv, err := NewServerWithError(config.Config{
		AuthMode:            "firebase",
		FirebaseProjectID:   "proj-r75",
		StorageBackend:      "firestore",
		SessionSecret:       strings.Repeat("s", 32),
		KeyEncryptionSecret: strings.Repeat("k", 32),
	}, store, nil, nil, nil)
	if err != nil {
		t.Fatalf("NewServerWithError: %v", err)
	}
	qs := srv.getQuotaStatus(ctx)
	if qs.HasUserKey || qs.UserKeyFingerprint != "" || qs.UserKeyTier != "" || qs.UserKeyStatus != "" {
		t.Fatalf("stale BYOK metadata leaked with no user key: %+v", qs)
	}
}

func TestHostlessPortOnlyURLAndOriginRejectedR75(t *testing.T) {
	for _, bad := range []string{
		"https://:443/cover.png",
		"http://:8080/cover.png",
		"https://:80",
	} {
		if err := validateCoverSourceURL(bad); err == nil {
			t.Errorf("validateCoverSourceURL(%q) = nil, want error", bad)
		}
	}
	if err := validateCoverSourceURL("https://covers.example.com/book.png"); err != nil {
		t.Fatalf("validateCoverSourceURL valid URL failed: %v", err)
	}

	srv := &Server{
		Cfg: config.Config{
			AuthMode: "firebase",
		},
	}
	req := httptest.NewRequest(http.MethodPost, "https://:443/api/items", nil)
	req.Host = ":443"
	req.Header.Set("Origin", "https://:443")
	if srv.isTrustedOrigin(req) {
		t.Fatal("isTrustedOrigin must reject hostless port-only Origin")
	}
}

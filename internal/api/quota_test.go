package api

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/aiclient"
	"github.com/jpaquay/shelfbox/internal/auth"
	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/crypto"
	"github.com/jpaquay/shelfbox/internal/db"
)

type errSettingStore struct {
	db.Store
	getErr error
	setErr error
}

func (e *errSettingStore) GetSetting(ctx context.Context, key string) (string, error) {
	if e.getErr != nil {
		return "", e.getErr
	}
	return e.Store.GetSetting(ctx, key)
}

func (e *errSettingStore) SetSetting(ctx context.Context, key, val string) error {
	if e.setErr != nil {
		return e.setErr
	}
	return e.Store.SetSetting(ctx, key, val)
}

type fakeAtomicQuotaStore struct {
	db.Store
	mu sync.Mutex

	incCalls []struct {
		key   string
		limit int
	}
	dailyCalls []struct {
		key, day string
		cap      int
	}
	incAllowed bool
	incErr     error
	dailyAllow bool
	dailyErr   error
	persisted  map[string]int
}

func newFakeAtomicQuotaStore(base db.Store) *fakeAtomicQuotaStore {
	return &fakeAtomicQuotaStore{
		Store:      base,
		incAllowed: true,
		dailyAllow: true,
		persisted:  make(map[string]int),
	}
}

func (f *fakeAtomicQuotaStore) IncrementQuotaIfUnderLimit(_ context.Context, key string, limit int) (int, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.incCalls = append(f.incCalls, struct {
		key   string
		limit int
	}{key: key, limit: limit})
	if f.incErr != nil {
		return 0, false, f.incErr
	}
	if !f.incAllowed {
		return f.persisted[key], false, nil
	}
	cur := f.persisted[key]
	if cur >= limit {
		return cur, false, nil
	}
	cur++
	f.persisted[key] = cur
	return cur, true, nil
}

func (f *fakeAtomicQuotaStore) ReserveGlobalDailyCap(_ context.Context, key, day string, capLimit int) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dailyCalls = append(f.dailyCalls, struct {
		key, day string
		cap      int
	}{key: key, day: day, cap: capLimit})
	if f.dailyErr != nil {
		return false, f.dailyErr
	}
	return f.dailyAllow, nil
}

func verifiedUserCtx(uid, email string) context.Context {
	ctx := db.WithUserID(context.Background(), uid)
	return auth.WithUser(ctx, &auth.User{UID: uid, Email: email, EmailVerified: true})
}

func newTestQuotaVault(t *testing.T) *crypto.KeyVault {
	t.Helper()
	// Fixed deterministic test secret (not a real credential).
	v, err := crypto.NewKeyVault(strings.Repeat("a", 64), true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}
	return v
}

func TestGetIntSetting(t *testing.T) {
	base := openTestAPIStore(t)
	srv := NewServer(config.Config{AuthMode: "none"}, base, nil, nil, nil)
	ctx := context.Background()

	if got := srv.getIntSetting(ctx, "missing_key"); got != 0 {
		t.Fatalf("missing key = %d, want 0", got)
	}

	cases := []struct {
		raw  string
		want int
	}{
		{"", 0},
		{"   \t ", 0},
		{"not-a-number", 0},
		{"-1", 0},
		{"-42", 0},
		{"0", 0},
		{" 17 ", 17},
		{"99999999999999999999999999999", math.MaxInt},
		{"-99999999999999999999999999999", 0},
	}
	for _, tc := range cases {
		if err := base.SetSetting(ctx, settingStarterScansUsed, tc.raw); err != nil {
			t.Fatalf("SetSetting(%q): %v", tc.raw, err)
		}
		if got := srv.getIntSetting(ctx, settingStarterScansUsed); got != tc.want {
			t.Errorf("getIntSetting(%q) = %d, want %d", tc.raw, got, tc.want)
		}
	}

	srvErr := NewServer(config.Config{AuthMode: "none"}, &errSettingStore{Store: base, getErr: errors.New("boom")}, nil, nil, nil)
	if got := srvErr.getIntSetting(ctx, settingStarterScansUsed); got != 0 {
		t.Fatalf("store error getIntSetting = %d, want 0", got)
	}
}

func TestIsUnlimitedUserAndEffectiveStarterLimits(t *testing.T) {
	store := openTestAPIStore(t)
	cfg := config.Config{
		AuthMode:              "firebase",
		StarterScanLimit:      5,
		StarterVoiceLimit:     3,
		StarterQuickScanLimit: 10,
		UnlimitedEmails:       []string{"  VIP@Example.COM "},
		UserQuotaOverrides: map[string]config.UserQuotaOverride{
			"override@example.com": {Scans: 25, Voice: 0, QuickScans: -2},
			"full@example.com":     {Scans: 40, Voice: 20, QuickScans: 80},
		},
	}
	srv := NewServer(cfg, store, nil, nil, nil)

	// No user in context.
	if srv.isUnlimitedUser(context.Background()) {
		t.Fatal("nil user should not be unlimited")
	}
	if s, v, q := srv.effectiveStarterLimits(context.Background()); s != 5 || v != 3 || q != 10 {
		t.Fatalf("nil user limits = (%d,%d,%d), want (5,3,10)", s, v, q)
	}

	// Unverified email is denied both unlimited status and overrides.
	unverified := auth.WithUser(context.Background(), &auth.User{UID: "u1", Email: "vip@example.com", EmailVerified: false})
	if srv.isUnlimitedUser(unverified) {
		t.Fatal("unverified user should not be unlimited")
	}
	unverifiedOv := auth.WithUser(context.Background(), &auth.User{UID: "u2", Email: "override@example.com", EmailVerified: false})
	if s, v, q := srv.effectiveStarterLimits(unverifiedOv); s != 5 || v != 3 || q != 10 {
		t.Fatalf("unverified override limits = (%d,%d,%d), want (5,3,10)", s, v, q)
	}

	// Blank email.
	blank := auth.WithUser(context.Background(), &auth.User{UID: "u3", Email: "   ", EmailVerified: true})
	if srv.isUnlimitedUser(blank) {
		t.Fatal("blank email should not be unlimited")
	}
	if s, v, q := srv.effectiveStarterLimits(blank); s != 5 || v != 3 || q != 10 {
		t.Fatalf("blank email limits = (%d,%d,%d), want (5,3,10)", s, v, q)
	}

	// Verified matching unlimited email (case + whitespace insensitive).
	vip := verifiedUserCtx("u4", "  vip@example.com ")
	if !srv.isUnlimitedUser(vip) {
		t.Fatal("verified matching email should be unlimited")
	}

	// Non-matching verified user.
	normal := verifiedUserCtx("u5", "other@example.com")
	if srv.isUnlimitedUser(normal) {
		t.Fatal("non-matching email should not be unlimited")
	}
	if s, v, q := srv.effectiveStarterLimits(normal); s != 5 || v != 3 || q != 10 {
		t.Fatalf("non-matching limits = (%d,%d,%d), want (5,3,10)", s, v, q)
	}

	// Partial override replaces only positive fields.
	partial := verifiedUserCtx("u6", "OVERRIDE@example.com")
	if s, v, q := srv.effectiveStarterLimits(partial); s != 25 || v != 3 || q != 10 {
		t.Fatalf("partial override limits = (%d,%d,%d), want (25,3,10)", s, v, q)
	}

	// Full override replaces all three fields.
	full := verifiedUserCtx("u7", "full@example.com")
	if s, v, q := srv.effectiveStarterLimits(full); s != 40 || v != 20 || q != 80 {
		t.Fatalf("full override limits = (%d,%d,%d), want (40,20,80)", s, v, q)
	}

	// Non-firebase mode disables unlimited & overrides.
	nonFB := NewServer(config.Config{
		AuthMode:              "none",
		StarterScanLimit:      5,
		StarterVoiceLimit:     3,
		StarterQuickScanLimit: 10,
		UnlimitedEmails:       cfg.UnlimitedEmails,
		UserQuotaOverrides:    cfg.UserQuotaOverrides,
	}, store, nil, nil, nil)
	if nonFB.isUnlimitedUser(vip) {
		t.Fatal("non-firebase mode should never mark unlimited")
	}
	if s, v, q := nonFB.effectiveStarterLimits(full); s != 5 || v != 3 || q != 10 {
		t.Fatalf("non-firebase limits = (%d,%d,%d), want (5,3,10)", s, v, q)
	}
}

func TestGetQuotaStatus(t *testing.T) {
	store := openTestAPIStore(t)
	srv := NewServer(config.Config{
		AuthMode:              "firebase",
		KeyEncryptionSecret:   strings.Repeat("a", 64),
		AllowServerGeminiKey:  true,
		GeminiAPIKey:          "srv-dummy-key",
		StarterScanLimit:      4,
		StarterVoiceLimit:     2,
		StarterQuickScanLimit: 8,
		UnlimitedEmails:       []string{"vip@example.com"},
		UserQuotaOverrides: map[string]config.UserQuotaOverride{
			"vip@example.com": {Scans: 10},
		},
	}, store, nil, nil, nil)

	ctx := verifiedUserCtx("u-status", "vip@example.com")
	_ = store.SetSetting(ctx, settingStarterScansUsed, "1")
	_ = store.SetSetting(ctx, settingStarterVoiceUsed, "2")
	_ = store.SetSetting(ctx, settingStarterQuickScansUsed, "3")

	// No user key yet.
	st := srv.getQuotaStatus(ctx)
	if st.HasUserKey || !st.ServerKeyAvailable || !st.Unlimited || !st.QuotaEnforced {
		t.Fatalf("unexpected status without user key: %+v", st)
	}
	if st.StarterScansUsed != 1 || st.StarterScansLimit != 10 ||
		st.StarterVoiceUsed != 2 || st.StarterVoiceLimit != 2 ||
		st.StarterQuickScansUsed != 3 || st.StarterQuickScansLimit != 8 {
		t.Fatalf("unexpected usage/limits: %+v", st)
	}

	// Readable BYOK key with empty status defaults to "valid" and never leaks raw key.
	rawBYOK := "test-byok-secret-value"
	enc, err := srv.encryptUserAPIKey(ctx, rawBYOK)
	if err != nil {
		t.Fatalf("encryptUserAPIKey: %v", err)
	}
	_ = store.SetSetting(ctx, settingGeminiKey, enc)
	_ = store.SetSetting(ctx, settingGeminiFingerprint, "test…alue")
	_ = store.SetSetting(ctx, settingGeminiTier, "free")

	st = srv.getQuotaStatus(ctx)
	if !st.HasUserKey || st.UserKeyStatus != "valid" || st.UserKeyFingerprint != "test…alue" || st.UserKeyTier != "free" {
		t.Fatalf("unexpected BYOK valid status: %+v", st)
	}
	encoded, _ := json.Marshal(st)
	if strings.Contains(string(encoded), rawBYOK) {
		t.Fatalf("QuotaStatus leaked raw BYOK key: %s", encoded)
	}

	// Explicit invalid status is preserved.
	_ = store.SetSetting(ctx, settingGeminiKeyStatus, "invalid")
	st = srv.getQuotaStatus(ctx)
	if st.UserKeyStatus != "invalid" {
		t.Fatalf("expected UserKeyStatus=invalid, got %+v", st)
	}

	// Unreadable key reports "unreadable".
	_ = store.SetSetting(ctx, settingGeminiKey, "enc:v2:corrupt-ciphertext")
	_ = store.SetSetting(ctx, settingGeminiKeyStatus, "valid")
	st = srv.getQuotaStatus(ctx)
	if st.UserKeyStatus != "unreadable" {
		t.Fatalf("expected UserKeyStatus=unreadable, got %+v", st)
	}

	// Server key unavailable when AllowServerGeminiKey=false and not Vertex; Vertex makes it available.
	srvNoEnv := NewServer(config.Config{AuthMode: "none", AllowServerGeminiKey: false, GeminiAPIKey: "srv-dummy-key"}, store, nil, nil, nil)
	if st := srvNoEnv.getQuotaStatus(context.Background()); st.ServerKeyAvailable || st.QuotaEnforced {
		t.Fatalf("expected ServerKeyAvailable=false and QuotaEnforced=false, got %+v", st)
	}
	srvVertex := NewServer(config.Config{AuthMode: "none", AllowServerGeminiKey: false}, store, nil, nil, nil)
	srvVertex.ServerTarget = aiclient.ForVertex("p", "us-central1")
	if st := srvVertex.getQuotaStatus(context.Background()); !st.ServerKeyAvailable {
		t.Fatalf("expected ServerKeyAvailable=true for vertex target, got %+v", st)
	}
}

func TestCheckAndReserveAICallDenyAndBypassPaths(t *testing.T) {
	t.Run("missing key and vertex target", func(t *testing.T) {
		store := openTestAPIStore(t)
		srv := NewServer(config.Config{AuthMode: "firebase"}, store, nil, nil, nil)
		ctx := verifiedUserCtx("u1", "a@example.com")

		_, _, _, _, block := srv.checkAndReserveAICall(ctx, nil, "scan")
		if block == nil || block.HTTPStatus != http.StatusPreconditionRequired || block.Code != "GEMINI_KEY_REQUIRED" {
			t.Fatalf("expected 428 GEMINI_KEY_REQUIRED, got %+v", block)
		}

		// Vertex target with empty API key passes through server-hosted path.
		srv.Cfg.AIBackend = "vertex"
		srv.Cfg.StarterScanLimit = 1
		srv.ServerTarget = aiclient.ForVertex("proj", "us-central1")
		srv.DailyScanLimiter = newUserRateLimiter(5, time.Hour)
		key, src, commit, release, block := srv.checkAndReserveAICall(ctx, nil, "scan")
		if block != nil || key != "" || src != "vertex" {
			t.Fatalf("vertex reserve failed: key=%q src=%q block=%+v", key, src, block)
		}
		release()
		commit() // idempotent after release
	})

	t.Run("user BYOK unreadable, invalid, and valid bypass", func(t *testing.T) {
		store := openTestAPIStore(t)
		srv := NewServer(config.Config{
			AuthMode:            "firebase",
			KeyEncryptionSecret: strings.Repeat("a", 64),
			StarterScanLimit:    0, // would block server key
		}, store, nil, nil, nil)

		// Unverified user with unreadable key gets 428 USER_KEY_UNREADABLE.
		unverified := db.WithUserID(context.Background(), "u-byok")
		unverified = auth.WithUser(unverified, &auth.User{UID: "u-byok", Email: "u@example.com", EmailVerified: false})
		_ = store.SetSetting(unverified, settingGeminiKey, "enc:v2:not-valid")
		if _, _, _, _, block := srv.checkAndReserveAICall(unverified, nil, "scan"); block == nil ||
			block.HTTPStatus != http.StatusPreconditionRequired || block.Code != "USER_KEY_UNREADABLE" {
			t.Fatalf("expected 428 USER_KEY_UNREADABLE, got %+v", block)
		}

		// Valid encrypted key marked invalid -> 428 USER_KEY_INVALID.
		enc, err := srv.encryptUserAPIKey(unverified, "my-user-key")
		if err != nil {
			t.Fatalf("encryptUserAPIKey: %v", err)
		}
		_ = store.SetSetting(unverified, settingGeminiKey, enc)
		_ = store.SetSetting(unverified, settingGeminiKeyStatus, "invalid")
		if _, _, _, _, block := srv.checkAndReserveAICall(unverified, nil, "scan"); block == nil ||
			block.HTTPStatus != http.StatusPreconditionRequired || block.Code != "USER_KEY_INVALID" {
			t.Fatalf("expected 428 USER_KEY_INVALID, got %+v", block)
		}

		// Valid key bypasses email verification and zero starter limit.
		_ = store.SetSetting(unverified, settingGeminiKeyStatus, "valid")
		key, src, commit, release, block := srv.checkAndReserveAICall(unverified, nil, "scan")
		if block != nil || key != "my-user-key" || src != "settings" {
			t.Fatalf("expected valid BYOK bypass, got key=%q src=%q block=%+v", key, src, block)
		}
		commit()
		release()
	})

	t.Run("non-firebase server key bypasses quota", func(t *testing.T) {
		store := openTestAPIStore(t)
		srv := NewServer(config.Config{
			AuthMode:             "none",
			AllowServerGeminiKey: true,
			GeminiAPIKey:         "srv-key",
			StarterScanLimit:     0,
		}, store, nil, nil, nil)
		key, src, commit, release, block := srv.checkAndReserveAICall(context.Background(), nil, "scan")
		if block != nil || key != "srv-key" || src != "env" {
			t.Fatalf("expected non-firebase bypass, got key=%q src=%q block=%+v", key, src, block)
		}
		commit()
		release()
	})

	t.Run("unverified email blocked and unlimited bypasses IP and quotas", func(t *testing.T) {
		store := openTestAPIStore(t)
		srv := NewServer(config.Config{
			AuthMode:             "firebase",
			AllowServerGeminiKey: true,
			GeminiAPIKey:         "srv-key",
			StarterScanLimit:     0,
			UnlimitedEmails:      []string{"vip@example.com"},
		}, store, nil, nil, nil)
		srv.IPBurstLimiter = newUserRateLimiter(0, time.Hour)
		srv.DailyScanLimiter = newUserRateLimiter(0, time.Hour)

		unverified := db.WithUserID(context.Background(), "u-unv")
		unverified = auth.WithUser(unverified, &auth.User{UID: "u-unv", Email: "x@example.com", EmailVerified: false})
		if _, _, _, _, block := srv.checkAndReserveAICall(unverified, nil, "scan"); block == nil ||
			block.HTTPStatus != http.StatusForbidden || block.Code != "EMAIL_NOT_VERIFIED" {
			t.Fatalf("expected 403 EMAIL_NOT_VERIFIED, got %+v", block)
		}

		vip := verifiedUserCtx("u-vip", "vip@example.com")
		req := httptest.NewRequest(http.MethodPost, "/api/scan", nil)
		key, src, commit, release, block := srv.checkAndReserveAICall(vip, req, "scan")
		if block != nil || key != "srv-key" || src != "env" {
			t.Fatalf("expected unlimited bypass, got key=%q src=%q block=%+v", key, src, block)
		}
		commit()
		release()
	})

	t.Run("IP burst limiters isolate quick_scan and fallback when nil", func(t *testing.T) {
		store := openTestAPIStore(t)
		srv := NewServer(config.Config{
			AuthMode:              "firebase",
			AllowServerGeminiKey:  true,
			GeminiAPIKey:          "srv-key",
			StarterScanLimit:      5,
			StarterQuickScanLimit: 5,
		}, store, nil, nil, nil)
		srv.IPBurstLimiter = newUserRateLimiter(1, time.Hour)
		srv.QuickIPBurstLimiter = newUserRateLimiter(2, time.Hour)
		srv.DailyScanLimiter = newUserRateLimiter(10, time.Hour)
		srv.DailyQuickScanLimiter = newUserRateLimiter(10, time.Hour)

		ctx := verifiedUserCtx("u-ip", "u@example.com")
		req := httptest.NewRequest(http.MethodPost, "/api/scan", nil)
		req.RemoteAddr = "198.51.100.10:1234"

		// Consume the 1 scan burst token; second scan hits 429.
		_, _, _, release, block := srv.checkAndReserveAICall(ctx, req, "scan")
		if block != nil {
			t.Fatalf("first scan unexpectedly blocked: %+v", block)
		}
		release()
		if _, _, _, _, block := srv.checkAndReserveAICall(ctx, req, "scan"); block == nil ||
			block.HTTPStatus != http.StatusTooManyRequests || block.Code != "IP_RATE_LIMITED" {
			t.Fatalf("expected 429 IP_RATE_LIMITED on scan, got %+v", block)
		}

		// quick_scan uses its own QuickIPBurstLimiter (2 tokens).
		for i := 0; i < 2; i++ {
			_, _, _, rel, b := srv.checkAndReserveAICall(ctx, req, "quick_scan")
			if b != nil {
				t.Fatalf("quick_scan %d unexpectedly blocked: %+v", i, b)
			}
			rel()
		}
		if _, _, _, _, b := srv.checkAndReserveAICall(ctx, req, "quick_scan"); b == nil || b.Code != "IP_RATE_LIMITED" {
			t.Fatalf("expected 429 IP_RATE_LIMITED on 3rd quick_scan, got %+v", b)
		}

		// Nil QuickIPBurstLimiter falls back to IPBurstLimiter (already exhausted).
		srv.QuickIPBurstLimiter = nil
		if _, _, _, _, b := srv.checkAndReserveAICall(ctx, req, "quick_scan"); b == nil || b.Code != "IP_RATE_LIMITED" {
			t.Fatalf("expected fallback to exhausted IPBurstLimiter, got %+v", b)
		}
	})

	t.Run("invalid kind returns 400", func(t *testing.T) {
		store := openTestAPIStore(t)
		srv := NewServer(config.Config{
			AuthMode:             "firebase",
			AllowServerGeminiKey: true,
			GeminiAPIKey:         "srv-key",
		}, store, nil, nil, nil)
		ctx := verifiedUserCtx("u-bad", "u@example.com")
		if _, _, _, _, block := srv.checkAndReserveAICall(ctx, nil, "bogus"); block == nil ||
			block.HTTPStatus != http.StatusBadRequest || block.Code != "INVALID_QUOTA_KIND" {
			t.Fatalf("expected 400 INVALID_QUOTA_KIND, got %+v", block)
		}
	})
}

func TestCheckAndReserveAICallKindsCommitReleaseAndDailyCap(t *testing.T) {
	kinds := []struct {
		kind       string
		settingKey string
		dailyKey   string
		setLimits  func(*config.Config, int)
		getDaily   func(*Server) *userRateLimiter
	}{
		{
			kind:       "scan",
			settingKey: settingStarterScansUsed,
			dailyKey:   "global:scan",
			setLimits:  func(c *config.Config, n int) { c.StarterScanLimit = n; c.ServerDailyScanCap = 3 },
			getDaily:   func(s *Server) *userRateLimiter { return s.DailyScanLimiter },
		},
		{
			kind:       "voice",
			settingKey: settingStarterVoiceUsed,
			dailyKey:   "global:voice",
			setLimits:  func(c *config.Config, n int) { c.StarterVoiceLimit = n; c.ServerDailyVoiceCap = 3 },
			getDaily:   func(s *Server) *userRateLimiter { return s.DailyVoiceLimiter },
		},
		{
			kind:       "quick_scan",
			settingKey: settingStarterQuickScansUsed,
			dailyKey:   "global:quick_scan",
			setLimits:  func(c *config.Config, n int) { c.StarterQuickScanLimit = n; c.ServerDailyQuickScanCap = 3 },
			getDaily:   func(s *Server) *userRateLimiter { return s.DailyQuickScanLimiter },
		},
	}

	for _, tc := range kinds {
		t.Run(tc.kind, func(t *testing.T) {
			store := openTestAPIStore(t)
			cfg := config.Config{
				AuthMode:             "firebase",
				AllowServerGeminiKey: true,
				GeminiAPIKey:         "srv-key",
			}
			tc.setLimits(&cfg, 2)
			srv := NewServer(cfg, store, nil, nil, nil)
			// Use empty UID to verify default UID fallback.
			ctx := auth.WithUser(context.Background(), &auth.User{UID: "", Email: "u@example.com", EmailVerified: true})

			// Reserve 2 slots concurrently (hits exact starter limit of 2).
			_, _, commit1, release1, b1 := srv.checkAndReserveAICall(ctx, nil, tc.kind)
			_, _, commit2, release2, b2 := srv.checkAndReserveAICall(ctx, nil, tc.kind)
			if b1 != nil || b2 != nil {
				t.Fatalf("unexpected block: b1=%+v b2=%+v", b1, b2)
			}
			// 3rd call blocked by in-flight slots.
			if _, _, _, _, b3 := srv.checkAndReserveAICall(ctx, nil, tc.kind); b3 == nil ||
				b3.HTTPStatus != http.StatusPaymentRequired || b3.Code != "STARTER_QUOTA_EXCEEDED" {
				t.Fatalf("expected 402 STARTER_QUOTA_EXCEEDED from in-flight, got %+v", b3)
			}

			// Releasing slot 1 frees per-user starter capacity without persisting user usage
			// or advancing the in-memory daily limiter (durable pre-reserve stays conservative).
			release1()
			release1() // idempotent
			if got := srv.getIntSetting(ctx, tc.settingKey); got != 0 {
				t.Fatalf("release should not persist usage, got %d", got)
			}
			if rem := tc.getDaily(srv).Remaining(tc.dailyKey); rem != 3 {
				t.Fatalf("release should not advance in-memory daily limiter, remaining=%d", rem)
			}

			// Commit slot 2; double-commit and release after commit are idempotent.
			commit2()
			commit2()
			release2() // idempotent after commit

			if got := srv.getIntSetting(ctx, tc.settingKey); got != 1 {
				t.Fatalf("expected persisted usage=1 after double commit, got %d", got)
			}
			if rem := tc.getDaily(srv).Remaining(tc.dailyKey); rem != 2 {
				t.Fatalf("expected daily remaining=2 after double commit, got %d", rem)
			}

			// Reserve and commit one more slot to reach starter limit=2 and durable daily cap=3.
			_, _, c3, _, b3 := srv.checkAndReserveAICall(ctx, nil, tc.kind)
			if b3 != nil {
				t.Fatalf("expected slot 2 reserve to succeed, got %+v", b3)
			}
			c3()
			if got := srv.getIntSetting(ctx, tc.settingKey); got != 2 {
				t.Fatalf("expected persisted usage=2, got %d", got)
			}
			if rem := tc.getDaily(srv).Remaining(tc.dailyKey); rem != 1 {
				t.Fatalf("expected daily remaining=1, got %d", rem)
			}

			// Exhausted starter quota returns 402.
			if _, _, _, _, b := srv.checkAndReserveAICall(ctx, nil, tc.kind); b == nil ||
				b.HTTPStatus != http.StatusPaymentRequired || b.Code != "STARTER_QUOTA_EXCEEDED" {
				t.Fatalf("expected 402 STARTER_QUOTA_EXCEEDED when used==limit, got %+v", b)
			}

			// Reset starter usage and verify daily cap returns 503.
			_ = store.SetSetting(ctx, tc.settingKey, "0")
			if _, _, _, _, b := srv.checkAndReserveAICall(ctx, nil, tc.kind); b == nil ||
				b.HTTPStatus != http.StatusServiceUnavailable || b.Code != "SERVER_DAILY_CAP_REACHED" {
				t.Fatalf("expected 503 SERVER_DAILY_CAP_REACHED, got %+v", b)
			}
			_ = commit1
		})
	}
}

func TestCheckAndReserveAICallAtomicStoreAndPersistErrors(t *testing.T) {
	t.Run("AtomicQuotaStore commit calls atomic increment and daily cap reserve", func(t *testing.T) {
		base := openTestAPIStore(t)
		atomicStore := newFakeAtomicQuotaStore(base)
		srv := NewServer(config.Config{
			AuthMode:             "firebase",
			AllowServerGeminiKey: true,
			GeminiAPIKey:         "srv-key",
			StarterScanLimit:     3,
			ServerDailyScanCap:   4,
		}, atomicStore, nil, nil, nil)
		ctx := verifiedUserCtx("u-atom", "u@example.com")

		_, _, commit, _, block := srv.checkAndReserveAICall(ctx, nil, "scan")
		if block != nil {
			t.Fatalf("unexpected block: %+v", block)
		}
		commit()

		atomicStore.mu.Lock()
		defer atomicStore.mu.Unlock()
		if len(atomicStore.incCalls) != 1 || atomicStore.incCalls[0].key != settingStarterScansUsed || atomicStore.incCalls[0].limit != 3 {
			t.Fatalf("unexpected IncrementQuotaIfUnderLimit calls: %+v", atomicStore.incCalls)
		}
		today := time.Now().UTC().Format("2006-01-02")
		if len(atomicStore.dailyCalls) != 1 || atomicStore.dailyCalls[0].key != "global:scan" ||
			atomicStore.dailyCalls[0].day != today || atomicStore.dailyCalls[0].cap != 4 {
			t.Fatalf("unexpected ReserveGlobalDailyCap calls: %+v", atomicStore.dailyCalls)
		}
		if rem := srv.DailyScanLimiter.Remaining("global:scan"); rem != 3 {
			t.Fatalf("expected daily remaining=3, got %d", rem)
		}
	})

	t.Run("AtomicQuotaStore skips daily reserve when limiter unlimited and cleans up on errors/denied", func(t *testing.T) {
		base := openTestAPIStore(t)
		atomicStore := newFakeAtomicQuotaStore(base)
		atomicStore.incAllowed = false
		atomicStore.dailyErr = errors.New("daily rpc failed")
		srv := NewServer(config.Config{
			AuthMode:             "firebase",
			AllowServerGeminiKey: true,
			GeminiAPIKey:         "srv-key",
			StarterScanLimit:     2,
			ServerDailyScanCap:   -1, // unlimited
		}, atomicStore, nil, nil, nil)
		ctx := verifiedUserCtx("u-atom2", "u@example.com")

		_, _, commit, _, block := srv.checkAndReserveAICall(ctx, nil, "scan")
		if block != nil {
			t.Fatalf("unexpected block: %+v", block)
		}
		commit()

		atomicStore.mu.Lock()
		dailyCallCount := len(atomicStore.dailyCalls)
		atomicStore.mu.Unlock()
		if dailyCallCount != 0 {
			t.Fatalf("expected ReserveGlobalDailyCap to be skipped when limit<0, got %d calls", dailyCallCount)
		}

		// Pre-dispatch dailyErr fails closed with 503 QUOTA_UNAVAILABLE and leaves no leaked in-flight slots.
		atomicStore.incErr = errors.New("inc rpc failed")
		srv.DailyScanLimiter = newUserRateLimiter(2, time.Hour)
		_, _, _, _, block = srv.checkAndReserveAICall(ctx, nil, "scan")
		if block == nil || block.HTTPStatus != http.StatusServiceUnavailable || block.Code != "QUOTA_UNAVAILABLE" {
			t.Fatalf("expected 503 QUOTA_UNAVAILABLE on pre-dispatch daily cap error, got %+v", block)
		}
		srv.quotaMu.Lock()
		if len(srv.inFlightStarter) != 0 || len(srv.inFlightDaily) != 0 {
			srv.quotaMu.Unlock()
			t.Fatalf("in-flight leak after daily cap error: starter=%d daily=%d", len(srv.inFlightStarter), len(srv.inFlightDaily))
		}
		srv.quotaMu.Unlock()

		// Clear dailyErr: incErr still cleans up in-flight slots on commit.
		atomicStore.dailyErr = nil
		_, _, commit2, _, block := srv.checkAndReserveAICall(ctx, nil, "scan")
		if block != nil {
			t.Fatalf("unexpected block: %+v", block)
		}
		commit2()

		srv.quotaMu.Lock()
		leftStarter := len(srv.inFlightStarter)
		leftDaily := len(srv.inFlightDaily)
		srv.quotaMu.Unlock()
		if leftStarter != 0 || leftDaily != 0 {
			t.Fatalf("in-flight leak: starter=%d daily=%d", leftStarter, leftDaily)
		}
	})

	t.Run("non-atomic SetSetting error still frees in-flight slots", func(t *testing.T) {
		base := openTestAPIStore(t)
		errStore := &errSettingStore{Store: base, setErr: errors.New("disk full")}
		srv := NewServer(config.Config{
			AuthMode:             "firebase",
			AllowServerGeminiKey: true,
			GeminiAPIKey:         "srv-key",
			StarterScanLimit:     2,
			ServerDailyScanCap:   5,
		}, errStore, nil, nil, nil)
		ctx := verifiedUserCtx("u-err", "u@example.com")

		_, _, commit, _, block := srv.checkAndReserveAICall(ctx, nil, "scan")
		if block != nil {
			t.Fatalf("unexpected block: %+v", block)
		}
		commit()

		srv.quotaMu.Lock()
		leftStarter := len(srv.inFlightStarter)
		leftDaily := len(srv.inFlightDaily)
		srv.quotaMu.Unlock()
		if leftStarter != 0 || leftDaily != 0 {
			t.Fatalf("in-flight leak after SetSetting error: starter=%d daily=%d", leftStarter, leftDaily)
		}
	})

	t.Run("commit persists even after request context cancellation", func(t *testing.T) {
		base := openTestAPIStore(t)
		srv := NewServer(config.Config{
			AuthMode:             "firebase",
			AllowServerGeminiKey: true,
			GeminiAPIKey:         "srv-key",
			StarterScanLimit:     2,
			ServerDailyScanCap:   5,
		}, base, nil, nil, nil)
		reqCtx, cancel := context.WithCancel(verifiedUserCtx("u-cancel", "u@example.com"))
		_, _, commit, _, block := srv.checkAndReserveAICall(reqCtx, nil, "scan")
		if block != nil {
			t.Fatalf("unexpected block: %+v", block)
		}
		cancel()
		commit()
		if got := srv.getIntSetting(context.Background(), settingStarterScansUsed); got != 1 {
			t.Fatalf("expected persisted usage=1 after cancelled request ctx commit, got %d", got)
		}
	})
}

func TestCheckAndReserveAICallConcurrency(t *testing.T) {
	t.Run("starter quota exactness under race", func(t *testing.T) {
		store := openTestAPIStore(t)
		const limit = 5
		const callers = 25
		srv := NewServer(config.Config{
			AuthMode:             "firebase",
			AllowServerGeminiKey: true,
			GeminiAPIKey:         "srv-key",
			StarterScanLimit:     limit,
			ServerDailyScanCap:   100,
		}, store, nil, nil, nil)
		srv.IPBurstLimiter = newUserRateLimiter(100, time.Hour)
		ctx := verifiedUserCtx("u-race", "u@example.com")

		start := make(chan struct{})
		var reserved, denied atomic.Int64
		var wg sync.WaitGroup
		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, _, commit, _, block := srv.checkAndReserveAICall(ctx, nil, "scan")
				if block != nil {
					if block.Code != "STARTER_QUOTA_EXCEEDED" {
						t.Errorf("unexpected block code: %s", block.Code)
					}
					denied.Add(1)
					return
				}
				reserved.Add(1)
				commit()
			}()
		}
		close(start)
		wg.Wait()

		if got := reserved.Load(); got != limit {
			t.Fatalf("reserved = %d, want %d", got, limit)
		}
		if got := denied.Load(); got != callers-limit {
			t.Fatalf("denied = %d, want %d", got, callers-limit)
		}
		if got := srv.getIntSetting(ctx, settingStarterScansUsed); got != limit {
			t.Fatalf("persisted scans used = %d, want %d", got, limit)
		}
		srv.quotaMu.Lock()
		leftStarter := len(srv.inFlightStarter)
		leftDaily := len(srv.inFlightDaily)
		srv.quotaMu.Unlock()
		if leftStarter != 0 || leftDaily != 0 {
			t.Fatalf("in-flight maps not empty: starter=%d daily=%d", leftStarter, leftDaily)
		}
	})

	t.Run("daily cap exactness under race across users", func(t *testing.T) {
		base := openTestAPIStore(t)
		atomicStore := newFakeAtomicQuotaStore(base)
		const dailyCap = 4
		const callers = 20
		srv := NewServer(config.Config{
			AuthMode:             "firebase",
			AllowServerGeminiKey: true,
			GeminiAPIKey:         "srv-key",
			StarterScanLimit:     10,
			ServerDailyScanCap:   dailyCap,
		}, atomicStore, nil, nil, nil)

		start := make(chan struct{})
		var reserved, denied atomic.Int64
		var wg sync.WaitGroup
		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				ctx := verifiedUserCtx("u-"+strconv.Itoa(id), "u"+strconv.Itoa(id)+"@example.com")
				<-start
				_, _, commit, _, block := srv.checkAndReserveAICall(ctx, nil, "scan")
				if block != nil {
					if block.Code != "SERVER_DAILY_CAP_REACHED" {
						t.Errorf("unexpected block code: %s", block.Code)
					}
					denied.Add(1)
					return
				}
				reserved.Add(1)
				commit()
			}(i)
		}
		close(start)
		wg.Wait()

		if got := reserved.Load(); got != dailyCap {
			t.Fatalf("reserved = %d, want %d", got, dailyCap)
		}
		if got := denied.Load(); got != callers-dailyCap {
			t.Fatalf("denied = %d, want %d", got, callers-dailyCap)
		}
		if rem := srv.DailyScanLimiter.Remaining("global:scan"); rem != 0 {
			t.Fatalf("DailyScanLimiter remaining = %d, want 0", rem)
		}
	})
}

func TestMarkUserKeyInvalidIfAuthError(t *testing.T) {
	store := openTestAPIStore(t)
	srv := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil)
	ctx := context.Background()

	// Guards: nil error, non-settings source, nil store.
	if srv.markUserKeyInvalidIfAuthError(ctx, "settings", nil) {
		t.Fatal("nil error should return false")
	}
	if srv.markUserKeyInvalidIfAuthError(ctx, "env", errors.New("API_KEY_INVALID")) {
		t.Fatal("env keySource should return false")
	}
	if srv.markUserKeyInvalidIfAuthError(ctx, "vertex", errors.New("status 401")) {
		t.Fatal("vertex keySource should return false")
	}
	nilStoreSrv := &Server{}
	if nilStoreSrv.markUserKeyInvalidIfAuthError(ctx, "settings", errors.New("API_KEY_INVALID")) {
		t.Fatal("nil store should return false")
	}

	// Non-auth errors do not mark key invalid.
	for _, msg := range []string{"context deadline exceeded", "status 500 internal error", "status 429 quota"} {
		if srv.markUserKeyInvalidIfAuthError(ctx, "settings", errors.New(msg)) {
			t.Errorf("non-auth error %q should return false", msg)
		}
	}
	if got, _ := store.GetSetting(ctx, settingGeminiKeyStatus); got != "" {
		t.Fatalf("expected status unchanged after non-auth errors, got %q", got)
	}

	// Auth errors mark key invalid (case-insensitive).
	authMsgs := []string{
		"googleapi: Error 400, API_KEY_INVALID",
		"api key not valid. Please pass a valid key.",
		"rpc error: PERMISSION_DENIED",
		"upstream returned Status 401 unauthorized",
		"upstream returned status 403 forbidden",
	}
	for _, msg := range authMsgs {
		_ = store.SetSetting(ctx, settingGeminiKeyStatus, "valid")
		if !srv.markUserKeyInvalidIfAuthError(ctx, "settings", errors.New(msg)) {
			t.Errorf("auth error %q should return true", msg)
		}
		if got, _ := store.GetSetting(ctx, settingGeminiKeyStatus); got != "invalid" {
			t.Errorf("auth error %q: status = %q, want invalid", msg, got)
		}
	}
}

func TestWriteCodeErrorRedactsSecrets(t *testing.T) {
	// Assemble a synthetic key pattern at runtime so static scanners do not flag test code.
	fakeKey := "AI" + "za" + strings.Repeat("B", 35)
	rec := httptest.NewRecorder()
	writeCodeError(rec, http.StatusBadGateway, "UPSTREAM_FAILED", "call failed with key "+fakeKey)

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusBadGateway)
	}
	var payload map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal response: %v (body=%s)", err, rec.Body.String())
	}
	if payload["code"] != "UPSTREAM_FAILED" {
		t.Fatalf("code = %q, want UPSTREAM_FAILED", payload["code"])
	}
	if strings.Contains(payload["error"], fakeKey) || !strings.Contains(payload["error"], "[REDACTED_API_KEY]") {
		t.Fatalf("expected secret redaction in error message, got %q", payload["error"])
	}
}

func TestEncryptDecryptUserAPIKey(t *testing.T) {
	t.Run("empty or whitespace skips vault", func(t *testing.T) {
		srv := &Server{VaultErr: errors.New("should not be hit")}
		enc, err := srv.encryptUserAPIKey(context.Background(), "   ")
		if err != nil || enc != "" {
			t.Fatalf("encrypt empty = (%q, %v), want (\"\", nil)", enc, err)
		}
		dec, err := srv.decryptUserAPIKey(context.Background(), "\t ")
		if err != nil || dec != "" {
			t.Fatalf("decrypt empty = (%q, %v), want (\"\", nil)", dec, err)
		}
	})

	t.Run("VaultErr propagates", func(t *testing.T) {
		sentinel := errors.New("vault broken")
		srv := &Server{VaultErr: sentinel}
		if _, err := srv.encryptUserAPIKey(context.Background(), "secret"); !errors.Is(err, sentinel) {
			t.Fatalf("encrypt err = %v, want %v", err, sentinel)
		}
		if _, err := srv.decryptUserAPIKey(context.Background(), "secret"); !errors.Is(err, sentinel) {
			t.Fatalf("decrypt err = %v, want %v", err, sentinel)
		}
	})

	t.Run("nil Vault fails closed in firebase or firestore mode, passthrough otherwise", func(t *testing.T) {
		for _, cfg := range []config.Config{
			{AuthMode: "firebase", StorageBackend: "sqlite"},
			{AuthMode: "none", StorageBackend: "firestore"},
		} {
			srv := &Server{Cfg: cfg}
			if _, err := srv.encryptUserAPIKey(context.Background(), "secret"); err == nil {
				t.Errorf("cfg=%+v: expected encrypt error with nil Vault", cfg)
			}
			if _, err := srv.decryptUserAPIKey(context.Background(), "secret"); err == nil {
				t.Errorf("cfg=%+v: expected decrypt error with nil Vault", cfg)
			}
		}

		srv := &Server{Cfg: config.Config{AuthMode: "none", StorageBackend: "sqlite"}}
		enc, err := srv.encryptUserAPIKey(context.Background(), "  plain-key  ")
		if err != nil || enc != "plain-key" {
			t.Fatalf("passthrough encrypt = (%q, %v), want (\"plain-key\", nil)", enc, err)
		}
		dec, err := srv.decryptUserAPIKey(context.Background(), "  plain-key  ")
		if err != nil || dec != "plain-key" {
			t.Fatalf("passthrough decrypt = (%q, %v), want (\"plain-key\", nil)", dec, err)
		}
	})

	t.Run("Vault roundtrip binds to UID and falls back to DefaultUserID", func(t *testing.T) {
		srv := &Server{Vault: newTestQuotaVault(t)}

		// Empty UID uses db.DefaultUserID for both encrypt and decrypt.
		encDefault, err := srv.encryptUserAPIKey(context.Background(), "  my-secret  ")
		if err != nil {
			t.Fatalf("encrypt default: %v", err)
		}
		if strings.Contains(encDefault, "my-secret") {
			t.Fatalf("ciphertext should not contain plaintext: %q", encDefault)
		}
		decDefault, err := srv.decryptUserAPIKey(db.WithUserID(context.Background(), db.DefaultUserID), encDefault)
		if err != nil || decDefault != "my-secret" {
			t.Fatalf("decrypt default = (%q, %v), want (\"my-secret\", nil)", decDefault, err)
		}

		// Cross-UID decryption fails.
		otherCtx := db.WithUserID(context.Background(), "other-uid")
		if _, err := srv.decryptUserAPIKey(otherCtx, encDefault); err == nil {
			t.Fatal("expected decrypt with different UID to fail")
		}
	})
}

func TestUserQuotaLockDeterminismAndBounds(t *testing.T) {
	srv := &Server{}
	mu1 := srv.userQuotaLock("user-abc")
	mu2 := srv.userQuotaLock("user-abc")
	if mu1 != mu2 {
		t.Fatal("expected userQuotaLock to return the same mutex for the same UID")
	}
	inBounds := false
	for i := range srv.userQuotaStripes {
		if &srv.userQuotaStripes[i] == mu1 {
			inBounds = true
			break
		}
	}
	if !inBounds {
		t.Fatal("expected userQuotaLock pointer to belong to srv.userQuotaStripes")
	}
}

func TestQuotaFailClosedAndDurableDailyPreReserve(t *testing.T) {
	t.Run("corrupt and negative starter counters fail closed", func(t *testing.T) {
		for _, bad := range []string{"abc", "-3", "NaN"} {
			base := openTestAPIStore(t)
			srv := NewServer(config.Config{
				AuthMode:             "firebase",
				AllowServerGeminiKey: true,
				GeminiAPIKey:         "srv-key",
				StarterScanLimit:     5,
				ServerDailyScanCap:   10,
			}, base, nil, nil, nil)
			ctx := verifiedUserCtx("u-corrupt", "c@example.com")
			if err := base.SetSetting(ctx, settingStarterScansUsed, bad); err != nil {
				t.Fatalf("SetSetting(%q): %v", bad, err)
			}
			_, _, _, _, block := srv.checkAndReserveAICall(ctx, nil, "scan")
			if block == nil || block.HTTPStatus != http.StatusPaymentRequired || block.Code != "STARTER_QUOTA_EXCEEDED" {
				t.Fatalf("bad=%q expected 402 STARTER_QUOTA_EXCEEDED, got %+v", bad, block)
			}
		}
	})

	t.Run("store read error fails closed with 503 QUOTA_UNAVAILABLE", func(t *testing.T) {
		base := openTestAPIStore(t)
		errStore := &errSettingStore{Store: base, getErr: errors.New("firestore unavailable")}
		srv := NewServer(config.Config{
			AuthMode:             "firebase",
			AllowServerGeminiKey: true,
			GeminiAPIKey:         "srv-key",
			StarterScanLimit:     5,
			ServerDailyScanCap:   10,
		}, errStore, nil, nil, nil)
		ctx := verifiedUserCtx("u-readerr", "r@example.com")
		_, _, _, _, block := srv.checkAndReserveAICall(ctx, nil, "scan")
		if block == nil || block.HTTPStatus != http.StatusServiceUnavailable || block.Code != "QUOTA_UNAVAILABLE" {
			t.Fatalf("expected 503 QUOTA_UNAVAILABLE on GetSetting error, got %+v", block)
		}
	})

	t.Run("pre-dispatch ReserveGlobalDailyCap blocks across fresh instance limiter", func(t *testing.T) {
		base := openTestAPIStore(t)
		today := time.Now().UTC().Format("2006-01-02")
		atomicBase, ok := base.(db.AtomicQuotaStore)
		if !ok {
			t.Fatal("expected SQLite test store to implement db.AtomicQuotaStore")
		}
		if allowed, err := atomicBase.ReserveGlobalDailyCap(context.Background(), "global:scan", today, 1); err != nil || !allowed {
			t.Fatalf("seed daily cap failed: allowed=%v err=%v", allowed, err)
		}
		// New Server simulates a fresh Cloud Run instance whose in-memory DailyScanLimiter is empty.
		srv := NewServer(config.Config{
			AuthMode:             "firebase",
			AllowServerGeminiKey: true,
			GeminiAPIKey:         "srv-key",
			StarterScanLimit:     5,
			ServerDailyScanCap:   1,
		}, base, nil, nil, nil)
		ctx := verifiedUserCtx("u-fresh", "f@example.com")
		_, _, _, _, block := srv.checkAndReserveAICall(ctx, nil, "scan")
		if block == nil || block.HTTPStatus != http.StatusServiceUnavailable || block.Code != "SERVER_DAILY_CAP_REACHED" {
			t.Fatalf("expected 503 SERVER_DAILY_CAP_REACHED across fresh instance, got %+v", block)
		}
		srv.quotaMu.Lock()
		if len(srv.inFlightStarter) != 0 || len(srv.inFlightDaily) != 0 {
			srv.quotaMu.Unlock()
			t.Fatalf("in-flight leak: starter=%d daily=%d", len(srv.inFlightStarter), len(srv.inFlightDaily))
		}
		srv.quotaMu.Unlock()
	})

	t.Run("non-atomic commit does not overwrite corrupt counter", func(t *testing.T) {
		base := openTestAPIStore(t)
		nonAtomic := struct{ db.Store }{Store: base}
		srv := NewServer(config.Config{
			AuthMode:             "firebase",
			AllowServerGeminiKey: true,
			GeminiAPIKey:         "srv-key",
			StarterScanLimit:     5,
			ServerDailyScanCap:   10,
		}, nonAtomic, nil, nil, nil)
		ctx := verifiedUserCtx("u-na", "na@example.com")
		_, _, commit, _, block := srv.checkAndReserveAICall(ctx, nil, "scan")
		if block != nil {
			t.Fatalf("unexpected block: %+v", block)
		}
		if err := base.SetSetting(ctx, settingStarterScansUsed, "corrupt"); err != nil {
			t.Fatalf("corrupt setting: %v", err)
		}
		commit()
		got, _ := base.GetSetting(ctx, settingStarterScansUsed)
		if got != "corrupt" {
			t.Fatalf("non-atomic commit overwrote corrupt counter with %q", got)
		}
	})
}

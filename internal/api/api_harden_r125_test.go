package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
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

type failingDailyQuotaStoreR125 struct {
	*fakeAtomicQuotaStore
	failDailyOnce atomic.Bool
	failInc       atomic.Bool
}

func (s *failingDailyQuotaStoreR125) IncrementQuotaIfUnderLimit(ctx context.Context, key string, limit int) (int, bool, error) {
	if s.failInc.Load() {
		return 0, false, errors.New("synthetic quota increment failure")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.persisted[key]
	if cur >= limit {
		return cur, false, nil
	}
	cur++
	s.persisted[key] = cur
	if err := s.Store.SetSetting(ctx, key, strconv.Itoa(cur)); err != nil {
		return cur - 1, false, err
	}
	return cur, true, nil
}

func (s *failingDailyQuotaStoreR125) ReserveGlobalDailyCap(ctx context.Context, key, day string, capLimit int) (bool, error) {
	if s.failDailyOnce.CompareAndSwap(true, false) {
		return false, errors.New("synthetic daily cap failure")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	pk := key + ":" + day
	cur := s.persisted[pk]
	if cur >= capLimit {
		return false, nil
	}
	s.persisted[pk] = cur + 1
	return true, nil
}

func TestRevocationCrossBoundaryAndCacheEvictionRaceR125(t *testing.T) {
	base := openTestAPIStore(t)
	srv := NewServer(config.Config{AuthMode: " firebase "}, base, nil, nil, nil)

	uid := "uid-boundary-r125"
	uCtx := verifiedUserCtx(uid, "boundary-r125@example.test")
	watermark := time.Now().UnixNano()
	if err := base.SetSetting(uCtx, settingSessionRevokedAfter, strconv.FormatInt(watermark, 10)); err != nil {
		t.Fatalf("SetSetting revocation: %v", err)
	}
	srv.invalidateRevocationCache(uid)

	// Exact nanosecond boundary for session tokens.
	if !srv.isSessionRevoked(uCtx, uid, watermark-1) {
		t.Fatalf("expected issuedAt=watermark-1 to be revoked")
	}
	if srv.isSessionRevoked(uCtx, uid, watermark) {
		t.Fatalf("expected issuedAt=watermark to be allowed")
	}

	// Second-granularity ID token boundary uses end-of-second inclusive comparison.
	iatSec := watermark / 1_000_000_000
	if srv.isIDTokenRevoked(uCtx, &auth.User{UID: uid, IssuedAt: iatSec}) {
		t.Fatalf("expected ID token issued in same second as watermark to be allowed")
	}
	if !srv.isIDTokenRevoked(uCtx, &auth.User{UID: uid, IssuedAt: iatSec - 1}) {
		t.Fatalf("expected ID token issued before watermark second to be revoked")
	}

	// Corrupt and negative revocation watermarks fail closed (use isolated store so eviction loop below populates cache).
	badBase := openTestAPIStore(t)
	badSrv := NewServer(config.Config{AuthMode: " firebase "}, badBase, nil, nil, nil)
	for i, bad := range []string{"not-a-timestamp", "-42"} {
		badUID := fmt.Sprintf("uid-bad-rev-r125-%d", i)
		badCtx := verifiedUserCtx(badUID, fmt.Sprintf("bad-rev-%d@example.test", i))
		if err := badBase.SetSetting(badCtx, settingSessionRevokedAfter, bad); err != nil {
			t.Fatalf("SetSetting bad=%q: %v", bad, err)
		}
		badSrv.invalidateRevocationCache(badUID)
		if !badSrv.isSessionRevoked(badCtx, badUID, watermark+1000) {
			t.Fatalf("expected corrupt/negative %q to fail closed for session", bad)
		}
		if !badSrv.isIDTokenRevoked(badCtx, &auth.User{UID: badUID, IssuedAt: iatSec + 60}) {
			t.Fatalf("expected corrupt/negative %q to fail closed for id_token", bad)
		}
	}

	// Exercise Voice HandleWS CheckRevoked wiring under normalized AuthMode (" firebase ").
	revokedVoiceCtx := auth.WithSessionIssuedAt(uCtx, watermark-10)
	reqWSRevoked := httptest.NewRequest(http.MethodGet, "https://shelfbox.example.test/ws/voice", nil).WithContext(revokedVoiceCtx)
	recWSRevoked := httptest.NewRecorder()
	srv.Voice.HandleWS(recWSRevoked, reqWSRevoked)
	if recWSRevoked.Code != http.StatusUnauthorized {
		t.Fatalf("Voice HandleWS with revoked session status = %d body=%s, want 401", recWSRevoked.Code, recWSRevoked.Body.String())
	}

	// Concurrent cache population/eviction (>1024 entries) interleaved with logout & invalidation.
	const totalUIDs = 1050
	var wg sync.WaitGroup
	const workers = 16
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for i := workerID; i < totalUIDs; i += workers {
				id := fmt.Sprintf("uid-evict-r125-%d", i)
				ctx := verifiedUserCtx(id, fmt.Sprintf("evict-%d@example.test", i))
				_ = srv.isSessionRevoked(ctx, id, watermark)
				if i%128 == 0 {
					req := httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil).WithContext(ctx)
					rec := httptest.NewRecorder()
					srv.handleAuthLogout(rec, req)
					if rec.Code != http.StatusOK {
						t.Errorf("logout %s status = %d", id, rec.Code)
					}
					srv.invalidateRevocationCache(id)
				}
			}
		}(w)
	}
	wg.Wait()

	srv.revocationCacheMu.RLock()
	cacheLen := len(srv.revocationCache)
	srv.revocationCacheMu.RUnlock()
	if cacheLen > 1024 {
		t.Fatalf("revocationCache exceeded bound: %d > 1024", cacheLen)
	}
}

func TestQuotaCommitLockOrderingAndFailureIsolationR125(t *testing.T) {
	base := openTestAPIStore(t)
	inner := newFakeAtomicQuotaStore(base)
	store := &failingDailyQuotaStoreR125{fakeAtomicQuotaStore: inner}

	srv := NewServer(config.Config{
		AuthMode:             "firebase",
		AllowServerGeminiKey: true,
		GeminiAPIKey:         "dummy-server-key-r125",
		StarterScanLimit:     2,
		ServerDailyScanCap:   3,
	}, store, nil, nil, nil)
	srv.IPBurstLimiter = newUserRateLimiter(100, time.Hour)
	srv.DailySummaryLimiter = newUserRateLimiter(3, time.Hour)
	srv.SummaryLimiter = newUserRateLimiter(1, time.Hour)

	// 1. reserveSummaryQuota releases in-flight slots cleanly on ReserveGlobalDailyCap error.
	userA := verifiedUserCtx("uid-sum-a-r125", "sum-a-r125@example.test")
	userB := verifiedUserCtx("uid-sum-b-r125", "sum-b-r125@example.test")
	store.failDailyOnce.Store(true)
	if srv.reserveSummaryQuota(userA) {
		t.Fatalf("expected reserveSummaryQuota to fail closed when daily cap store errors")
	}
	// After failure drains cleanly, userA still gets its 1 allowed summary and userB is unaffected.
	if !srv.reserveSummaryQuota(userA) {
		t.Fatalf("expected userA retry after daily cap error to succeed")
	}
	if srv.reserveSummaryQuota(userA) {
		t.Fatalf("expected userA second summary to hit per-user limit 1")
	}
	if !srv.reserveSummaryQuota(userB) {
		t.Fatalf("expected userB to remain unaffected by userA quota exhaustion")
	}

	// 2. checkAndReserveAICall handles daily cap store failure & commit error without leaking in-flight maps.
	scanCtx := verifiedUserCtx("uid-scan-r125", "scan-r125@example.test")
	store.failDailyOnce.Store(true)
	req := httptest.NewRequest(http.MethodPost, "/api/scans", nil).WithContext(scanCtx)
	req.RemoteAddr = "192.0.2.77:12345"
	if _, _, _, _, block := srv.checkAndReserveAICall(scanCtx, req, "scan"); block == nil || block.Code != "QUOTA_UNAVAILABLE" {
		t.Fatalf("expected QUOTA_UNAVAILABLE on daily cap error, got %+v", block)
	}

	store.failInc.Store(true)
	_, _, commit, release, block := srv.checkAndReserveAICall(scanCtx, req, "scan")
	if block != nil {
		t.Fatalf("unexpected block: %+v", block)
	}
	commit()
	commit()
	release()
	store.failInc.Store(false)

	// 3. Non-atomic SQLite fallback under concurrent commit/release idempotency.
	plainStore := openTestAPIStore(t)
	plainSrv := NewServer(config.Config{
		AuthMode:             "firebase",
		AllowServerGeminiKey: true,
		GeminiAPIKey:         "dummy-plain-key-r125",
		StarterScanLimit:     3,
		ServerDailyScanCap:   3,
	}, plainStore, nil, nil, nil)
	plainSrv.IPBurstLimiter = newUserRateLimiter(100, time.Hour)
	plainCtx := verifiedUserCtx("uid-plain-r125", "plain-r125@example.test")

	const workers = 10
	var wg sync.WaitGroup
	var committed atomic.Int32
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			r := httptest.NewRequest(http.MethodPost, "/api/scans", nil).WithContext(plainCtx)
			r.RemoteAddr = "192.0.2.88:12345"
			_, _, c, rel, blk := plainSrv.checkAndReserveAICall(plainCtx, r, "scan")
			if blk != nil {
				return
			}
			if idx%3 == 0 {
				rel()
				rel()
				c()
				return
			}
			committed.Add(1)
			c()
			c()
			rel()
		}(i)
	}
	wg.Wait()

	if got := plainSrv.getIntSetting(plainCtx, settingStarterScansUsed); got != int(committed.Load()) || got > 3 {
		t.Fatalf("plain starter_scans_used = %d, committed = %d (limit=3)", got, committed.Load())
	}

	for _, s := range []*Server{srv, plainSrv} {
		s.quotaMu.Lock()
		if len(s.inFlightStarter) != 0 || len(s.inFlightDaily) != 0 || len(s.inFlightSummary) != 0 {
			t.Fatalf("leaked in-flight maps: starter=%v daily=%v summary=%v", s.inFlightStarter, s.inFlightDaily, s.inFlightSummary)
		}
		s.quotaMu.Unlock()
	}

	// 4. markUserKeyInvalidIfMatching resists poisoning when rotated key shares prefix/suffix fingerprint.
	vault := newTestQuotaVault(t)
	srv.Vault = vault
	srv.VaultErr = nil
	keyUID := "uid-fp-collision-r125"
	keyCtx := verifiedUserCtx(keyUID, "fp-r125@example.test")
	oldKey := fakeTestKey("R125SamePrefixAAAA1111SuffixXYZ")
	newKey := fakeTestKey("R125SamePrefixBBBB2222SuffixXYZ")
	if crypto.Fingerprint(oldKey) != crypto.Fingerprint(newKey) {
		t.Fatalf("expected test keys to share masked fingerprint")
	}
	encNew, err := srv.encryptUserAPIKey(keyCtx, newKey)
	if err != nil {
		t.Fatalf("encrypt newKey: %v", err)
	}
	_ = base.SetSetting(keyCtx, settingGeminiKey, encNew)
	_ = base.SetSetting(keyCtx, settingGeminiFingerprint, crypto.Fingerprint(newKey))
	_ = base.SetSetting(keyCtx, settingGeminiKeyStatus, "valid")

	var kwg sync.WaitGroup
	for i := 0; i < 8; i++ {
		kwg.Add(1)
		go func() {
			defer kwg.Done()
			srv.markUserKeyInvalidIfMatching(keyCtx, "settings", oldKey, errors.New("API_KEY_INVALID"))
		}()
	}
	kwg.Wait()

	if st, err := base.GetSetting(keyCtx, settingGeminiKeyStatus); err != nil || st != "valid" {
		t.Fatalf("stale matching-fingerprint key poisoned rotated key: status=%q err=%v", st, err)
	}
}

func TestCoverSourceURLAndOriginSanitizationParityR125(t *testing.T) {
	t.Parallel()

	badCoverURLs := []string{
		"https://example.test:0443/cover.jpg",
		"http://example.test:08080/cover.jpg",
		"https://example.test:0/cover.jpg",
		"https://example.test:65536/cover.jpg",
		"https://example.test:/cover.jpg",
		"https://example.test:abc/cover.jpg",
		"https://example.test\\evil/cover.jpg",
		"https://example.test%2fbad/cover.jpg",
		"https://example.test\x00/cover.jpg",
		"https://example.test/\x7f",
		"https://example.test/\xff.jpg",
		"https://user:pass@example.test/cover.jpg",
		"https:opaque/cover.jpg",
		"javascript:alert(1)",
		"https://example.test/" + strings.Repeat("a", maxItemURLLen),
	}
	for _, raw := range badCoverURLs {
		if err := validateCoverSourceURL(raw); err == nil {
			t.Errorf("validateCoverSourceURL(%q) = nil, want error", raw)
		}
	}
	for _, raw := range []string{"", "   ", "https://example.test/c.jpg", "http://[::1]:8080/c.jpg", "https://example.test:443/c.jpg"} {
		if err := validateCoverSourceURL(raw); err != nil {
			t.Errorf("validateCoverSourceURL(%q) unexpected err: %v", raw, err)
		}
	}

	// sanitizeOriginPatterns drops non-canonical leading-zero ports, wildcards, paths, userinfo, and controls.
	origins := sanitizeOriginPatterns("https://shelfbox.example.test:0443", []string{
		"https://app.example.test",
		"https://*.example.test",
		"https://bad.example.test:08080",
		"https://bad.example.test/path",
		"https://user@bad.example.test",
		"https://ok.example.test:8443",
		"https://ok.example.test:8443",
	})
	if len(origins) != 2 || origins[0] != "app.example.test" || origins[1] != "ok.example.test:8443" {
		t.Fatalf("sanitizeOriginPatterns = %v, want [app.example.test ok.example.test:8443]", origins)
	}

	// sanitizeCSVCell guards ASCII, fullwidth, NBSP, Cf, and invalid UTF-8 leading formula prefixes.
	for _, dangerous := range []string{"=1+1", " =1+1", "\u00a0+1", "\u200b\u202e@cmd", "\xff-2", "\uff1dSUM(A1)", "\tSAFE", "|pipe"} {
		got := sanitizeCSVCell(dangerous)
		if !strings.HasPrefix(got, "'") {
			t.Errorf("sanitizeCSVCell(%q) = %q, want leading apostrophe", dangerous, got)
		}
	}
	for _, safe := range []string{"", "Plain Title", "ISBN 9780000000000"} {
		if got := sanitizeCSVCell(safe); got != safe {
			t.Errorf("sanitizeCSVCell(%q) = %q, want unchanged", safe, got)
		}
	}

	// userRateLimiter concurrency + fail-closed limit=0 + unlimited limit<0.
	zeroLim := newUserRateLimiter(0, time.Minute)
	if zeroLim.Allow("u") || zeroLim.CanAllow("u") || zeroLim.Remaining("u") != 0 {
		t.Fatalf("limit=0 limiter must fail closed")
	}
	unlim := newUserRateLimiter(-1, time.Minute)
	if !unlim.Allow("u") || !unlim.CanAllow("u") {
		t.Fatalf("limit<0 limiter must allow")
	}
	lim := newUserRateLimiter(5, time.Hour)
	var allowed atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = lim.CanAllow("shared-r125")
			_ = lim.Remaining("shared-r125")
			if lim.Allow("shared-r125") {
				allowed.Add(1)
			}
		}()
	}
	wg.Wait()
	if got := allowed.Load(); got != 5 {
		t.Fatalf("concurrent rate limiter allowed = %d, want 5", got)
	}
	_ = db.DefaultUserID
}

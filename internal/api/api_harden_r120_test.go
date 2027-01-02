package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/auth"
	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/crypto"
	"github.com/jpaquay/shelfbox/internal/db"
)

type hookedRevocationStoreR120 struct {
	db.Store
	onGetSetting func(key string)
}

func (s *hookedRevocationStoreR120) GetSetting(ctx context.Context, key string) (string, error) {
	val, err := s.Store.GetSetting(ctx, key)
	if s.onGetSetting != nil {
		s.onGetSetting(key)
	}
	return val, err
}

func TestRevocationCacheEpochNoStaleRepopulationR120(t *testing.T) {
	base := openTestAPIStore(t)
	uid := "uid-rev-epoch-r120"
	readEntered := make(chan struct{})
	releaseRead := make(chan struct{})
	var once sync.Once

	store := &hookedRevocationStoreR120{
		Store: base,
		onGetSetting: func(key string) {
			if key == settingSessionRevokedAfter {
				once.Do(func() {
					close(readEntered)
					<-releaseRead
				})
			}
		},
	}

	srv := NewServer(config.Config{AuthMode: "firebase"}, store, nil, nil, nil)
	ctx := verifiedUserCtx(uid, "user-rev-r120@example.test")

	var staleRevoked atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		// Reads empty revocation timestamp, then pauses before attempting cache populate.
		staleRevoked.Store(srv.isSessionRevoked(ctx, uid, time.Now().Add(-time.Minute).UnixNano()))
	}()

	<-readEntered
	revokedAt := time.Now().UnixNano()
	if err := base.SetSetting(ctx, settingSessionRevokedAfter, strconv.FormatInt(revokedAt, 10)); err != nil {
		t.Fatalf("SetSetting revocation: %v", err)
	}
	srv.invalidateRevocationCache(uid)
	close(releaseRead)
	wg.Wait()

	if staleRevoked.Load() {
		t.Fatalf("in-flight pre-logout read should have observed unrevoked state")
	}

	// Because invalidation bumped revocationEpoch while the read was in flight,
	// the stale value must NOT have repopulated the cache.
	if !srv.isSessionRevoked(ctx, uid, revokedAt-1) {
		t.Fatalf("expected session issued before revocation to be revoked after cache epoch bump")
	}
	if srv.isSessionRevoked(ctx, uid, revokedAt+1) {
		t.Fatalf("expected session issued after revocation to remain valid")
	}
}

func TestConcurrentAuthLogoutMonotonicRevocationR120(t *testing.T) {
	base := openTestAPIStore(t)
	uid := "uid-logout-r120"
	srv := NewServer(config.Config{AuthMode: "firebase"}, base, nil, nil, nil)
	ctx := verifiedUserCtx(uid, "user-logout-r120@example.test")
	olderIssued := time.Now().Add(-time.Minute).UnixNano()

	const workers = 12
	var wg sync.WaitGroup
	var okCount atomic.Int32
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil).WithContext(ctx)
			rec := httptest.NewRecorder()
			srv.handleAuthLogout(rec, req)
			if rec.Code == http.StatusOK {
				okCount.Add(1)
			}
			// Interleave revocation checks concurrently with logouts.
			_ = srv.isSessionRevoked(ctx, uid, olderIssued)
		}(i)
	}
	wg.Wait()

	if got := okCount.Load(); got != workers {
		t.Fatalf("expected %d logout 200 responses, got %d", workers, got)
	}
	raw, err := base.GetSetting(ctx, settingSessionRevokedAfter)
	if err != nil {
		t.Fatalf("GetSetting revocation: %v", err)
	}
	ts, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || ts <= olderIssued {
		t.Fatalf("invalid revocation watermark %q (olderIssued=%d, err=%v)", raw, olderIssued, err)
	}
	if !srv.isSessionRevoked(ctx, uid, olderIssued) {
		t.Fatalf("expected pre-logout session to be revoked")
	}
}

type blockingAtomicQuotaStoreR120 struct {
	*fakeAtomicQuotaStore
	onReserveDaily func(key string)
}

func (b *blockingAtomicQuotaStoreR120) IncrementQuotaIfUnderLimit(ctx context.Context, key string, limit int) (int, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.incErr != nil {
		return 0, false, b.incErr
	}
	cur := b.persisted[key]
	if cur >= limit {
		return cur, false, nil
	}
	cur++
	b.persisted[key] = cur
	if err := b.Store.SetSetting(ctx, key, strconv.Itoa(cur)); err != nil {
		return cur - 1, false, err
	}
	return cur, true, nil
}

func (b *blockingAtomicQuotaStoreR120) ReserveGlobalDailyCap(ctx context.Context, key, day string, capLimit int) (bool, error) {
	if b.onReserveDaily != nil {
		b.onReserveDaily(key)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.dailyErr != nil {
		return false, b.dailyErr
	}
	pk := key + ":" + day
	cur := b.persisted[pk]
	if cur >= capLimit {
		return false, nil
	}
	b.persisted[pk] = cur + 1
	return true, nil
}

func TestReserveSummaryQuotaConcurrentCapInvariantR120(t *testing.T) {
	base := openTestAPIStore(t)
	inner := newFakeAtomicQuotaStore(base)
	const (
		dailyCap = 5
		userCap  = 2
		users    = 4
		perUser  = 4
	)

	var dailyCalls atomic.Int32
	store := &blockingAtomicQuotaStoreR120{
		fakeAtomicQuotaStore: inner,
		onReserveDaily: func(_ string) {
			if dailyCalls.Add(1) <= 3 {
				time.Sleep(5 * time.Millisecond)
			}
		},
	}

	srv := NewServer(config.Config{AuthMode: "firebase"}, store, nil, nil, nil)
	srv.DailySummaryLimiter = newUserRateLimiter(dailyCap, time.Hour)
	srv.SummaryLimiter = newUserRateLimiter(userCap, time.Hour)

	var wg sync.WaitGroup
	var totalAllowed atomic.Int32
	userAllowed := make([]atomic.Int32, users)

	for u := 0; u < users; u++ {
		uid := fmt.Sprintf("uid-sum-r120-%d", u)
		ctx := verifiedUserCtx(uid, fmt.Sprintf("sum-r120-%d@example.test", u))
		for j := 0; j < perUser; j++ {
			wg.Add(1)
			go func(uIdx int, uCtx context.Context) {
				defer wg.Done()
				if srv.reserveSummaryQuota(uCtx) {
					totalAllowed.Add(1)
					userAllowed[uIdx].Add(1)
				}
			}(u, ctx)
		}
	}
	wg.Wait()

	if got := totalAllowed.Load(); got != dailyCap {
		t.Fatalf("total allowed summary reservations = %d, want %d", got, dailyCap)
	}
	for u := 0; u < users; u++ {
		if got := userAllowed[u].Load(); got > userCap {
			t.Fatalf("user %d allowed = %d, exceeds per-user cap %d", u, got, userCap)
		}
	}

	srv.quotaMu.Lock()
	defer srv.quotaMu.Unlock()
	if len(srv.inFlightDaily) != 0 || len(srv.inFlightSummary) != 0 {
		t.Fatalf("expected drained in-flight maps, got daily=%v summary=%v", srv.inFlightDaily, srv.inFlightSummary)
	}
}

func TestCheckAndReserveAICallCommitReleaseIdempotentR120(t *testing.T) {
	base := openTestAPIStore(t)
	inner := newFakeAtomicQuotaStore(base)
	store := &blockingAtomicQuotaStoreR120{fakeAtomicQuotaStore: inner}

	srv := NewServer(config.Config{
		AuthMode:             "firebase",
		AllowServerGeminiKey: true,
		GeminiAPIKey:         "dummy-server-key-r120",
		StarterScanLimit:     3,
		ServerDailyScanCap:   4,
	}, store, nil, nil, nil)
	srv.IPBurstLimiter = newUserRateLimiter(100, time.Hour)

	uid := "uid-ai-quota-r120"
	ctx := verifiedUserCtx(uid, "ai-quota-r120@example.test")

	const workers = 10
	var wg sync.WaitGroup
	var reserved atomic.Int32
	var committed atomic.Int32

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/api/scans", nil).WithContext(ctx)
			req.RemoteAddr = "192.0.2.50:12345"
			_, _, commit, release, block := srv.checkAndReserveAICall(ctx, req, "scan")
			if block != nil {
				return
			}
			reserved.Add(1)
			// Invoke commit/release multiple times concurrently to exercise sync.Once idempotency.
			var cwg sync.WaitGroup
			if idx == 0 {
				cwg.Add(2)
				go func() { defer cwg.Done(); release() }()
				go func() { defer cwg.Done(); release() }()
				cwg.Wait()
				return
			}
			committed.Add(1)
			cwg.Add(2)
			go func() { defer cwg.Done(); commit() }()
			go func() { defer cwg.Done(); commit() }()
			cwg.Wait()
			// Subsequent release after commit must be a no-op.
			release()
		}(i)
	}
	wg.Wait()

	if got := reserved.Load(); got == 0 || got > 4 {
		t.Fatalf("unexpected reserved count %d (want 1..4)", got)
	}
	inner.mu.Lock()
	persisted := inner.persisted[settingStarterScansUsed]
	inner.mu.Unlock()
	if persisted != int(committed.Load()) || persisted > 3 {
		t.Fatalf("persisted starter scans = %d, committed = %d (limit=3)", persisted, committed.Load())
	}

	srv.quotaMu.Lock()
	defer srv.quotaMu.Unlock()
	if len(srv.inFlightStarter) != 0 || len(srv.inFlightDaily) != 0 {
		t.Fatalf("expected drained in-flight maps, got starter=%v daily=%v", srv.inFlightStarter, srv.inFlightDaily)
	}
}

func TestConcurrentAPIKeyRotationAndProbeGuardR120(t *testing.T) {
	probeEntered := make(chan struct{})
	releaseProbe := make(chan struct{})
	var probeOnce sync.Once

	probeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probeOnce.Do(func() {
			close(probeEntered)
			<-releaseProbe
		})
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"status":"UNAUTHENTICATED","message":"API_KEY_INVALID"}}`))
	}))
	defer probeSrv.Close()

	base := openTestAPIStore(t)
	vault := newTestQuotaVault(t)
	srv := NewServer(config.Config{AuthMode: "firebase"}, base, nil, nil, nil)
	srv.Vault = vault
	srv.VaultErr = nil
	srv.ProbeBaseURL = probeSrv.URL
	srv.KeyTestLimiter = newUserRateLimiter(50, time.Hour)

	uid := "uid-key-rot-r120"
	ctx := verifiedUserCtx(uid, "key-rot-r120@example.test")
	oldKey := fakeTestKey("R120OldKeyValue0123456789ABCDEF")
	newKey := fakeTestKey("R120NewKeyValue0123456789ABCDEF")

	encOld, err := srv.encryptUserAPIKey(ctx, oldKey)
	if err != nil {
		t.Fatalf("encrypt old key: %v", err)
	}
	_ = base.SetSetting(ctx, settingGeminiKey, encOld)
	_ = base.SetSetting(ctx, settingGeminiFingerprint, crypto.Fingerprint(oldKey))
	_ = base.SetSetting(ctx, settingGeminiKeyStatus, "valid")

	// Start probing the saved oldKey; pause mid-probe while rotating to newKey.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		body, _ := json.Marshal(map[string]any{"use_saved": true})
		req := httptest.NewRequest(http.MethodPost, "/api/settings/test-key", bytes.NewReader(body)).WithContext(ctx)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.handleTestAPIKey(rec, req)
	}()

	<-probeEntered
	// Rotate key without re-probing (verify_key=false) while oldKey probe is in flight.
	rotBody, _ := json.Marshal(map[string]any{
		"gemini_api_key": newKey,
		"verify_key":     false,
	})
	rotReq := httptest.NewRequest(http.MethodPut, "/api/settings", bytes.NewReader(rotBody)).WithContext(ctx)
	rotReq.Header.Set("Content-Type", "application/json")
	rotRec := httptest.NewRecorder()
	srv.handlePutSettings(rotRec, rotReq)
	if rotRec.Code != http.StatusOK {
		close(releaseProbe)
		t.Fatalf("rotate PUT /api/settings status = %d, body=%s", rotRec.Code, rotRec.Body.String())
	}

	// Also fire a stale markUserKeyInvalidIfMatching for oldKey concurrently with probe completion.
	wg.Add(1)
	go func() {
		defer wg.Done()
		srv.markUserKeyInvalidIfMatching(ctx, "settings", oldKey, errors.New("API_KEY_INVALID"))
	}()

	close(releaseProbe)
	wg.Wait()

	status, err := base.GetSetting(ctx, settingGeminiKeyStatus)
	if err != nil {
		t.Fatalf("GetSetting status: %v", err)
	}
	if status != "valid" {
		t.Fatalf("stale oldKey probe/error poisoned rotated newKey status to %q, want valid", status)
	}
}

func TestTrackersAndRateLimiterConcurrentEvictionR120(t *testing.T) {
	srv := NewServer(config.Config{AuthMode: "none"}, openTestAPIStore(t), nil, nil, nil)
	limiter := newUserRateLimiter(4, 25*time.Millisecond)

	// Verify concurrent importTracker acquire/double-release keeps at most 1 active slot per user.
	const workers = 16
	var wg sync.WaitGroup
	var activeImports atomic.Int32
	var maxActiveImports atomic.Int32
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			rel, ok := srv.importTracker.acquire("uid-imp-r120")
			if ok {
				cur := activeImports.Add(1)
				for {
					prev := maxActiveImports.Load()
					if cur <= prev || maxActiveImports.CompareAndSwap(prev, cur) {
						break
					}
				}
				time.Sleep(time.Millisecond)
				activeImports.Add(-1)
				rel()
				rel() // idempotent double release
			}
			// Exercise concurrent recentScan read/write + rate limiter window operations.
			key := fmt.Sprintf("scan-key-r120-%d", idx%4)
			srv.recordRecentScan(key, fmt.Sprintf("sess-%d", idx))
			_ = srv.lookupRecentScan(key)
			_ = limiter.Allow(key)
			_ = limiter.CanAllow(key)
			_ = limiter.Remaining(key)
		}(i)
	}
	wg.Wait()
	if got := maxActiveImports.Load(); got > maxConcurrentImportsPerUser {
		t.Fatalf("concurrent active imports = %d, exceeds max %d", got, maxConcurrentImportsPerUser)
	}

	// Verify scanTracker enforces global and per-user caps and handles double-release safely.
	var activeScans atomic.Int32
	var maxActiveScans atomic.Int32
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			uid := fmt.Sprintf("uid-scan-r120-%d", idx%5)
			rel, status, _, _ := acquireScanSlot(srv, uid)
			if status == 0 {
				cur := activeScans.Add(1)
				for {
					prev := maxActiveScans.Load()
					if cur <= prev || maxActiveScans.CompareAndSwap(prev, cur) {
						break
					}
				}
				time.Sleep(time.Millisecond)
				activeScans.Add(-1)
				rel()
				rel()
			}
		}(i)
	}
	wg.Wait()
	if got := maxActiveScans.Load(); got > maxConcurrentScansGlobal {
		t.Fatalf("concurrent active scans = %d, exceeds global max %d", got, maxConcurrentScansGlobal)
	}

	srv.scanTracker.mu.Lock()
	total, usersLeft := srv.scanTracker.total, len(srv.scanTracker.byUser)
	srv.scanTracker.mu.Unlock()
	if total != 0 || usersLeft != 0 {
		t.Fatalf("expected clean scanTracker after releases, got total=%d byUser=%d", total, usersLeft)
	}

	srv.importTracker.mu.Lock()
	impLeft := len(srv.importTracker.byUser)
	srv.importTracker.mu.Unlock()
	if impLeft != 0 {
		t.Fatalf("expected clean importTracker after releases, got byUser=%d", impLeft)
	}
	_ = auth.User{} // keep auth import explicit when checking context helpers
}

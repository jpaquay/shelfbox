package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/config"
)

func TestServerConcurrentSettingsAndScanListRaceR115(t *testing.T) {
	base := openTestAPIStore(t)
	ctx := context.Background()
	_, err := base.CreateScanSession(ctx, "scan-r115.jpg", "image/jpeg", 1024, 768, "", "gemini-4-helium")
	if err != nil {
		t.Fatalf("CreateScanSession: %v", err)
	}

	srv := NewServer(config.Config{AuthMode: "none"}, base, nil, nil, nil)
	handler := srv.Handler()
	const workers = 20
	var wg sync.WaitGroup
	var successCount atomic.Int32

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			var req *http.Request
			if idx%2 == 0 {
				req = httptest.NewRequest(http.MethodGet, "/api/settings", nil)
			} else {
				req = httptest.NewRequest(http.MethodGet, "/api/scans", nil)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code == http.StatusOK {
				successCount.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if successCount.Load() != workers {
		t.Fatalf("expected %d successful requests in concurrent server race test R115, got %d", workers, successCount.Load())
	}
}

func TestRateLimiterConcurrentAccessR115(t *testing.T) {
	limiter := newUserRateLimiter(10, 100*time.Millisecond)
	const workers = 30
	var wg sync.WaitGroup
	var allowed atomic.Int32

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			key := "client-r115-ratelimit"
			if limiter.CanAllow(key) {
				allowed.Add(1)
			}
			limiter.Remaining(key)
		}(i)
	}
	wg.Wait()
	if allowed.Load() <= 0 {
		t.Fatalf("expected some allowed requests under rate limiter concurrency R115")
	}
}

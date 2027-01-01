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

func TestRateLimiterConcurrentWindowResetAndAllowR110(t *testing.T) {
	limiter := newUserRateLimiter(2, 10*time.Millisecond)
	const workers = 30
	var wg sync.WaitGroup
	var allowed atomic.Int32

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			key := "client-r110-reset"
			if limiter.CanAllow(key) {
				allowed.Add(1)
			}
			limiter.Remaining(key)
			if idx%5 == 0 {
				time.Sleep(15 * time.Millisecond)
			}
		}(i)
	}
	wg.Wait()
	if allowed.Load() <= 0 {
		t.Fatalf("expected allowed requests when window resets under concurrency")
	}
}

func TestConcurrentScanSessionListAndReadRaceR110(t *testing.T) {
	base := openTestAPIStore(t)
	ctx := context.Background()
	_, err := base.CreateScanSession(ctx, "scan-r110.jpg", "image/jpeg", 1024, 768, "", "gemini-4-helium")
	if err != nil {
		t.Fatalf("CreateScanSession: %v", err)
	}

	srv := NewServer(config.Config{AuthMode: "none"}, base, nil, nil, nil)
	const workers = 10
	var wg sync.WaitGroup
	var successCount atomic.Int32

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if idx%2 == 0 {
				req := httptest.NewRequest(http.MethodGet, "/api/scans", nil)
				rec := httptest.NewRecorder()
				srv.handleListScans(rec, req)
				if rec.Code == http.StatusOK {
					successCount.Add(1)
				}
			} else {
				req := httptest.NewRequest(http.MethodGet, "/api/settings", nil)
				rec := httptest.NewRecorder()
				srv.handleGetSettings(rec, req)
				if rec.Code == http.StatusOK {
					successCount.Add(1)
				}
			}
		}(i)
	}
	wg.Wait()
	if successCount.Load() != workers {
		t.Fatalf("expected %d successful requests in concurrent scan/settings test, got %d", workers, successCount.Load())
	}
}

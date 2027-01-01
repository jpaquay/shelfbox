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

func TestRateLimiterConcurrentSweepAndLimitR105(t *testing.T) {
	limiter := newUserRateLimiter(5, 50*time.Millisecond)
	const workers = 30
	var wg sync.WaitGroup
	var allowed atomic.Int32

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			key := "client-r105-" + string(rune('A'+(idx%3)))
			if limiter.CanAllow(key) {
				allowed.Add(1)
			}
			limiter.Remaining(key)
			if idx%10 == 0 {
				time.Sleep(10 * time.Millisecond)
			}
		}(i)
	}
	wg.Wait()
	if allowed.Load() <= 0 {
		t.Fatalf("expected some allowed requests under rate limiter concurrency")
	}
}

func TestConcurrentScanSessionListRaceR105(t *testing.T) {
	base := openTestAPIStore(t)
	ctx := context.Background()
	_, err := base.CreateScanSession(ctx, "scan-r105.jpg", "image/jpeg", 800, 600, "", "gemini-4-helium")
	if err != nil {
		t.Fatalf("CreateScanSession: %v", err)
	}

	srv := NewServer(config.Config{AuthMode: "none"}, base, nil, nil, nil)
	const workers = 8
	var wg sync.WaitGroup
	var successCount atomic.Int32

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, "/api/scans", nil)
			rec := httptest.NewRecorder()
			srv.handleListScans(rec, req)
			if rec.Code == http.StatusOK {
				successCount.Add(1)
			}
		}()
	}
	wg.Wait()
	if successCount.Load() != workers {
		t.Fatalf("expected %d successful list scan requests, got %d", workers, successCount.Load())
	}
}

package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestApiEdgesR23_RateLimiterConcurrencyAndLimits(t *testing.T) {
	// 1. Zero limit (fail closed)
	zeroLimiter := newUserRateLimiter(0, time.Minute)
	if zeroLimiter.Allow("tenant-zero") {
		t.Errorf("expected Allow to be false for limit 0")
	}
	if zeroLimiter.CanAllow("tenant-zero") {
		t.Errorf("expected CanAllow to be false for limit 0")
	}
	if rem := zeroLimiter.Remaining("tenant-zero"); rem != 0 {
		t.Errorf("expected remaining 0, got %d", rem)
	}

	// 2. Negative limit (unlimited)
	unlimitedLimiter := newUserRateLimiter(-1, time.Minute)
	key := "tenant-" + strings.Repeat("u", 10)
	if !unlimitedLimiter.Allow(key) {
		t.Errorf("expected Allow to be true for negative limit")
	}
	if !unlimitedLimiter.CanAllow(key) {
		t.Errorf("expected CanAllow to be true for negative limit")
	}

	// 3. Concurrency test across multiple goroutines
	limiter := newUserRateLimiter(500, 50*time.Millisecond)
	var wg sync.WaitGroup
	const workers = 32
	const iterations = 150

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			tenant := "tenant-" + strings.Repeat("k", (workerID%5)+1)
			for j := 0; j < iterations; j++ {
				_ = limiter.Allow(tenant)
				_ = limiter.CanAllow(tenant)
				_ = limiter.Remaining(tenant)
			}
		}(i)
	}
	wg.Wait()
}

func TestApiEdgesR23_ServerAndHandlerEdgeStress(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/edges", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"edge":"r23"}`))
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	var wg sync.WaitGroup
	for i := 0; i < 25; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, err := http.NewRequest(http.MethodGet, srv.URL+"/api/edges", nil)
			if err != nil {
				return
			}
			resp, err := srv.Client().Do(req)
			if err == nil {
				resp.Body.Close()
			}
		}()
	}
	wg.Wait()
}

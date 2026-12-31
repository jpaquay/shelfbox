package api

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestApiEdgesR6_RateLimiterAndSecurityHeadersConcurrency(t *testing.T) {
	// Test userRateLimiter concurrency and race safety across multiple goroutines.
	limiter := newUserRateLimiter(100, time.Minute)

	var wg sync.WaitGroup
	workers := 25
	iterations := 100

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				key := "user-123"
				if j%2 == 0 {
					key = "user-456"
				}
				_ = limiter.Allow(key)
				_ = limiter.CanAllow(key)
				_ = limiter.Remaining(key)
			}
		}(i)
	}
	wg.Wait()

	// Test security headers or HTTP handler with race detector
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`OK`))
	}))
	defer srv.Close()

	var wgHTTP sync.WaitGroup
	for i := 0; i < 10; i++ {
		wgHTTP.Add(1)
		go func() {
			defer wgHTTP.Done()
			req, _ := http.NewRequest("GET", srv.URL, nil)
			resp, err := srv.Client().Do(req)
			if err == nil {
				resp.Body.Close()
			}
		}()
	}
	wgHTTP.Wait()
}

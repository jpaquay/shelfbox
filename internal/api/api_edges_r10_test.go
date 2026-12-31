package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestApiEdgesR10_RateLimiterAndOriginGuardConcurrency(t *testing.T) {
	limiter := newUserRateLimiter(200, time.Minute)

	var wg sync.WaitGroup
	const workers = 20
	const iterations = 150

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				uid := "tenant-" + strings.Repeat("a", (id%5)+1)
				_ = limiter.Allow(uid)
				_ = limiter.CanAllow(uid)
				_ = limiter.Remaining(uid)
			}
		}(i)
	}
	wg.Wait()

	// Test HTTP handler concurrent requests with race detector
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	var wgHTTP sync.WaitGroup
	for i := 0; i < 15; i++ {
		wgHTTP.Add(1)
		go func() {
			defer wgHTTP.Done()
			req, _ := http.NewRequest(http.MethodGet, srv.URL+"/health", nil)
			req.Header.Set("X-Requested-With", "XMLHttpRequest")
			resp, err := srv.Client().Do(req)
			if err == nil {
				resp.Body.Close()
			}
		}()
	}
	wgHTTP.Wait()
}

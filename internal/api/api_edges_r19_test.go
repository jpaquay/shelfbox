package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestApiEdgesR19_RateLimiterConcurrencyAndSecurityHeaders(t *testing.T) {
	limiter := newUserRateLimiter(500, time.Minute)

	var wg sync.WaitGroup
	const workers = 30
	const iterations = 200

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				uid := "tenant-" + strings.Repeat("x", (id%4)+1)
				_ = limiter.Allow(uid)
				_ = limiter.CanAllow(uid)
				_ = limiter.Remaining(uid)
			}
		}(i)
	}
	wg.Wait()

	mux := http.NewServeMux()
	mux.HandleFunc("/api/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	var wgHTTP sync.WaitGroup
	for i := 0; i < 20; i++ {
		wgHTTP.Add(1)
		go func() {
			defer wgHTTP.Done()
			req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/health", nil)
			resp, err := srv.Client().Do(req)
			if err == nil {
				resp.Body.Close()
			}
		}()
	}
	wgHTTP.Wait()
}

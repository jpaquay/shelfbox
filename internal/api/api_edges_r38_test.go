package api

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/config"
)

func TestApiEdgesR38_RateLimiterStressAndPurge(t *testing.T) {
	limiter := newUserRateLimiter(100, time.Second)

	var wg sync.WaitGroup
	const workers = 20
	const iterations = 150

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			key := "client-ip-10-0-0-" + string(rune('0'+(workerID%10)))
			for j := 0; j < iterations; j++ {
				_ = limiter.Allow(key)
				_ = limiter.CanAllow(key)
				_ = limiter.Remaining(key)
				if j == 75 {
					limiter.mu.Lock()
					limiter.purgeExpiredLocked(time.Now().Add(-5 * time.Minute))
					limiter.mu.Unlock()
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestApiEdgesR38_ServerHandlersConcurrencyAndHealth(t *testing.T) {
	store := openTestAPIStore(t)
	cfg := config.Config{
		AuthMode:      "none",
		DataDir:       t.TempDir(),
		SessionSecret: "dummy-session-secret-r38-0123456789",
	}
	srv := NewServer(cfg, store, nil, nil, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	client := ts.Client()
	var wg sync.WaitGroup
	const workers = 10
	const reqs = 20

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < reqs; j++ {
				resp, err := client.Get(ts.URL + "/healthz")
				if err == nil {
					resp.Body.Close()
				}
				resp2, err2 := client.Get(ts.URL + "/readyz")
				if err2 == nil {
					resp2.Body.Close()
				}
			}
		}()
	}
	wg.Wait()

	// Nil server or store health / readyz check
	var nilSrv *Server
	rec := httptest.NewRecorder()
	nilSrv.handleHealthz(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("nil server healthz = %d, want 200", rec.Code)
	}
}

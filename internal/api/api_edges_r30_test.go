package api

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/config"
)

func TestApiEdgesR30_RateLimiterConcurrencyAndEdgeCases(t *testing.T) {
	limiter := newUserRateLimiter(50, time.Second)

	var wg sync.WaitGroup
	const workers = 20
	const iterations = 100

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			key := "ip-192-0-2-" + string(rune('0'+(workerID%10)))
			for j := 0; j < iterations; j++ {
				_ = limiter.Allow(key)
				_ = limiter.CanAllow(key)
				_ = limiter.Remaining(key)
				if j == 50 {
					limiter.mu.Lock()
					limiter.purgeExpiredLocked(time.Now().Add(-10 * time.Minute))
					limiter.mu.Unlock()
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestApiEdgesR30_ServerReadyzAndConfigHelpers(t *testing.T) {
	store := openTestAPIStore(t)
	cfg := config.Config{
		AuthMode: "none",
		DataDir:  t.TempDir(),
	}
	srv := NewServer(cfg, store, nil, nil, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	client := ts.Client()
	resp, err := client.Get(ts.URL + "/readyz")
	if err != nil {
		t.Fatalf("readyz get failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected 200 readyz, got %d", resp.StatusCode)
	}
}

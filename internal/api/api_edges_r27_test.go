package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/auth"
	"github.com/jpaquay/shelfbox/internal/config"
)

func TestApiEdgesR27_RateLimiterAdvancedConcurrencyAndSweep(t *testing.T) {
	limiter := newUserRateLimiter(100, 25*time.Millisecond)

	var wg sync.WaitGroup
	const workers = 32
	const iterations = 200

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			key := "user-" + strings.Repeat("k", (id%5)+1)
			for j := 0; j < iterations; j++ {
				_ = limiter.Allow(key)
				_ = limiter.CanAllow(key)
				_ = limiter.Remaining(key)
				if j%50 == 0 {
					limiter.mu.Lock()
					limiter.purgeExpiredLocked(time.Now().Add(-time.Hour))
					limiter.mu.Unlock()
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestApiEdgesR27_ServerAndHandlerEdgeStress(t *testing.T) {
	store := openTestAPIStore(t)
	cfg := config.Config{
		AuthMode: "none",
		DataDir:  t.TempDir(),
	}
	srv := NewServer(cfg, store, nil, nil, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	var wg sync.WaitGroup
	const clients = 20
	const reqsPerClient = 15

	for i := 0; i < clients; i++ {
		wg.Add(1)
		go func(clientIdx int) {
			defer wg.Done()
			client := ts.Client()
			for j := 0; j < reqsPerClient; j++ {
				req, err := http.NewRequest(http.MethodGet, ts.URL+"/api/readyz", nil)
				if err != nil {
					continue
				}
				resp, err := client.Do(req)
				if err == nil {
					resp.Body.Close()
				}

				reqMe, err := http.NewRequest(http.MethodGet, ts.URL+"/api/auth/me", nil)
				if err == nil {
					respMe, err := client.Do(reqMe)
					if err == nil {
						respMe.Body.Close()
					}
				}
			}
		}(i)
	}
	wg.Wait()

	ctx := auth.WithUser(context.Background(), &auth.User{
		UID:           "test-user-r27",
		Email:         "r27@example.com",
		EmailVerified: true,
	})
	if u := auth.UserFromContext(ctx); u == nil || u.UID != "test-user-r27" {
		t.Errorf("expected attached user, got %v", u)
	}
}

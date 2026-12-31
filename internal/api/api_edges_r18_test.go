package api

import (
	"strings"
	"sync"
	"testing"
	"time"
)

func TestApiEdgesR18_RateLimiterAdvanced(t *testing.T) {
	limiter := newUserRateLimiter(50, time.Second)

	var wg sync.WaitGroup
	const workers = 16
	const iterations = 100

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			tenant := "user-" + strings.Repeat("x", (workerID%4)+1)
			for j := 0; j < iterations; j++ {
				_ = limiter.Allow(tenant)
				_ = limiter.CanAllow(tenant)
				_ = limiter.Remaining(tenant)
			}
		}(i)
	}
	wg.Wait()
}

func TestApiEdgesR18_ServerHelpers(t *testing.T) {
	s := Server{}
	if s.Store != nil {
		t.Log("store present")
	}
}

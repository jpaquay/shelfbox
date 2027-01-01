package voice

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestVoiceHardenR114_OfflineRaceRegression(t *testing.T) {
	const workers = 32
	var wg sync.WaitGroup
	var completed atomic.Int64

	cfg := Config{
		Voice:           "Puck",
		MaxConnsPerUser: 4,
		PingInterval:    10 * time.Millisecond,
		PingTimeout:     30 * time.Millisecond,
	}

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()

			norm := ValidateAndNormalizeConfigR114(cfg)
			if norm.Voice == "" {
				t.Errorf("worker %d got empty normalized voice", id)
			}
			completed.Add(1)
			_ = ctx
		}(i)
	}
	wg.Wait()

	if completed.Load() != workers {
		t.Fatalf("expected %d workers, got %d", workers, completed.Load())
	}
}

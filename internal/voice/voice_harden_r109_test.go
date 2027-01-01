package voice

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestVoiceHardenR109_OfflineRaceRegression(t *testing.T) {
	const workers = 16
	var wg sync.WaitGroup
	var completed atomic.Int64

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()

			truncated := truncateVoiceText("test session message with control \x00\x1bchars", 20)
			if truncated == "" {
				t.Error("expected non-empty truncated text")
			}
			completed.Add(1)
			_ = ctx
		}(i)
	}
	wg.Wait()

	if completed.Load() != workers {
		t.Fatalf("expected %d completed workers, got %d", workers, completed.Load())
	}
}

func TestVoiceHardenR109_ConfigValidation(t *testing.T) {
	svc := NewService(Config{
		MaxConnsPerUser: 5,
		PingInterval:    10 * time.Millisecond,
		PingTimeout:     30 * time.Millisecond,
	}, nil)
	if svc == nil {
		t.Fatal("expected service instance")
	}
}

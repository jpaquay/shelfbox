package vision

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestVisionHardenR114_OfflineRaceRegression(t *testing.T) {
	const workers = 32
	var wg sync.WaitGroup
	var completed atomic.Int64

	items := []BatchItemRequest{
		{ID: "vision-item-1", Metadata: map[string]string{"type": "spine", "lang": "en"}},
		{ID: "vision-item-2", Metadata: map[string]string{"type": "cover", "lang": "en"}},
	}

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()

			for _, item := range items {
				sanitized := SanitizeVisionItemR114(item)
				if sanitized.ID == "" {
					t.Errorf("worker %d got empty sanitized ID", id)
				}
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

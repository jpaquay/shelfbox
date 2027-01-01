package vision

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestVisionHardenR109_OfflineRaceRegression(t *testing.T) {
	items := []BatchItemRequest{
		{ID: "item-1", Metadata: map[string]string{"type": "spine"}},
		{ID: "item-2", Metadata: map[string]string{"type": "cover"}},
	}

	const workers = 16
	var wg sync.WaitGroup
	var completed atomic.Int64

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()

			sum := RunBatchExtraction(ctx, items, func(ctx context.Context, item BatchItemRequest) (string, error) {
				if workerID%3 == 0 {
					return "", errors.New("extraction error")
				}
				return `{"items":[{"box_2d":[10,10,100,100],"title":"Sample Book","authors":"Test Author","isbn":"978-0-441-17271-9","confidence_score":0.95}]}`, nil
			}, BatchOptions{
				MaxAttempts: 2,
				BaseDelay:   2 * time.Millisecond,
				MaxDelay:    10 * time.Millisecond,
				Sleep:       func(ctx context.Context, d time.Duration) error { return nil },
			})
			if sum.TotalItems != len(items) {
				t.Errorf("unexpected total items: %d", sum.TotalItems)
			}
			completed.Add(1)
		}(i)
	}
	wg.Wait()

	if completed.Load() != workers {
		t.Fatalf("expected %d completed workers, got %d", workers, completed.Load())
	}
}

func TestVisionHardenR109_ConfidenceNormalization(t *testing.T) {
	score, ok := NormalizeConfidenceScore("high", nil)
	if !ok || score <= 0 {
		t.Fatalf("expected positive confidence score for 'high', got ok=%v score=%f", ok, score)
	}
}

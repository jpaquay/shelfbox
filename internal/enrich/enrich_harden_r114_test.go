package enrich

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestEnrichHardenR114_OfflineRaceRegression(t *testing.T) {
	const workers = 32
	var wg sync.WaitGroup
	var completed atomic.Int64

	queries := []SearchQuery{
		{Title: "Concurrency Book 1", Author: "Author A", ISBN: "978-0-441-17271-9"},
		{Title: "Concurrency Book 2", Author: "Author B", ISBN: "978-0-553-29335-5"},
	}

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()

			for _, q := range queries {
				sanitized := SanitizeEnrichQueryR114(q)
				if sanitized.Title == "" {
					t.Errorf("worker %d got empty sanitized title", id)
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

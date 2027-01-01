package enrich

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestEnrichHardenR109_OfflineRaceRegression(t *testing.T) {
	queries := []SearchQuery{
		{Title: "Book A", Author: "Author A", ISBN: "978-0-441-17271-9"},
		{Title: "Book B", Author: "Author B"},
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

			sum := RunBatchSearch(ctx, queries, func(ctx context.Context, q SearchQuery) ([]MetadataCandidate, error) {
				if workerID%2 == 0 {
					return nil, errors.New("temporary failure")
				}
				return []MetadataCandidate{
					{Source: "test_source", Title: q.Title, Authors: q.Author, ISBN13: "978-0-441-17271-9"},
				}, nil
			}, BatchEnrichOptions{
				MaxAttempts: 2,
				BaseDelay:   2 * time.Millisecond,
				MaxDelay:    10 * time.Millisecond,
				Sleep:       func(ctx context.Context, d time.Duration) error { return nil },
			})
			if sum.TotalItems != len(queries) {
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

func TestEnrichHardenR109_SanitizeAndNormalization(t *testing.T) {
	opt := BatchEnrichOptions{MaxAttempts: -1, BaseDelay: -1, MaxDelay: -1}.normalized()
	if opt.MaxAttempts <= 0 || opt.BaseDelay <= 0 || opt.MaxDelay <= 0 {
		t.Fatalf("expected normalized positive options, got %+v", opt)
	}
}

package enrich

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func BenchmarkRunBatchSearch(b *testing.B) {
	queries := []SearchQuery{
		{Title: "Dune", Author: "Frank Herbert"},
		{Title: "Foundation", Author: "Isaac Asimov"},
	}
	fn := func(_ context.Context, q SearchQuery) ([]MetadataCandidate, error) {
		return []MetadataCandidate{
			{Source: "google_books", Title: q.Title, Authors: q.Author},
		}, nil
	}
	opts := BatchEnrichOptions{
		MaxAttempts: 1,
		Sleep: func(_ context.Context, _ time.Duration) error {
			return nil
		},
	}
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = RunBatchSearch(ctx, queries, fn, opts)
	}
}

func BenchmarkRankAndDedup(b *testing.B) {
	q := SearchQuery{Title: "Dune", Author: "Frank Herbert"}
	cands := []MetadataCandidate{
		{Source: "google_books", Title: "Dune", Authors: "Frank Herbert", ISBN13: "9780441172719"},
		{Source: "open_library", Title: "Dune (Frank Herbert)", Authors: "Frank Herbert", ISBN13: "9780441172719"},
		{Source: "apple_books", Title: "Dune: Deluxe Edition", Authors: "Frank Herbert"},
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = rankAndDedup(q, cands)
	}
}

func TestEnrichErrorPathAndRaceCoverage(t *testing.T) {
	// Test RunBatchSearch with context canceled upfront
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	summary := RunBatchSearch(ctx, []SearchQuery{{Title: "Test"}}, func(_ context.Context, _ SearchQuery) ([]MetadataCandidate, error) {
		return nil, errors.New("should not be called")
	}, BatchEnrichOptions{
		MaxAttempts: 3,
		Sleep: func(_ context.Context, _ time.Duration) error {
			return nil
		},
	})
	if summary.FailedItems != 1 {
		t.Fatalf("expected 1 failed item on canceled context, got %+v", summary)
	}

	// Concurrent batch search race test
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			queries := []SearchQuery{{Title: "Book"}}
			_ = RunBatchSearch(context.Background(), queries, func(_ context.Context, q SearchQuery) ([]MetadataCandidate, error) {
				return []MetadataCandidate{{Source: "test", Title: q.Title}}, nil
			}, BatchEnrichOptions{
				MaxAttempts: 2,
				Sleep: func(_ context.Context, _ time.Duration) error {
					return nil
				},
			})
		}()
	}
	wg.Wait()
}

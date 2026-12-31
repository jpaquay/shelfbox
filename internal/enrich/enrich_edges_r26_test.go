package enrich

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestEnrichEdgesR26_ConcurrentQuotaAndRetryRace(t *testing.T) {
	t.Parallel()

	var counter atomic.Int64
	var wg sync.WaitGroup
	workers := 10
	iterations := 20

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				if ctx.Err() != nil {
					return
				}
				// Test isRetryableEnrichError matrix concurrently with context
				errs := []error{
					nil,
					context.Canceled,
					context.DeadlineExceeded,
					ErrTransientEnrich,
					errors.New("connection reset by peer"),
					errors.New("HTTP 429 Too Many Requests"),
					errors.New("HTTP 503 Service Unavailable"),
					errors.New("HTTP 400 Bad Request"),
				}
				for _, err := range errs {
					_ = isRetryableEnrichError(ctx, err)
				}

				// Test token overlap & author normalization helpers concurrently
				_ = tokenOverlapScore("Go Programming Language", "Go Programming")
				_ = primaryAuthor("John Doe & Jane Smith")
				_ = isAllDigits("1234567890")
				_ = isBlockedIP(net.ParseIP("127.0.0.1"))

				counter.Add(1)
			}
		}(i)
	}

	wg.Wait()
	if got := counter.Load(); got != int64(workers*iterations) {
		t.Fatalf("expected %d operations, got %d", workers*iterations, got)
	}
}

func TestEnrichEdgesR26_RunBatchSearchEdgeBounds(t *testing.T) {
	t.Parallel()

	queries := []SearchQuery{
		{Title: "Book A"},
		{Title: "Book B"},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	summary := RunBatchSearch(ctx, queries, func(_ context.Context, q SearchQuery) ([]MetadataCandidate, error) {
		return []MetadataCandidate{
			{Source: "google_books", Title: q.Title, Authors: "Author"},
		}, nil
	}, BatchEnrichOptions{
		MaxAttempts: 2,
		MaxWorkers:  2,
	})

	if len(summary.Results) != 2 {
		t.Fatalf("expected 2 results, got %d", len(summary.Results))
	}
}

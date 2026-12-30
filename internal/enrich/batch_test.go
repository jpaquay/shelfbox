package enrich

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestBatchSearchBoundedRetryAndIsolation(t *testing.T) {
	queries := []SearchQuery{
		{Title: "Dune", Author: "Frank Herbert", ISBN: "978-0-441-17271-9"},
		{Title: "Permanent Failure"},
		{Title: "Exhausted Transient"},
		{Title: "Candide", Author: "Voltaire"},
	}

	calls := make([]int, len(queries))
	var sleeps []time.Duration

	summary := RunBatchSearch(context.Background(), queries, func(_ context.Context, q SearchQuery) ([]MetadataCandidate, error) {
		switch q.Title {
		case "Dune":
			calls[0]++
			if calls[0] == 1 {
				return nil, errors.New("google books HTTP 429 too many requests")
			}
			return []MetadataCandidate{
				{Source: "google_books", Title: "Dune", Authors: "Frank Herbert", ISBN13: "978-0-441-17271-9"},
				{Source: "google_books", Title: "Dune", Authors: "Frank Herbert", ISBN13: "978-0-441-17271-0"}, // invalid checksum stripped
			}, nil
		case "Permanent Failure":
			calls[1]++
			return nil, errors.New("google books HTTP 400 bad request")
		case "Exhausted Transient":
			calls[2]++
			return nil, errors.New("openlibrary HTTP 503 service unavailable")
		default:
			calls[3]++
			return []MetadataCandidate{
				{Source: "open_library", Title: "Candide", Authors: "Voltaire", Summary: "A classic satire."},
			}, nil
		}
	}, BatchEnrichOptions{
		MaxAttempts: 3,
		BaseDelay:   10 * time.Millisecond,
		MaxDelay:    50 * time.Millisecond,
		Sleep: func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		},
	})

	if summary.SucceededItems != 2 || summary.FailedItems != 2 || !summary.PartialFailure {
		t.Fatalf("unexpected summary counts: %+v", summary)
	}
	if calls[0] != 2 || calls[1] != 1 || calls[2] != 3 || calls[3] != 1 {
		t.Fatalf("unexpected attempt counts: %v", calls)
	}
	if summary.TotalRetries != 3 || len(sleeps) != 3 {
		t.Fatalf("expected 3 retries/sleeps, got retries=%d sleeps=%v", summary.TotalRetries, sleeps)
	}
	// Verify checksum enforcement stripped invalid ISBN-13 while keeping valid one.
	if len(summary.Results[0].Candidates) == 0 {
		t.Fatalf("expected Dune candidates")
	}
	for _, c := range summary.Results[0].Candidates {
		if c.ISBN13 == "9780441172710" {
			t.Fatalf("invalid ISBN-13 leaked into candidate: %+v", c)
		}
	}
	if summary.Results[0].Candidates[0].ISBN13 != "9780441172719" {
		t.Fatalf("expected valid sanitized ISBN-13, got %q", summary.Results[0].Candidates[0].ISBN13)
	}
}

func TestBatchSearchContextCancelAndCleanISBN(t *testing.T) {
	if got := cleanISBN("978-2-203-00101-9"); got != "" {
		t.Fatalf("expected invalid ISBN-13 rejected, got %q", got)
	}
	if got := cleanISBN("0-306-40615-2"); got != "0306406152" {
		t.Fatalf("expected valid ISBN-10 kept, got %q", got)
	}

	// Diacritic/case/punctuation duplicates collapse in rankAndDedup.
	cands := rankAndDedup(SearchQuery{Title: "L'Étranger", Author: "Albert Camus"}, []MetadataCandidate{
		{Source: "open_library", Title: "L'E\u0301tranger", Authors: "Albert Camus"},
		{Source: "open_library", Title: "L'Étranger!", Authors: "Albert Camus"},
	})
	if len(cands) != 1 {
		t.Fatalf("expected normalized title dedup to yield 1 candidate, got %d (%+v)", len(cands), cands)
	}

	ctx, cancel := context.WithCancel(context.Background())
	summary := RunBatchSearch(ctx, []SearchQuery{{Title: "A"}}, func(_ context.Context, _ SearchQuery) ([]MetadataCandidate, error) {
		return nil, ErrTransientEnrich
	}, BatchEnrichOptions{
		MaxAttempts: 3,
		Sleep: func(_ context.Context, _ time.Duration) error {
			cancel()
			return ctx.Err()
		},
	})
	if summary.FailedItems != 1 || !errors.Is(summary.Results[0].Err, context.Canceled) {
		t.Fatalf("expected context.Canceled failure, got %+v", summary.Results[0])
	}

	nilSum := RunBatchSearch(context.Background(), []SearchQuery{{Title: "A"}}, nil, BatchEnrichOptions{})
	if nilSum.FailedItems != 1 {
		t.Fatalf("expected nil fn to fail closed, got %+v", nilSum)
	}
}

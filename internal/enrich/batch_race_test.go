package enrich

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type stubRoundTripFunc func(req *http.Request) (*http.Response, error)

func (f stubRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestRunBatchSearchConcurrentCallsAndEdgeCases(t *testing.T) {
	queries := []SearchQuery{
		{Title: "Dune", Author: "Frank Herbert", ISBN: "978-0-441-17271-9"},
		{Title: "Permanent"},
		{Title: "Candide", Author: "Voltaire"},
	}

	const workers = 8
	var wg sync.WaitGroup
	var succeededTotal, failedTotal, retriesTotal atomic.Int64

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var calls atomic.Int64
			var onRetryCalls atomic.Int64
			sum := RunBatchSearch(context.Background(), queries, func(_ context.Context, q SearchQuery) ([]MetadataCandidate, error) {
				switch q.Title {
				case "Dune":
					if calls.Add(1) == 1 {
						return nil, errors.New("HTTP 503 service unavailable")
					}
					return []MetadataCandidate{
						{Source: "google_books", Title: "Dune", Authors: "Frank Herbert", ISBN13: "978-0-441-17271-9"},
					}, nil
				case "Permanent":
					return nil, errors.New("HTTP 400 bad request")
				default:
					return []MetadataCandidate{
						{Source: "open_library", Title: "Candide", Authors: "Voltaire"},
					}, nil
				}
			}, BatchEnrichOptions{
				MaxAttempts: 3,
				BaseDelay:   5 * time.Millisecond,
				MaxDelay:    15 * time.Millisecond,
				Sleep:       func(_ context.Context, _ time.Duration) error { return nil },
				OnRetry: func(idx, attempt int, _ error, delay time.Duration) {
					if idx != 0 || attempt != 1 || delay != 5*time.Millisecond {
						t.Errorf("unexpected OnRetry args: idx=%d attempt=%d delay=%v", idx, attempt, delay)
					}
					onRetryCalls.Add(1)
				},
			})
			if !sum.PartialFailure || onRetryCalls.Load() != 1 {
				t.Errorf("unexpected batch summary: %+v onRetry=%d", sum, onRetryCalls.Load())
			}
			succeededTotal.Add(int64(sum.SucceededItems))
			failedTotal.Add(int64(sum.FailedItems))
			retriesTotal.Add(int64(sum.TotalRetries))
		}()
	}
	wg.Wait()

	if succeededTotal.Load() != workers*2 || failedTotal.Load() != workers || retriesTotal.Load() != workers {
		t.Fatalf("unexpected concurrent totals: ok=%d fail=%d retries=%d",
			succeededTotal.Load(), failedTotal.Load(), retriesTotal.Load())
	}

	// Empty queries slice returns zero summary.
	empty := RunBatchSearch(context.Background(), nil, nil, BatchEnrichOptions{})
	if empty.TotalItems != 0 || empty.PartialFailure || empty.Results == nil {
		t.Fatalf("unexpected empty summary: %+v", empty)
	}

	// Pre-canceled context never calls fn.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var called atomic.Int64
	canceledSum := RunBatchSearch(ctx, []SearchQuery{{Title: "A"}}, func(_ context.Context, _ SearchQuery) ([]MetadataCandidate, error) {
		called.Add(1)
		return nil, nil
	}, BatchEnrichOptions{})
	if called.Load() != 0 || canceledSum.FailedItems != 1 || !errors.Is(canceledSum.Results[0].Err, context.Canceled) {
		t.Fatalf("unexpected pre-canceled summary: called=%d sum=%+v", called.Load(), canceledSum)
	}

	// Option normalization & backoff overflow safety.
	norm := (BatchEnrichOptions{MaxAttempts: 0, BaseDelay: -1, MaxDelay: -5}).normalized()
	if norm.MaxAttempts <= 0 || norm.BaseDelay <= 0 || norm.MaxDelay < norm.BaseDelay {
		t.Fatalf("invalid normalized options: %+v", norm)
	}
	if d := enrichBackoff(100, 10*time.Millisecond, 40*time.Millisecond); d != 40*time.Millisecond {
		t.Fatalf("expected capped backoff 40ms, got %v", d)
	}
	if d := enrichBackoff(5, time.Nanosecond, time.Nanosecond); d != time.Nanosecond {
		t.Fatalf("expected 1ns backoff without overflow, got %v", d)
	}
}

func TestIsRetryableEnrichErrorMatrix(t *testing.T) {
	liveCtx := context.Background()
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	cases := []struct {
		name string
		ctx  context.Context
		err  error
		want bool
	}{
		{"nil error", liveCtx, nil, false},
		{"canceled ctx overrides transient", canceledCtx, ErrTransientEnrich, false},
		{"context.Canceled", liveCtx, context.Canceled, false},
		{"upstream DeadlineExceeded", liveCtx, context.DeadlineExceeded, true},
		{"ErrTransientEnrich", liveCtx, ErrTransientEnrich, true},
		{"HTTP 429", liveCtx, errors.New("upstream HTTP 429"), true},
		{"HTTP 500", liveCtx, errors.New("upstream HTTP 500"), true},
		{"HTTP 502", liveCtx, errors.New("upstream HTTP 502"), true},
		{"HTTP 503", liveCtx, errors.New("upstream HTTP 503"), true},
		{"HTTP 504", liveCtx, errors.New("upstream HTTP 504"), true},
		{"timeout message", liveCtx, errors.New("i/o timeout"), true},
		{"temporary message", liveCtx, errors.New("temporary failure"), true},
		{"HTTP 400 permanent", liveCtx, errors.New("google books HTTP 400"), false},
		{"HTTP 401 permanent", liveCtx, errors.New("HTTP 401 unauthorized"), false},
		{"HTTP 404 permanent", liveCtx, errors.New("HTTP 404 not found"), false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isRetryableEnrichError(tc.ctx, tc.err); got != tc.want {
				t.Errorf("isRetryableEnrichError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestServiceBatchSearchMatchesNilAndCancellationAndDailyQuotaRace(t *testing.T) {
	// 1. Nil *Service fails closed instead of panicking.
	var nilSvc *Service
	nilSum := nilSvc.BatchSearchMatches(context.Background(), []SearchQuery{{Title: "Dune"}}, BatchEnrichOptions{})
	if nilSum.FailedItems != 1 || nilSum.SucceededItems != 0 || nilSum.Results[0].Err == nil {
		t.Fatalf("expected nil Service to fail closed, got %+v", nilSum)
	}

	// 2. Context canceled during upstream call preserves context.Canceled instead of masking as ErrTransientEnrich.
	ctx, cancel := context.WithCancel(context.Background())
	client := &http.Client{
		Transport: stubRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
			cancel()
			return nil, context.Canceled
		}),
	}
	svc := &Service{
		GoogleBooks: &GoogleBooksClient{HTTPClient: client},
		OpenLibrary: &OpenLibraryClient{HTTPClient: client},
		Wikipedia:   &WikipediaClient{HTTPClient: client},
	}
	sum := svc.BatchSearchMatches(ctx, []SearchQuery{{Title: "Dune"}}, BatchEnrichOptions{MaxAttempts: 3})
	if sum.FailedItems != 1 || !errors.Is(sum.Results[0].Err, context.Canceled) {
		t.Fatalf("expected context.Canceled to be preserved, got %+v", sum.Results[0])
	}

	// 3. Concurrent ReserveDailyBulk never exceeds cap.
	var wg sync.WaitGroup
	var granted atomic.Int64
	const capSlots = 15
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			granted.Add(int64(svc.ReserveDailyBulk(capSlots, 2)))
		}()
	}
	wg.Wait()
	if granted.Load() != capSlots {
		t.Fatalf("expected exactly %d daily bulk slots reserved, got %d", capSlots, granted.Load())
	}

	// 4. Verify OnRetry delay schedule caps properly in RunBatchSearch.
	var delays []time.Duration
	_ = RunBatchSearch(context.Background(), []SearchQuery{{Title: "RetrySeq"}}, func(_ context.Context, _ SearchQuery) ([]MetadataCandidate, error) {
		return nil, ErrTransientEnrich
	}, BatchEnrichOptions{
		MaxAttempts: 4,
		BaseDelay:   10 * time.Millisecond,
		MaxDelay:    25 * time.Millisecond,
		Sleep: func(_ context.Context, d time.Duration) error {
			delays = append(delays, d)
			return nil
		},
	})
	want := []time.Duration{10 * time.Millisecond, 20 * time.Millisecond, 25 * time.Millisecond}
	if !reflect.DeepEqual(delays, want) {
		t.Fatalf("unexpected retry delays %v, want %v", delays, want)
	}
	if !strings.Contains(sum.Results[0].Error, "canceled") {
		t.Fatalf("expected error text to mention canceled, got %q", sum.Results[0].Error)
	}
}

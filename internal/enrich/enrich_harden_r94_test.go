package enrich

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"google.golang.org/genai"
	"google.golang.org/genai/interactions/models/apierrors"
)

func TestEnrichHardenR94_IsRetryableStructuredSDKAndStatusErrors(t *testing.T) {
	t.Parallel()

	retryable := []struct {
		name string
		err  error
	}{
		{"interactions 408", &apierrors.APIError{StatusCode: 408, Message: "request timed out"}},
		{"interactions 429", &apierrors.APIError{StatusCode: 429, Message: "rate limit"}},
		{"interactions 500", &apierrors.APIError{StatusCode: 500, Message: "internal"}},
		{"interactions 502", &apierrors.APIError{StatusCode: 502, Message: "bad gateway"}},
		{"interactions 503", &apierrors.APIError{StatusCode: 503, Message: "busy"}},
		{"interactions 504", &apierrors.APIError{StatusCode: 504, Message: "gateway"}},
		{"genai value 429", genai.APIError{Code: 429, Message: "quota"}},
		{"genai ptr 503", &genai.APIError{Code: 503, Message: "unavailable"}},
		{"status 429 text", errors.New("upstream status 429")},
		{"status 502 text", errors.New("upstream status 502")},
		{"status 503 text", errors.New("upstream status 503")},
		{"status 504 text", errors.New("upstream status 504")},
		{"status 408 text", errors.New("upstream status 408")},
		{"resource exhausted text", errors.New("RESOURCE_EXHAUSTED")},
		{"overloaded text", errors.New("model overloaded")},
	}
	for _, tc := range retryable {
		t.Run(tc.name, func(t *testing.T) {
			if !isRetryableEnrichError(context.Background(), tc.err) {
				t.Fatalf("expected %s (%v) to be retryable", tc.name, tc.err)
			}
		})
	}

	nonRetryable := []struct {
		name string
		err  error
	}{
		{"interactions 401 with timeout text", &apierrors.APIError{StatusCode: 401, Message: "temporary timeout"}},
		{"interactions 403 with 503 text", &apierrors.APIError{StatusCode: 403, Message: "http 503 service unavailable"}},
		{"genai value 401 with timeout text", genai.APIError{Code: 401, Message: "temporary timeout"}},
		{"genai ptr 403 with 429 text", &genai.APIError{Code: 403, Message: "http 429 too many requests"}},
		{"interactions 400", &apierrors.APIError{StatusCode: 400, Message: "bad request"}},
		{"genai value 404", genai.APIError{Code: 404, Message: "not found"}},
	}
	for _, tc := range nonRetryable {
		t.Run(tc.name, func(t *testing.T) {
			if isRetryableEnrichError(context.Background(), tc.err) {
				t.Fatalf("expected %s (%v) to be non-retryable", tc.name, tc.err)
			}
		})
	}
}

func TestEnrichHardenR94_RunBatchSearchPrefersContextErrOnSleepCancel(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	sum := RunBatchSearch(ctx, []SearchQuery{{Title: "Sample Volume"}}, func(_ context.Context, _ SearchQuery) ([]MetadataCandidate, error) {
		return nil, &apierrors.APIError{StatusCode: 503, Message: "busy"}
	}, BatchEnrichOptions{
		MaxAttempts: 3,
		BaseDelay:   time.Millisecond,
		MaxDelay:    5 * time.Millisecond,
		Sleep: func(_ context.Context, _ time.Duration) error {
			cancel()
			return errors.New("custom sleep interrupted")
		},
	})

	if sum.FailedItems != 1 || len(sum.Results) != 1 {
		t.Fatalf("unexpected summary: %+v", sum)
	}
	if !errors.Is(sum.Results[0].Err, context.Canceled) {
		t.Fatalf("expected context.Canceled when parent canceled during sleep, got %v", sum.Results[0].Err)
	}
	if sum.Results[0].Attempts != 1 || sum.Results[0].Retries != 1 {
		t.Fatalf("expected 1 attempt and 1 retry before sleep cancel, got %+v", sum.Results[0])
	}
}

func TestEnrichHardenR94_ConcurrentStructuredRetryClassificationRace(t *testing.T) {
	t.Parallel()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			sum := RunBatchSearch(ctx, []SearchQuery{
				{Title: "Item A"},
				{Title: "Item B"},
			}, func(_ context.Context, q SearchQuery) ([]MetadataCandidate, error) {
				if q.Title == "Item A" {
					return nil, &apierrors.APIError{StatusCode: 401, Message: "temporary timeout"}
				}
				return nil, &genai.APIError{Code: 429, Message: "rate limit"}
			}, BatchEnrichOptions{
				MaxAttempts: 2,
				MaxWorkers:  2,
				BaseDelay:   time.Millisecond,
				MaxDelay:    2 * time.Millisecond,
				Sleep: func(_ context.Context, _ time.Duration) error {
					if id%2 == 0 {
						cancel()
						return errors.New("sleep aborted")
					}
					return nil
				},
			})
			if sum.Results[0].Attempts != 1 {
				t.Errorf("worker %d: expected auth APIError not to retry, got %d attempts", id, sum.Results[0].Attempts)
			}
			if sum.Results[1].Retries != 1 {
				t.Errorf("worker %d: expected 429 APIError to trigger 1 retry, got %d retries", id, sum.Results[1].Retries)
			}
		}(i)
	}
	wg.Wait()
}

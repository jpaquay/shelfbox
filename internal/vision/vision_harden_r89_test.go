package vision

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestVisionHardenR89_IsRetryableMatchesHTTPStatusVariants(t *testing.T) {
	t.Parallel()

	retryable := []string{
		"upstream HTTP 408 request timeout",
		"upstream HTTP 429 rate limited",
		"upstream HTTP 500 internal error",
		"upstream HTTP 502 bad gateway",
		"upstream HTTP 503 backend busy",
		"upstream HTTP 504 gateway timeout",
	}
	for _, msg := range retryable {
		if !isRetryableTileError(context.Background(), errors.New(msg)) {
			t.Fatalf("expected %q to be classified as retryable", msg)
		}
	}

	nonRetryable := []string{
		"HTTP 401 unauthorized: HTTP 503 backend busy",
		"HTTP 403 forbidden: HTTP 429 rate limited",
		"status 400 bad request",
		"HTTP 404 not found",
	}
	for _, msg := range nonRetryable {
		if isRetryableTileError(context.Background(), errors.New(msg)) {
			t.Fatalf("expected %q to be non-retryable", msg)
		}
	}
}

func TestVisionHardenR89_RunBatchExtractionRetriesHTTP502AndSkipsHTTP403(t *testing.T) {
	t.Parallel()

	var transientCalls atomic.Int64
	var authCalls atomic.Int64
	items := []BatchItemRequest{
		{ID: "item-502"},
		{ID: "item-403"},
	}

	sum := RunBatchExtraction(context.Background(), items, func(_ context.Context, item BatchItemRequest) (string, error) {
		if item.ID == "item-502" {
			if transientCalls.Add(1) == 1 {
				return "", errors.New("upstream HTTP 502 bad gateway")
			}
			return `{"items":[{"box_2d":[10,10,200,100],"title":"Sample Alpha","item_type":"book","confidence":"high"}]}`, nil
		}
		authCalls.Add(1)
		return "", errors.New("upstream HTTP 403 forbidden: HTTP 502 bad gateway")
	}, BatchOptions{
		MaxAttempts: 3,
		MaxWorkers:  2,
		BaseDelay:   time.Millisecond,
		MaxDelay:    5 * time.Millisecond,
		Sleep:       func(_ context.Context, _ time.Duration) error { return nil },
	})

	if transientCalls.Load() != 2 {
		t.Fatalf("expected item-502 to retry once (2 calls), got %d", transientCalls.Load())
	}
	if authCalls.Load() != 1 {
		t.Fatalf("expected item-403 to fail fast without retry (1 call), got %d", authCalls.Load())
	}
	if sum.SucceededItems != 1 || sum.FailedItems != 1 || !sum.PartialFailure || sum.TotalRetries != 1 {
		t.Fatalf("unexpected batch summary: %+v", sum)
	}
}

func TestVisionHardenR89_RecoverTruncatedItemsSkipsEarlierItemsLiteral(t *testing.T) {
	t.Parallel()

	truncated := `{"tag":"items","items":[{"box_2d":[10,20,300,80],"title":"Sample One","item_type":"book","confidence":"high"},{"box_2d":[10,90,300,150],"title":"Sample Two"`
	recovered, ok := recoverTruncatedItems(truncated)
	if !ok {
		t.Fatalf("expected truncated items payload with earlier \"items\" literal to recover")
	}
	if len(recovered) != 1 || recovered[0].Title != "Sample One" {
		t.Fatalf("unexpected recovered items: %+v", recovered)
	}

	parsed, err := ParseAndSortShelfResponse(truncated)
	if err != nil {
		t.Fatalf("ParseAndSortShelfResponse failed on recoverable payload: %v", err)
	}
	if len(parsed) != 1 || parsed[0].Title != "Sample One" {
		t.Fatalf("unexpected parsed items: %+v", parsed)
	}
}

func TestVisionHardenR89_ConcurrentHTTPRetryAndTruncationRecoveryRace(t *testing.T) {
	t.Parallel()

	truncated := `{"note":"items","items":[{"box_2d":[0,0,100,50],"title":"Entry One","item_type":"book","confidence":"high"},`
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			if !isRetryableTileError(context.Background(), errors.New("upstream HTTP 504 gateway timeout")) {
				t.Errorf("worker %d: expected HTTP 504 retryable", id)
			}
			if isRetryableTileError(context.Background(), errors.New("HTTP 401 unauthorized: HTTP 504 gateway timeout")) {
				t.Errorf("worker %d: expected HTTP 401 non-retryable", id)
			}
			got, ok := recoverTruncatedItems(truncated)
			if !ok || len(got) != 1 || got[0].Title != "Entry One" {
				t.Errorf("worker %d: unexpected recovery ok=%v got=%+v", id, ok, got)
			}
		}(i)
	}
	wg.Wait()
}

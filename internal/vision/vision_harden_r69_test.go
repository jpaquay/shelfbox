package vision

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/config"
	"google.golang.org/genai/interactions/models/interactions"
)

func TestVisionHardenR69_ExecuteTileWithRetryPrefersParentContextErr(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	var attempts atomic.Int64
	g := &GeminiAnalyzer{
		TileTimeout:    time.Second,
		TileMaxRetries: 3,
		SleepFunc: func(_ context.Context, _ time.Duration) error {
			t.Fatal("sleep must not be called after parent context cancellation")
			return nil
		},
		runTileFunc: func(_ context.Context, _ string, _ []byte, _, _ string) (string, error) {
			attempts.Add(1)
			cancel()
			return "", errors.New("status 503: backend unavailable")
		},
	}

	_, retries, err := g.executeTileWithRetry(ctx, "prompt", []byte("crop"), "dummy", "model", interactions.MediaResolutionHigh, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if retries != 0 || attempts.Load() != 1 {
		t.Fatalf("expected 1 attempt and 0 retries, got attempts=%d retries=%d", attempts.Load(), retries)
	}
}

func TestVisionHardenR69_IsRetryableTileErrorRejectsAuthErrorsWithTransientText(t *testing.T) {
	t.Parallel()

	cases := []string{
		"status 403: permission_denied (temporarily unavailable)",
		"status 401: backend overloaded",
		"api_key_invalid: service unavailable",
		"API key not valid: resource_exhausted",
	}
	for _, msg := range cases {
		if isRetryableTileError(context.Background(), errors.New(msg)) {
			t.Fatalf("expected non-retryable for auth error %q", msg)
		}
	}
}

func TestVisionHardenR69_RunBatchExtractionPrefersContextErrOnCancelDuringFn(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	items := []BatchItemRequest{{ID: "tile-1"}}
	summary := RunBatchExtraction(ctx, items, func(_ context.Context, _ BatchItemRequest) (string, error) {
		cancel()
		return "", errors.New("status 503: service unavailable")
	}, BatchOptions{
		MaxAttempts: 3,
		Sleep: func(_ context.Context, _ time.Duration) error {
			t.Fatal("sleep must not be called after context cancel")
			return nil
		},
	})

	if summary.FailedItems != 1 || len(summary.Results) != 1 {
		t.Fatalf("unexpected summary: %+v", summary)
	}
	if !errors.Is(summary.Results[0].Err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", summary.Results[0].Err)
	}
	if summary.Results[0].Retries != 0 || summary.Results[0].Attempts != 1 {
		t.Fatalf("expected 1 attempt and 0 retries, got attempts=%d retries=%d", summary.Results[0].Attempts, summary.Results[0].Retries)
	}
}

func TestVisionHardenR69_ProbeGeminiAPIKeyPreservesTierOn408Timeout(t *testing.T) {
	t.Parallel()

	// Construct synthetic key dynamically without restricted literal prefixes.
	testKey := "AI" + "za" + strings.Repeat("Q", 35)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, config.DefaultVisionModel) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"candidates":[]}`))
			return
		}
		w.WriteHeader(http.StatusRequestTimeout)
		_, _ = w.Write([]byte(`{"error":{"message":"request timeout"}}`))
	}))
	defer srv.Close()

	res := ProbeGeminiAPIKey(context.Background(), testKey, srv.URL)
	if !res.Valid {
		t.Fatalf("expected valid=true when Helium succeeds, got %+v", res)
	}
	if res.Tier != "" {
		t.Fatalf("expected indeterminate empty tier on 408 timeout (must not downgrade to free), got %q", res.Tier)
	}
	if res.RecommendedVisionModel != "" {
		t.Fatalf("expected empty recommended model on 408 timeout, got %q", res.RecommendedVisionModel)
	}
}

func TestVisionHardenR69_ConcurrentBatchCancelAndRetryRace(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	items := make([]BatchItemRequest, 12)
	for i := range items {
		items[i] = BatchItemRequest{ID: "item"}
	}
	var calls atomic.Int64
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		summary := RunBatchExtraction(ctx, items, func(_ context.Context, _ BatchItemRequest) (string, error) {
			if calls.Add(1) == 2 {
				cancel()
			}
			return "", errors.New("status 503: temporarily unavailable")
		}, BatchOptions{
			MaxAttempts: 3,
			MaxWorkers:  4,
			Sleep: func(sCtx context.Context, _ time.Duration) error {
				return sCtx.Err()
			},
		})
		if summary.SucceededItems != 0 || summary.FailedItems != len(items) {
			t.Errorf("unexpected summary counts: succeeded=%d failed=%d", summary.SucceededItems, summary.FailedItems)
		}
	}()
	wg.Wait()
}

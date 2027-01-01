package vision

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/genai"
	"google.golang.org/genai/interactions/models/apierrors"
	"google.golang.org/genai/interactions/models/interactions"
)

func TestVisionHardenR74_IsRetryableHTTP408(t *testing.T) {
	t.Parallel()

	if !isRetryableHTTPStatus(http.StatusRequestTimeout) {
		t.Fatal("expected HTTP 408 to be retryable")
	}
	if !isRetryableTileError(context.Background(), apierrors.NewAPIError("timeout", http.StatusRequestTimeout, "", nil)) {
		t.Fatal("expected interactions APIError 408 to be retryable")
	}
	if !isRetryableTileError(context.Background(), genai.APIError{Code: http.StatusRequestTimeout, Message: "request timeout"}) {
		t.Fatal("expected genai.APIError 408 to be retryable")
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if isRetryableTileError(canceledCtx, apierrors.NewAPIError("timeout", http.StatusRequestTimeout, "", nil)) {
		t.Fatal("expected canceled parent context to override HTTP 408 retryability")
	}
}

func TestVisionHardenR74_IdentifySingleItemSurfacesAuthErrOnEscalationAfterFastErr(t *testing.T) {
	t.Parallel()

	imgBytes := makeTestJPEGBytesR53(t)
	var visionCalls atomic.Int64
	fastErr := errors.New("status 503: backend temporarily unavailable")
	escAuthErr := errors.New("status 403: permission_denied")

	an := NewGeminiAnalyzer("dummy-key-r74", "")
	an.runSingleTriageFunc = func(_ context.Context, _ []byte, _, _ string) (*SingleItemTriage, error) {
		return &SingleItemTriage{
			ContainsBookProb: 0.95,
			ShotSubject:      "front_cover",
			TextLegibility:   "clear_large",
		}, nil
	}
	an.runVisionFunc = func(_ context.Context, _ string, _ map[string]any, _ []byte, _, _, _ string, _ interactions.MediaResolution, _ interactions.ThinkingLevel, _ int) (string, error) {
		if visionCalls.Add(1) == 1 {
			return "", fastErr
		}
		return "", escAuthErr
	}

	_, err := an.IdentifySingleItemDetailed(context.Background(), imgBytes, "image/jpeg", "", "")
	if !errors.Is(err, escAuthErr) {
		t.Fatalf("expected escalation auth error to surface even after fast-path error, got %v", err)
	}
	if got := visionCalls.Load(); got != 2 {
		t.Fatalf("expected 2 vision calls (fast + escalation), got %d", got)
	}
}

func TestVisionHardenR74_ExecuteTileWithRetryRetriesHTTP408Race(t *testing.T) {
	t.Parallel()

	const workers = 6
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var attempts atomic.Int64
			an := &GeminiAnalyzer{
				TileTimeout:    time.Second,
				TileMaxRetries: 2,
				SleepFunc: func(_ context.Context, _ time.Duration) error {
					return nil
				},
				runTileFunc: func(_ context.Context, _ string, _ []byte, _, _ string) (string, error) {
					if attempts.Add(1) == 1 {
						return "", apierrors.NewAPIError("timeout", http.StatusRequestTimeout, "", nil)
					}
					return `{"items":[]}`, nil
				},
			}
			out, retries, err := an.executeTileWithRetry(context.Background(), "prompt", []byte("crop"), "dummy", "model", interactions.MediaResolutionHigh, nil)
			if err != nil {
				t.Errorf("expected retry after HTTP 408 to succeed, got %v", err)
			}
			if retries != 1 || out != `{"items":[]}` {
				t.Errorf("unexpected retry outcome: retries=%d out=%q", retries, out)
			}
		}()
	}
	wg.Wait()
}

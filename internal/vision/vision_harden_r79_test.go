package vision

import (
	"context"
	"errors"
	"image"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/genai/interactions/models/interactions"
)

func TestVisionHardenR79_IsRetryableStringifiedHTTP408(t *testing.T) {
	t.Parallel()

	retryable := []string{
		"upstream status 408 timeout",
		"gateway returned HTTP 408",
		"request timeout while reading tile",
	}
	for _, msg := range retryable {
		if !isRetryableTileError(context.Background(), errors.New(msg)) {
			t.Fatalf("expected %q to be retryable", msg)
		}
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if isRetryableTileError(canceledCtx, errors.New("upstream status 408 timeout")) {
		t.Fatal("expected canceled parent context to override stringified 408 retryability")
	}

	if isRetryableTileError(context.Background(), errors.New("status 401 api_key_invalid: request timeout")) {
		t.Fatal("expected auth error mentioning request timeout to stay non-retryable")
	}
}

func TestVisionHardenR79_RunTiledAnalysisFailsFastOnAuthError(t *testing.T) {
	t.Parallel()

	img := image.NewRGBA(image.Rect(0, 0, 1200, 600))
	tiles := make([]tilePlan, 6)
	for i := range tiles {
		tiles[i] = tilePlan{Box2D: [4]int{0, 0, 1000, 1000}, Index: i}
	}

	authErr := errors.New("status 403: permission_denied")
	var calls atomic.Int64
	an := &GeminiAnalyzer{
		TileWorkers:    1,
		TileTimeout:    time.Second,
		TileMaxRetries: 2,
		runTileFunc: func(ctx context.Context, _ string, _ []byte, _, _ string) (string, error) {
			n := calls.Add(1)
			if n == 1 {
				return "", authErr
			}
			return "", ctx.Err()
		},
	}

	_, err := an.runTiledAnalysis(context.Background(), img, tiles, &ScanTriage{}, nil, "image/jpeg", "dummy-key-r79", "model", ScanModeSingleShelf, interactions.MediaResolutionHigh, nil)
	if !errors.Is(err, authErr) {
		t.Fatalf("expected root auth error, got %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected remaining queued tiles to abort immediately after auth error (calls=1), got %d", got)
	}
}

func TestVisionHardenR79_RunTiledAnalysisPrefersParentContextErrOverAuth(t *testing.T) {
	t.Parallel()

	img := image.NewRGBA(image.Rect(0, 0, 600, 400))
	tiles := []tilePlan{
		{Box2D: [4]int{0, 0, 1000, 1000}, Index: 0},
		{Box2D: [4]int{0, 0, 1000, 1000}, Index: 1},
	}

	ctx, cancel := context.WithCancel(context.Background())
	an := &GeminiAnalyzer{
		TileWorkers:    2,
		TileTimeout:    time.Second,
		TileMaxRetries: 1,
		runTileFunc: func(_ context.Context, _ string, _ []byte, _, _ string) (string, error) {
			cancel()
			return "", errors.New("status 401: api_key_invalid")
		},
	}

	_, err := an.runTiledAnalysis(ctx, img, tiles, &ScanTriage{}, nil, "image/jpeg", "dummy-key-r79", "model", ScanModeSingleShelf, interactions.MediaResolutionHigh, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected parent context.Canceled to take precedence over tile auth error, got %v", err)
	}
}

func TestVisionHardenR79_ConcurrentTiledAuthCancelRace(t *testing.T) {
	t.Parallel()

	img := image.NewRGBA(image.Rect(0, 0, 600, 400))
	tiles := []tilePlan{
		{Box2D: [4]int{0, 0, 1000, 1000}, Index: 0},
		{Box2D: [4]int{0, 0, 1000, 1000}, Index: 1},
		{Box2D: [4]int{0, 0, 1000, 1000}, Index: 2},
		{Box2D: [4]int{0, 0, 1000, 1000}, Index: 3},
	}
	authErr := errors.New("status 403: permission_denied")

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			an := &GeminiAnalyzer{
				TileWorkers:    3,
				TileTimeout:    time.Second,
				TileMaxRetries: 1,
				runTileFunc: func(ctx context.Context, _ string, _ []byte, _, _ string) (string, error) {
					if ctx.Err() != nil {
						return "", ctx.Err()
					}
					return "", authErr
				},
			}
			_, err := an.runTiledAnalysis(context.Background(), img, tiles, &ScanTriage{}, nil, "image/jpeg", "dummy-key-r79", "model", ScanModeSingleShelf, interactions.MediaResolutionHigh, nil)
			if !errors.Is(err, authErr) {
				t.Errorf("expected auth error, got %v", err)
			}
		}()
	}
	wg.Wait()
}

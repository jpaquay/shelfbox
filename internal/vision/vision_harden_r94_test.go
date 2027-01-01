package vision

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/aiclient"
	"github.com/jpaquay/shelfbox/internal/config"
	"google.golang.org/genai/interactions/models/interactions"
)

func TestVisionHardenR94_AnalyzeDetailedDirectSinglePrefersContextErrOverAuth(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	g := NewGeminiAnalyzerWithTarget(aiclient.ForAPIKey("dummy-key-r94-a"), config.DefaultVisionModel)
	g.runSingleTriageFunc = func(_ context.Context, _ []byte, _, _ string) (*SingleItemTriage, error) {
		return &SingleItemTriage{ContainsBookProb: 0.99, ShotSubject: "front_cover", TextLegibility: "clear_large"}, nil
	}

	var calls atomic.Int32
	g.runVisionFunc = func(_ context.Context, _ string, _ map[string]any, _ []byte, _, _, _ string, _ interactions.MediaResolution, _ interactions.ThinkingLevel, _ int) (string, error) {
		calls.Add(1)
		cancel()
		return "", errors.New("HTTP 401 unauthorized")
	}

	_, err := g.IdentifySingleItemDetailed(ctx, makeTestJPEGBytesR53(t), "image/jpeg", "", config.DefaultVisionModel)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("IdentifySingleItemDetailed: expected context.Canceled over auth error, got %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 vision call, got %d", calls.Load())
	}
}

func TestVisionHardenR94_ExecuteTileWithRetryPrefersParentCtxErrOnSleepErr(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	g := NewGeminiAnalyzerWithTarget(aiclient.ForAPIKey("dummy-key-r94-b"), config.DefaultVisionModel)
	g.TileMaxRetries = 2
	g.TileRetryBaseDelay = time.Millisecond
	g.runTileWithResFunc = func(_ context.Context, _ string, _ []byte, _, _ string, _ interactions.MediaResolution) (string, error) {
		return "", errors.New("HTTP 503 service unavailable")
	}
	g.SleepFunc = func(_ context.Context, _ time.Duration) error {
		cancel()
		return errors.New("custom sleep interrupted")
	}

	_, retries, err := g.executeTileWithRetry(ctx, "prompt", []byte("img"), "", config.DefaultVisionModel, interactions.MediaResolutionMedium, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled over custom sleep error, got %v", err)
	}
	if retries != 1 {
		t.Fatalf("expected 1 retry recorded before sleep cancel, got %d", retries)
	}
}

func TestVisionHardenR94_RunBatchExtractionPrefersContextErrOnSleepErr(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	sum := RunBatchExtraction(ctx, []BatchItemRequest{{ID: "tile-1"}}, func(_ context.Context, _ BatchItemRequest) (string, error) {
		return "", errors.New("HTTP 502 bad gateway")
	}, BatchOptions{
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
		t.Fatalf("expected context.Canceled over custom sleep error, got %v", sum.Results[0].Err)
	}
}

func TestVisionHardenR94_ConcurrentDirectSingleCancelAndBatchSleepRace(t *testing.T) {
	t.Parallel()

	jpegBytes := makeTestJPEGBytesR53(t)
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			g := NewGeminiAnalyzerWithTarget(aiclient.ForAPIKey("dummy-key-r94-c"), config.DefaultVisionModel)
			g.runSingleTriageFunc = func(_ context.Context, _ []byte, _, _ string) (*SingleItemTriage, error) {
				return &SingleItemTriage{ContainsBookProb: 0.99, ShotSubject: "front_cover", TextLegibility: "clear_large"}, nil
			}
			g.runVisionFunc = func(_ context.Context, _ string, _ map[string]any, _ []byte, _, _, _ string, _ interactions.MediaResolution, _ interactions.ThinkingLevel, _ int) (string, error) {
				if id%2 == 0 {
					cancel()
					return "", errors.New("HTTP 403 forbidden")
				}
				return `{"items":[{"box_2d":[0,0,1000,1000],"title":"Sample Title","item_type":"book","confidence":"high"}]}`, nil
			}

			res, err := g.IdentifySingleItemDetailed(ctx, jpegBytes, "image/jpeg", "", config.DefaultVisionModel)
			if id%2 == 0 {
				if !errors.Is(err, context.Canceled) {
					t.Errorf("worker %d: expected context.Canceled, got %v", id, err)
				}
			} else if err != nil || res == nil || res.Book == nil {
				t.Errorf("worker %d: expected success, got res=%v err=%v", id, res, err)
			}
		}(i)
	}
	wg.Wait()
}

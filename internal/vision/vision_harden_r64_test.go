package vision

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/aiclient"
	"google.golang.org/genai"
	"google.golang.org/genai/interactions/models/decisions"
	"google.golang.org/genai/interactions/models/interactions"
)

func makeTestJPEGBytesR64(t *testing.T) (image.Image, []byte) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 120, 80))
	for y := 0; y < 80; y++ {
		for x := 0; x < 120; x++ {
			img.SetRGBA(x, y, color.RGBA{R: 110, G: 130, B: 150, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return img, buf.Bytes()
}

func TestVisionHardenR64_LayoutAuthErrorFailsFastWithoutSinglePass(t *testing.T) {
	t.Parallel()

	decisionSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		resp := &decisions.CreateDecisionResponse{
			Answers: map[string]decisions.Answer{
				"contains_books":    decisions.NewAnswer(decisions.NoulAnswer{Noul: 0.95}),
				"shot_type":         decisions.NewAnswer(decisions.ChoiceAnswer{Choice: "dense_single_shelf", Confidence: 0.95}),
				"spine_density":     decisions.NewAnswer(decisions.ScoreAnswer{Score: 2.5}),
				"main_shelf_top":    decisions.NewAnswer(decisions.ChoiceAnswer{Choice: "multi", Confidence: 0.4}),
				"main_shelf_bottom": decisions.NewAnswer(decisions.ChoiceAnswer{Choice: "multi", Confidence: 0.4}),
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(decisionSrv.Close)

	_, imgBytes := makeTestJPEGBytesR64(t)
	var visionCalls atomic.Int64

	an := NewGeminiAnalyzer("dummy-key-r64", "")
	an.clientFactory = func(ctx context.Context, target aiclient.Target, _ ...genai.HTTPOptions) (*genai.Client, error) {
		return genai.NewClient(ctx, &genai.ClientConfig{
			Backend: genai.BackendGeminiAPI,
			APIKey:  target.APIKey,
			HTTPOptions: genai.HTTPOptions{
				BaseURL:    decisionSrv.URL,
				APIVersion: "v1beta",
			},
		})
	}
	an.runVisionFunc = func(_ context.Context, _ string, _ map[string]any, _ []byte, _, _, _ string, _ interactions.MediaResolution, _ interactions.ThinkingLevel, _ int) (string, error) {
		visionCalls.Add(1)
		return "", errors.New("status 401 api_key_invalid")
	}

	_, err := an.AnalyzeBookshelfDetailed(context.Background(), imgBytes, "image/jpeg", "", "", ScanModeSingleShelf)
	if err == nil || !isNonRetryableVisionAuthErr(err) {
		t.Fatalf("expected non-retryable auth error, got %v", err)
	}
	if got := visionCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 vision call (layout only, no single-pass fallback), got %d", got)
	}
}

func TestVisionHardenR64_TiledAnalysisPrefersContextErrWhenAllTilesFail(t *testing.T) {
	t.Parallel()

	img, workBytes := makeTestJPEGBytesR64(t)
	ctx, cancel := context.WithCancel(context.Background())

	an := NewGeminiAnalyzer("dummy-key-r64", "")
	an.TileWorkers = 1
	an.TileMaxRetries = -1
	var calls atomic.Int64
	an.runTileWithResFunc = func(_ context.Context, _ string, _ []byte, _, _ string, _ interactions.MediaResolution) (string, error) {
		if calls.Add(1) == 1 {
			cancel()
			return "", errors.New("status 503 service unavailable")
		}
		return "", context.Canceled
	}

	tiles := []tilePlan{
		{Box2D: [4]int{0, 0, 1000, 600}, CutRight: true, Index: 0},
		{Box2D: [4]int{0, 400, 1000, 1000}, CutLeft: true, Index: 1},
	}

	_, err := an.runTiledAnalysis(ctx, img, tiles, nil, workBytes, "image/jpeg", "", "", ScanModeSingleShelf, interactions.MediaResolutionHigh, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled when all tiles fail after cancel, got %v", err)
	}
}

func TestVisionHardenR64_BatchExtractionQueuedWorkersExitFastOnCancelRace(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int64
	var once sync.Once

	ctx, cancel := context.WithCancel(context.Background())
	items := make([]BatchItemRequest, 12)
	for i := range items {
		items[i] = BatchItemRequest{ID: "item-r64"}
	}

	done := make(chan BatchSummary, 1)
	go func() {
		done <- RunBatchExtraction(ctx, items, func(callCtx context.Context, _ BatchItemRequest) (string, error) {
			calls.Add(1)
			once.Do(func() { close(started) })
			select {
			case <-release:
				return `{"items":[]}`, nil
			case <-callCtx.Done():
				return "", callCtx.Err()
			}
		}, BatchOptions{
			MaxWorkers:  1,
			MaxAttempts: 1,
		})
	}()

	<-started
	cancel()
	close(release)

	select {
	case sum := <-done:
		if sum.FailedItems != len(items) {
			t.Fatalf("expected all %d items to fail with context.Canceled, got failed=%d succeeded=%d",
				len(items), sum.FailedItems, sum.SucceededItems)
		}
		for i, res := range sum.Results {
			if !errors.Is(res.Err, context.Canceled) {
				t.Fatalf("item %d: expected context.Canceled, got %v", i, res.Err)
			}
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("expected only 1 active item to run before queued workers exited on cancel, got %d", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for canceled batch extraction")
	}
}

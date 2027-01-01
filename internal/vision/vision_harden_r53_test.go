package vision

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"sync"
	"sync/atomic"
	"testing"

	"google.golang.org/genai/interactions/models/interactions"
)

func makeTestJPEGBytesR53(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 120, 80))
	for y := 0; y < 80; y++ {
		for x := 0; x < 120; x++ {
			img.SetRGBA(x, y, color.RGBA{R: 100, G: 120, B: 140, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

func TestVisionHardenR53_TriageAndVisionFailFastOnCanceledContext(t *testing.T) {
	t.Parallel()

	imgBytes := makeTestJPEGBytesR53(t)
	var triageCalls, visionCalls atomic.Int64

	an := NewGeminiAnalyzer("dummy-key-r53", "")
	an.runSingleTriageFunc = func(_ context.Context, _ []byte, _, _ string) (*SingleItemTriage, error) {
		triageCalls.Add(1)
		return &SingleItemTriage{ContainsBookProb: 0.9}, nil
	}
	an.runVisionFunc = func(_ context.Context, _ string, _ map[string]any, _ []byte, _, _, _ string, _ interactions.MediaResolution, _ interactions.ThinkingLevel, _ int) (string, error) {
		visionCalls.Add(1)
		return `{"items":[]}`, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := an.TriageSingleItem(ctx, imgBytes, "image/jpeg", ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("TriageSingleItem canceled err = %v, want context.Canceled", err)
	}
	if _, err := an.TriageImage(ctx, imgBytes, "image/jpeg", ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("TriageImage canceled err = %v, want context.Canceled", err)
	}
	if _, err := an.runVisionInteractionWithConfig(ctx, "prompt", shelfSchema, imgBytes, "image/jpeg", "", "dummy-model-r53", interactions.MediaResolutionLow, interactions.ThinkingLevelMinimal, 128); !errors.Is(err, context.Canceled) {
		t.Fatalf("runVisionInteractionWithConfig canceled err = %v, want context.Canceled", err)
	}
	if _, err := an.IdentifySingleItemDetailed(ctx, imgBytes, "image/jpeg", "", ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("IdentifySingleItemDetailed canceled err = %v, want context.Canceled", err)
	}
	if _, err := an.AnalyzeBookshelfDetailed(ctx, imgBytes, "image/jpeg", "", "", ScanModeSingleShelf); !errors.Is(err, context.Canceled) {
		t.Fatalf("AnalyzeBookshelfDetailed canceled err = %v, want context.Canceled", err)
	}
	if triageCalls.Load() != 0 || visionCalls.Load() != 0 {
		t.Fatalf("expected 0 hook invocations on canceled ctx, got triage=%d vision=%d", triageCalls.Load(), visionCalls.Load())
	}
}

func TestVisionHardenR53_IdentifySingleItemStopsOnCancelDuringTriageAndPass(t *testing.T) {
	t.Parallel()

	imgBytes := makeTestJPEGBytesR53(t)

	t.Run("cancel_during_triage_does_not_fall_through", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		var visionCalls atomic.Int64

		an := NewGeminiAnalyzer("dummy-key-r53", "")
		an.runSingleTriageFunc = func(_ context.Context, _ []byte, _, _ string) (*SingleItemTriage, error) {
			cancel()
			return nil, context.Canceled
		}
		an.runVisionFunc = func(_ context.Context, _ string, _ map[string]any, _ []byte, _, _, _ string, _ interactions.MediaResolution, _ interactions.ThinkingLevel, _ int) (string, error) {
			visionCalls.Add(1)
			return `{"items":[]}`, nil
		}

		_, err := an.IdentifySingleItemDetailed(ctx, imgBytes, "image/jpeg", "", "")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if got := visionCalls.Load(); got != 0 {
			t.Fatalf("expected 0 vision calls after triage cancellation, got %d", got)
		}
	})

	t.Run("cancel_during_first_pass_does_not_escalate", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		var visionCalls atomic.Int64

		an := NewGeminiAnalyzer("dummy-key-r53", "")
		an.runSingleTriageFunc = func(_ context.Context, _ []byte, _, _ string) (*SingleItemTriage, error) {
			return &SingleItemTriage{
				ContainsBookProb: 0.95,
				ShotSubject:      "front_cover",
				TextLegibility:   "clear_large",
			}, nil
		}
		an.runVisionFunc = func(_ context.Context, _ string, _ map[string]any, _ []byte, _, _, _ string, _ interactions.MediaResolution, _ interactions.ThinkingLevel, _ int) (string, error) {
			visionCalls.Add(1)
			cancel()
			return "", context.Canceled
		}

		_, err := an.IdentifySingleItemDetailed(ctx, imgBytes, "image/jpeg", "", "")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if got := visionCalls.Load(); got != 1 {
			t.Fatalf("expected exactly 1 vision call without escalation after cancel, got %d", got)
		}
	})
}

func TestVisionHardenR53_ConcurrentCanceledIdentifyRace(t *testing.T) {
	t.Parallel()

	imgBytes := makeTestJPEGBytesR53(t)
	an := NewGeminiAnalyzer("dummy-key-r53", "")
	an.runSingleTriageFunc = func(ctx context.Context, _ []byte, _, _ string) (*SingleItemTriage, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return &SingleItemTriage{ContainsBookProb: 0.95, ShotSubject: "front_cover", TextLegibility: "clear_large"}, nil
	}
	an.runVisionFunc = func(ctx context.Context, _ string, _ map[string]any, _ []byte, _, _, _ string, _ interactions.MediaResolution, _ interactions.ThinkingLevel, _ int) (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		return `{"items":[{"box_2d":[0,0,1000,1000],"title":"Sample Title R53","item_type":"book","confidence":"high"}]}`, nil
	}

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			ctx, cancel := context.WithCancel(context.Background())
			if id%2 == 0 {
				cancel()
			} else {
				defer cancel()
			}
			_, err := an.IdentifySingleItemDetailed(ctx, imgBytes, "image/jpeg", "", "")
			if id%2 == 0 && !errors.Is(err, context.Canceled) {
				t.Errorf("worker %d: expected context.Canceled, got %v", id, err)
			}
			if id%2 != 0 && err != nil {
				t.Errorf("worker %d: unexpected error: %v", id, err)
			}
		}(i)
	}
	wg.Wait()
}

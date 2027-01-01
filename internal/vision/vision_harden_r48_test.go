package vision

import (
	"context"
	"image"
	"image/color"
	"sync"
	"testing"
	"time"

	"google.golang.org/genai/interactions/models/interactions"
)

func TestVisionHardenR48_RunTiledAnalysisProgressNoCallbackDeadlockAndFIFO(t *testing.T) {
	t.Parallel()

	img := image.NewRGBA(image.Rect(0, 0, 200, 100))
	for y := 0; y < 100; y++ {
		for x := 0; x < 200; x++ {
			img.SetRGBA(x, y, color.RGBA{R: 120, G: 130, B: 140, A: 255})
		}
	}

	tiles := []tilePlan{
		{Box2D: [4]int{0, 0, 1000, 500}, Index: 0},
		{Box2D: [4]int{0, 500, 1000, 1000}, Index: 1},
	}

	siblingFinished := make(chan struct{})
	var closeOnce sync.Once
	an := NewGeminiAnalyzer("dummy-key-r48", "")
	an.TileWorkers = 2
	an.runTileWithResFunc = func(_ context.Context, _ string, _ []byte, _, _ string, _ interactions.MediaResolution) (string, error) {
		closeOnce.Do(func() { close(siblingFinished) })
		return `{"items":[{"box_2d":[10,10,900,200],"title":"Sample Title","item_type":"book","confidence":"high"}]}`, nil
	}

	// Unguarded slice verifies onProgress is strictly serialized (no -race failure).
	var events []ScanProgress
	res, err := an.runTiledAnalysis(
		context.Background(),
		img,
		tiles,
		nil,
		nil,
		"image/jpeg",
		"dummy-key-r48",
		"dummy-model-r48",
		ScanModeSingleShelf,
		interactions.MediaResolutionHigh,
		func(p ScanProgress) {
			if p.CompletedTiles == 1 {
				// Wait for sibling tile completion; would deadlock if callback held progMu.
				select {
				case <-siblingFinished:
				case <-time.After(2 * time.Second):
					t.Errorf("timed out waiting for sibling tile while emitting progress")
				}
			}
			events = append(events, p)
		},
	)
	if err != nil {
		t.Fatalf("runTiledAnalysis error: %v", err)
	}
	if res == nil || len(res.Books) == 0 {
		t.Fatalf("expected detected books, got %+v", res)
	}
	if len(events) < 3 {
		t.Fatalf("expected initial + 2 completion + merging events, got %d", len(events))
	}
	prevCompleted := -1
	for _, ev := range events {
		if ev.Stage == "reading" {
			if ev.CompletedTiles < prevCompleted {
				t.Fatalf("non-monotonic CompletedTiles: %d after %d", ev.CompletedTiles, prevCompleted)
			}
			prevCompleted = ev.CompletedTiles
		}
	}
	if prevCompleted != len(tiles) {
		t.Fatalf("expected final reading CompletedTiles=%d, got %d", len(tiles), prevCompleted)
	}
}

func TestVisionHardenR48_ExecuteTileWithRetryNilContext(t *testing.T) {
	t.Parallel()

	an := NewGeminiAnalyzer("dummy-key-r48", "")
	an.runTileWithResFunc = func(_ context.Context, _ string, _ []byte, _, _ string, _ interactions.MediaResolution) (string, error) {
		return `{"items":[]}`, nil
	}
	var nilCtx context.Context
	out, retries, err := an.executeTileWithRetry(nilCtx, "prompt", []byte("img"), "dummy-key-r48", "dummy-model-r48", interactions.MediaResolutionLow, nil)
	if err != nil || retries != 0 || out != `{"items":[]}` {
		t.Fatalf("unexpected result: out=%q retries=%d err=%v", out, retries, err)
	}
}

func TestVisionHardenR48_DeduplicateWarningsNoSliceAlias(t *testing.T) {
	t.Parallel()

	in := []RoutedDetection{
		{
			Book:            DetectedBook{Box2D: [4]int{10, 10, 100, 50}, Title: "Sample Book A", Confidence: "medium"},
			ConfidenceScore: 0.60,
			ReviewStatus:    ReviewStatusNeedsReview,
			Warnings:        []string{"invalid_isbn"},
		},
	}
	out := DeduplicateRoutedDetections(in)
	if len(out) != 1 || len(out[0].Warnings) != 1 {
		t.Fatalf("unexpected dedup output: %+v", out)
	}
	in[0].Warnings[0] = "mutated_warning"
	if out[0].Warnings[0] != "invalid_isbn" {
		t.Fatalf("DeduplicateRoutedDetections aliased caller Warnings slice: got %q, want %q", out[0].Warnings[0], "invalid_isbn")
	}
}

package vision

import (
	"context"
	"errors"
	"image"
	"image/color"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/aiclient"
	"google.golang.org/genai"
	"google.golang.org/genai/interactions/models/interactions"
)

func TestBOMAndTruncatedRecoveryBoundaries(t *testing.T) {
	bomPayload := "\ufeff```json\n{\"items\":[{\"box_2d\":[10,10,100,60],\"title\":\"Thorgal\",\"confidence\":\"high\"}]}\n```"
	strictRes, err := ParseVisionResponseStrict(bomPayload)
	if err != nil || len(strictRes.Accepted) != 1 || strictRes.Accepted[0].Book.Title != "Thorgal" {
		t.Fatalf("expected BOM-prefixed strict parse to succeed, got res=%+v err=%v", strictRes, err)
	}
	shelfRes, err := ParseAndSortShelfResponse(bomPayload)
	if err != nil || len(shelfRes) != 1 || shelfRes[0].Title != "Thorgal" {
		t.Fatalf("expected BOM-prefixed shelf parse to succeed, got res=%+v err=%v", shelfRes, err)
	}

	// Must NOT recover objects appearing after the closing ']' of the "items" array.
	afterArray := `{"items":[{"box_2d":[10,10,100,50],"title":"Valid Book"}], "extra":{"box_2d":[10,60,100,100],"title":"Injected"}}`
	recovered, ok := recoverTruncatedItems(afterArray)
	if !ok || len(recovered) != 1 || recovered[0].Title != "Valid Book" {
		t.Fatalf("expected only [Valid Book] recovered before ']', got ok=%v items=%+v", ok, recovered)
	}

	// Must NOT latch onto an unrelated array when "items" is not an array.
	wrongField := `{"items":"bad","other":[{"box_2d":[10,10,100,50],"title":"Unrelated"}]}`
	if got, ok := recoverTruncatedItems(wrongField); ok || len(got) != 0 {
		t.Fatalf("expected no recovery when items is non-array, got ok=%v items=%+v", ok, got)
	}

	// Bare truncated array without wrapper should still recover complete item objects.
	bare := `[{"box_2d":[10,10,100,50],"title":"Bare Book"},{"box_2d":[10,60,100`
	gotBare, ok := recoverTruncatedItems(bare)
	if !ok || len(gotBare) != 1 || gotBare[0].Title != "Bare Book" {
		t.Fatalf("expected bare truncated array recovery of [Bare Book], got ok=%v items=%+v", ok, gotBare)
	}
}

func TestRunTiledAnalysisImmediateContextCancellation(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 200, 100))
	for y := 0; y < 100; y++ {
		for x := 0; x < 200; x++ {
			img.Set(x, y, color.RGBA{R: 120, G: 120, B: 120, A: 255})
		}
	}

	var calls atomic.Int32
	g := &GeminiAnalyzer{
		TileWorkers: 2,
		runTileFunc: func(_ context.Context, _ string, _ []byte, _, _ string) (string, error) {
			calls.Add(1)
			return `{"items":[]}`, nil
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	tiles := []tilePlan{
		{Box2D: [4]int{0, 0, 500, 500}, Index: 0},
		{Box2D: [4]int{0, 500, 500, 1000}, Index: 1},
		{Box2D: [4]int{500, 0, 1000, 500}, Index: 2},
		{Box2D: [4]int{500, 500, 1000, 1000}, Index: 3},
	}
	res, err := g.runTiledAnalysis(ctx, img, tiles, &ScanTriage{}, nil, "image/jpeg", "key", "gemini-4-helium", ScanModeFullShelf, interactions.MediaResolutionHigh, func(ScanProgress) {})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("expected 0 tile calls on pre-canceled context, got %d", calls.Load())
	}
	if res == nil || res.FailedTiles != len(tiles) {
		t.Fatalf("expected all %d tiles marked failed, got %+v", len(tiles), res)
	}
}

func TestGeminiClientCacheCapacityPreservesHotHitRace(t *testing.T) {
	var created atomic.Int32
	hotClient := &genai.Client{}
	g := &GeminiAnalyzer{
		clientFactory: func(_ context.Context, target aiclient.Target, _ ...genai.HTTPOptions) (*genai.Client, error) {
			created.Add(1)
			if strings.HasSuffix(target.APIKey, "hot") {
				return hotClient, nil
			}
			return &genai.Client{}, nil
		},
	}

	// Fill cache to capacity, including the hot key.
	hotTarget := aiclient.ForAPIKey("test-client-cache-hot")
	if c, err := g.getClient(hotTarget, "v1beta"); err != nil || c != hotClient {
		t.Fatalf("initial hot getClient failed: err=%v", err)
	}
	for i := 0; i < maxCachedVisionClients-1; i++ {
		if _, err := g.getClient(aiclient.ForAPIKey("test-client-cache-"+string(rune('a'+i%26))+string(rune('A'+i/26))), "v1beta"); err != nil {
			t.Fatalf("fill getClient %d: %v", i, err)
		}
	}

	// Concurrent lookups for the existing hot key at full capacity must reuse it, not wipe the map.
	before := created.Load()
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := g.getClient(hotTarget, "v1beta")
			if err != nil || c != hotClient {
				t.Errorf("expected cached hot client reused, got err=%v same=%v", err, c == hotClient)
			}
		}()
	}
	wg.Wait()
	if got := created.Load(); got != before {
		t.Fatalf("expected 0 new clients created for hot key at capacity, got %d", got-before)
	}
}

func TestRunBatchExtractionMalformedAndCancelRace(t *testing.T) {
	items := []BatchItemRequest{{ID: "ok-1"}, {ID: "bad-json"}, {ID: "cancel-3"}}
	var wg sync.WaitGroup
	for r := 0; r < 6; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			summary := RunBatchExtraction(ctx, items, func(_ context.Context, it BatchItemRequest) (string, error) {
				switch it.ID {
				case "ok-1":
					return `{"items":[{"box_2d":[10,10,100,60],"title":"Astérix","confidence_score":0.92}]}`, nil
				case "bad-json":
					cancel()
					return `{"items":[{"title":"Broken`, nil
				default:
					return "", errors.New("should not run")
				}
			}, BatchOptions{
				MaxAttempts: 2,
				BaseDelay:   time.Millisecond,
				Sleep:       func(context.Context, time.Duration) error { return nil },
			})
			if summary.SucceededItems != 1 || summary.FailedItems != 2 || !summary.PartialFailure {
				t.Errorf("unexpected summary: %+v", summary)
			}
			if !errors.Is(summary.Results[2].Err, context.Canceled) {
				t.Errorf("expected item 3 context.Canceled, got %v", summary.Results[2].Err)
			}
		}()
	}
	wg.Wait()
}

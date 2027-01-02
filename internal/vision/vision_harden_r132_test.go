package vision

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/aiclient"
	"github.com/jpaquay/shelfbox/internal/config"
	"google.golang.org/genai"
	"google.golang.org/genai/interactions/models/decisions"
	"google.golang.org/genai/interactions/models/interactions"
)

func makeTestPNGR132(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: uint8((x + 17) % 256), G: uint8((y + 31) % 256), B: 120, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func TestVisionDedupAndGeometryEdgesR132(t *testing.T) {
	// SameBookMetadata via high Jaccard token overlap (>= 0.80) and via stripped-series title match.
	if !SameBookMetadata(
		DetectedBook{Title: "chronicles galaxy star empire dawn"},
		DetectedBook{Title: "chronicles galaxy star empire"},
	) {
		t.Fatalf("expected 4/5 Jaccard title overlap (0.80) to match")
	}
	if !SameBookMetadata(
		DetectedBook{SeriesName: "Alpha Saga", VolumeNumber: "1", Title: "Alpha Saga Hidden Fortress"},
		DetectedBook{SeriesName: "Alpha Saga", VolumeNumber: "1", Title: "Hidden Fortress"},
	) {
		t.Fatalf("expected stripped-series title match")
	}
	if r := tokenOverlapRatio("!!!", "???"); r != 0 {
		t.Fatalf("expected 0 overlap when normalized union is empty, got %v", r)
	}

	// mergeDetectedBookFields fills empty Title and sanitizes ISBN.
	merged := mergeDetectedBookFields(
		DetectedBook{ISBN: "not-an-isbn", Title: "  "},
		DetectedBook{ISBN: "978-0-13-110362-7", Title: "Recovered Title"},
	)
	if merged.Title != "Recovered Title" || merged.ISBN != "9780131103627" {
		t.Fatalf("unexpected merged book: %+v", merged)
	}

	// sameBookMetadataNorm series+volume and title overlap branches.
	a := precomputeBookMeta(DetectedBook{SeriesName: "Beta Tales", VolumeNumber: "4", Title: "One"})
	b := precomputeBookMeta(DetectedBook{SeriesName: "Beta Tales", VolumeNumber: "4", Title: "Two"})
	if !sameBookMetadataNorm(a, b) {
		t.Fatalf("expected matching series+volume to match in sameBookMetadataNorm")
	}
	c := precomputeBookMeta(DetectedBook{Title: "alpha beta gamma delta epsilon"})
	d := precomputeBookMeta(DetectedBook{Title: "alpha beta gamma delta"})
	if !sameBookMetadataNorm(c, d) {
		t.Fatalf("expected 0.80 Jaccard title overlap in sameBookMetadataNorm")
	}

	// DeduplicateAcrossScans fallback to sameBookMetadataNorm when exact keys differ.
	deduped := DeduplicateAcrossScans([]DetectedBook{
		{Title: "one two three four five", Authors: "Author A", Box2D: [4]int{10, 10, 100, 50}},
		{Title: "one two three four", Publisher: "Press B", Box2D: [4]int{10, 60, 100, 100}},
	})
	if len(deduped) != 1 || deduped[0].Publisher != "Press B" {
		t.Fatalf("expected DeduplicateAcrossScans fallback merge, got %+v", deduped)
	}

	// DeduplicateRoutedDetections IoU + matching key branch.
	routed := DeduplicateRoutedDetections([]RoutedDetection{
		{Book: DetectedBook{Title: "Same Spine", Box2D: [4]int{100, 100, 400, 200}}, ReviewStatus: ReviewStatusAccepted},
		{Book: DetectedBook{Title: "Same Spine", Publisher: "Merged Press", Box2D: [4]int{102, 102, 400, 200}}, ReviewStatus: ReviewStatusAccepted},
	})
	if len(routed) != 1 || routed[0].Book.Publisher != "Merged Press" {
		t.Fatalf("expected DeduplicateRoutedDetections IoU merge, got %+v", routed)
	}

	// Degenerate geometry guards.
	if got := boxIoU([4]int{10, 10, 10, 10}, [4]int{10, 10, 10, 10}); got != 0 {
		t.Fatalf("expected 0 IoU for zero-area boxes, got %v", got)
	}
	if got := verticalOverlapRatio(10, 10, 0, 100); got != 0 {
		t.Fatalf("expected 0 verticalOverlapRatio for zero-height box, got %v", got)
	}
	if got := horizOverlapRatio([4]int{0, 10, 100, 10}, [4]int{0, 0, 100, 100}); got != 0 {
		t.Fatalf("expected 0 horizOverlapRatio for zero-width box, got %v", got)
	}
	if !boxesSamePhysicalBook(
		tileDetection{Book: DetectedBook{Title: "Twin", Box2D: [4]int{100, 100, 500, 200}}},
		tileDetection{Book: DetectedBook{Title: "Twin", Box2D: [4]int{110, 160, 490, 260}}},
	) {
		t.Fatalf("expected overlapping same-metadata boxes to match")
	}

	// SortBooksByShelf tie-breaks by Box2D[0] when rows share vertical band.
	sorted := []DetectedBook{
		{Title: "Lower", Box2D: [4]int{120, 100, 400, 200}},
		{Title: "Upper", Box2D: [4]int{100, 100, 400, 200}},
	}
	SortBooksByShelf(sorted)
	if len(sorted) != 2 || sorted[0].Title != "Upper" {
		t.Fatalf("expected Upper before Lower on tie-break, got %+v", sorted)
	}
}

func TestVisionCropEXIFTileAndRetryEdgesR132(t *testing.T) {
	// planTilesWithLimits dense wide band forces n >= 2.
	tiles := planTilesWithLimits([]shelfBand{
		{Box2D: [4]int{100, 50, 500, 950}, EstimatedBooks: 24},
	}, 2000, 30, 6)
	if len(tiles) < 2 {
		t.Fatalf("expected dense wide band to produce >= 2 tiles, got %d", len(tiles))
	}

	// Sub-image with non-zero Min bounds + crop extending past edges + pixel cap scaling.
	full := image.NewRGBA(image.Rect(10, 10, 210, 210))
	sub := full.SubImage(image.Rect(10, 10, 210, 210))
	if _, err := encodeJPEGNormalizedCrop(sub, [4]int{-20, -20, 1020, 1020}, 400); err != nil {
		t.Fatalf("encodeJPEGNormalizedCrop clamped subimage: %v", err)
	}
	// Very tall/wide crop triggers maxCropUpscalePixels cap.
	wide := image.NewRGBA(image.Rect(0, 0, 1500, 1200))
	if _, err := encodeJPEGNormalizedCrop(wide, [4]int{0, 0, 1000, 1000}, 2000); err != nil {
		t.Fatalf("encodeJPEGNormalizedCrop pixel-capped: %v", err)
	}

	// readJPEGEXIFOrientation malformed/truncated markers return 1 cleanly.
	if got := readJPEGEXIFOrientation([]byte{0xFF, 0xD8, 0xFF, 0xFF}); got != 1 {
		t.Fatalf("expected 1 for truncated fill bytes, got %d", got)
	}
	if got := readJPEGEXIFOrientation([]byte{0xFF, 0xD8, 0xFF, 0xE1, 0x00}); got != 1 {
		t.Fatalf("expected 1 for truncated segment length, got %d", got)
	}

	// decodeAndOrientImage returns decode error for corrupt bytes that fail decode.
	if _, _, _, err := decodeAndOrientImage([]byte("not-an-image")); err == nil {
		t.Fatalf("expected decode error for invalid image bytes")
	}

	// sleepWithContext nil ctx, canceled ctx, custom sleepFn error.
	var nilCtx context.Context
	if err := sleepWithContext(nilCtx, 0, nil); err != nil {
		t.Fatalf("expected nil error for zero delay with nil ctx, got %v", err)
	}
	customErr := errors.New("sleep interrupted")
	if err := sleepWithContext(context.Background(), time.Millisecond, func(_ context.Context, _ time.Duration) error {
		return customErr
	}); !errors.Is(err, customErr) {
		t.Fatalf("expected custom sleep error, got %v", err)
	}

	// computeRetryDelay exercises negative jitter branch across retries.
	for attempt := 0; attempt < 16; attempt++ {
		d := computeRetryDelay(errors.New("429"), attempt, 50*time.Millisecond)
		if d <= 0 {
			t.Fatalf("expected positive retry delay, got %v", d)
		}
	}

	// detectShelfBands returns parse error on invalid JSON.
	an := NewGeminiAnalyzer("dummy-key-r132", "")
	an.runVisionFunc = func(_ context.Context, _ string, _ map[string]any, _ []byte, _, _, _ string, _ interactions.MediaResolution, _ interactions.ThinkingLevel, _ int) (string, error) {
		return "{invalid-json", nil
	}
	if _, err := an.detectShelfBands(context.Background(), []byte("img"), "image/jpeg", "", ""); err == nil || !strings.Contains(err.Error(), "parse layout json") {
		t.Fatalf("expected parse layout json error, got %v", err)
	}

	// runTiledAnalysis: workers clamped, degenerate crop failure, tile parse error, all-failed error.
	img := image.NewRGBA(image.Rect(0, 0, 200, 200))
	anTile := NewGeminiAnalyzer("dummy-key-r132", "")
	anTile.TileWorkers = 0
	anTile.TileMaxRetries = 0
	anTile.runTileWithResFunc = func(_ context.Context, _ string, _ []byte, _, _ string, _ interactions.MediaResolution) (string, error) {
		return "{bad-json", nil
	}
	// runTiledAnalysis: all tiles failing returns firstErr; partial tile failure preserves valid book.
	res, err := anTile.runTiledAnalysis(context.Background(), img, []tilePlan{
		{Index: 0, Box2D: [4]int{0, 0, 1, 1}},      // degenerate crop
		{Index: 1, Box2D: [4]int{0, 0, 1000, 500}}, // parse error
	}, nil, makeTestPNGR132(t, 64, 64), "image/png", "", "", ScanModeSingleShelf, interactions.MediaResolutionHigh, nil)
	if err == nil {
		t.Fatalf("expected error when all tiles fail")
	}
	if res == nil || res.FailedTiles != 2 {
		t.Fatalf("expected FailedTiles == 2, got %+v", res)
	}
	anTile.runTileWithResFunc = func(_ context.Context, _ string, _ []byte, _, _ string, _ interactions.MediaResolution) (string, error) {
		return `{"items":[{"box_2d":[10,10,500,200],"title":"Valid Tile Book"}]}`, nil
	}
	partialRes, partialErr := anTile.runTiledAnalysis(context.Background(), img, []tilePlan{
		{Index: 0, Box2D: [4]int{0, 0, 1, 1}},      // degenerate crop
		{Index: 1, Box2D: [4]int{0, 0, 1000, 500}}, // succeeds
	}, nil, makeTestPNGR132(t, 64, 64), "image/png", "", "", ScanModeSingleShelf, interactions.MediaResolutionHigh, nil)
	if partialErr != nil || partialRes == nil || partialRes.FailedTiles != 1 || len(partialRes.Books) != 1 {
		t.Fatalf("expected partial tile success, got res=%+v err=%v", partialRes, partialErr)
	}
}

func TestVisionBatchDecisionAndGeminiEdgesR132(t *testing.T) {
	// ParseAndSortShelfResponse: empty item skipped, series+vol fallback, raw spine fallback, placeholder dropped vs kept.
	raw := `{"items":[
		{"box_2d":[10,10,100,50],"title":"","series_name":"","raw_spine_text":""},
		{"box_2d":[10,60,100,100],"title":"","series_name":"Chronicles","volume_number":"7"},
		{"box_2d":[10,110,100,150],"title":"","raw_spine_text":"Atlas Compendium"},
		{"box_2d":[10,160,100,200],"title":"Unknown","series_name":"Mystery","volume_number":"2"},
		{"box_2d":[10,210,100,250],"title":"Unknown"}
	]}`
	books, err := ParseAndSortShelfResponse(raw)
	if err != nil {
		t.Fatalf("ParseAndSortShelfResponse: %v", err)
	}
	if len(books) != 3 {
		t.Fatalf("expected 3 kept books, got %d: %+v", len(books), books)
	}
	if books[0].Title != "Chronicles #7" || books[1].Title != "Atlas Compendium" || books[2].Title != "Mystery #2" {
		t.Fatalf("unexpected synthesized titles: %+v", books)
	}

	// recoverTruncatedItems missing '[' returns false.
	if _, ok := recoverTruncatedItems(`{"items": null}`); ok {
		t.Fatalf("expected recoverTruncatedItems to return false without '['")
	}

	// parseVisionResponseStrict malformed array after '['.
	if _, err := parseVisionResponseStrict(`{"items": [not-json}`, false); err == nil {
		t.Fatalf("expected strict parse error on malformed items array")
	}

	// AnalyzeBookshelf / AnalyzeBookshelfWithProgress / IdentifySingleItem with nil ctx.
	var nilCtx context.Context
	imgBytes := makeTestPNGR132(t, 64, 64)
	triageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(&decisions.CreateDecisionResponse{
			Answers: map[string]decisions.Answer{
				"contains_books": decisions.NewAnswer(decisions.NoulAnswer{Noul: 0.95}),
				"shot_type":      decisions.NewAnswer(decisions.ChoiceAnswer{Choice: "dense_single_shelf", Confidence: 0.9}),
			},
		})
	}))
	defer triageSrv.Close()
	an := NewGeminiAnalyzer("dummy-key-r132", "")
	an.clientFactory = func(fCtx context.Context, target aiclient.Target, _ ...genai.HTTPOptions) (*genai.Client, error) {
		return genai.NewClient(fCtx, &genai.ClientConfig{
			Backend: genai.BackendGeminiAPI,
			APIKey:  target.APIKey,
			HTTPOptions: genai.HTTPOptions{
				BaseURL:    triageSrv.URL,
				APIVersion: "v1beta",
			},
		})
	}
	an.runVisionFunc = func(_ context.Context, _ string, _ map[string]any, _ []byte, _, _, _ string, _ interactions.MediaResolution, _ interactions.ThinkingLevel, _ int) (string, error) {
		return `{"shelves":[],"items":[{"box_2d":[10,10,500,100],"title":"Single Shelf Book"}]}`, nil
	}
	gotBooks, err := an.AnalyzeBookshelf(nilCtx, imgBytes, "image/png", "", "", ScanModeSingleShelf)
	if err != nil || len(gotBooks) != 1 {
		t.Fatalf("AnalyzeBookshelf(nilCtx): books=%+v err=%v", gotBooks, err)
	}

	// IdentifySingleItem: auth error from triage fails fast; unusable book returns ErrNoBooksDetected.
	anSingle := NewGeminiAnalyzer("dummy-key-r132", "")
	anSingle.runSingleTriageFunc = func(_ context.Context, _ []byte, _, _ string) (*SingleItemTriage, error) {
		return nil, errors.New("401 api_key_invalid")
	}
	if _, err := anSingle.IdentifySingleItem(nilCtx, imgBytes, "image/png", "", ""); err == nil {
		t.Fatalf("expected auth error from IdentifySingleItem")
	}
	anSingle.runSingleTriageFunc = func(_ context.Context, _ []byte, _, _ string) (*SingleItemTriage, error) {
		return &SingleItemTriage{ContainsBookProb: 0.95, ShotSubject: "front_cover"}, nil
	}
	anSingle.runVisionFunc = func(_ context.Context, _ string, _ map[string]any, _ []byte, _, _, _ string, _ interactions.MediaResolution, _ interactions.ThinkingLevel, _ int) (string, error) {
		return `{"items":[]}`, nil
	}
	if _, err := anSingle.IdentifySingleItemDetailed(context.Background(), imgBytes, "image/png", "", ""); err == nil || !strings.Contains(err.Error(), "no book or barcode detected") {
		t.Fatalf("expected no book or barcode detected error for empty single item, got %v", err)
	}

	// Vertex target model rewrite on IdentifySingleItemDetailed.
	var seenModel string
	anVertex := &GeminiAnalyzer{
		ServerTarget: aiclient.ForVertex("proj-r132", "us-central1"),
		runSingleTriageFunc: func(_ context.Context, _ []byte, _, _ string) (*SingleItemTriage, error) {
			return &SingleItemTriage{ContainsBookProb: 0.95, ShotSubject: "single_spine", TextLegibility: "degraded"}, nil
		},
		runVisionFunc: func(_ context.Context, _ string, _ map[string]any, _ []byte, _, _, model string, _ interactions.MediaResolution, _ interactions.ThinkingLevel, _ int) (string, error) {
			seenModel = model
			return `{"items":[{"box_2d":[0,0,900,900],"title":"Vertex Book"}]}`, nil
		},
	}
	if res, err := anVertex.IdentifySingleItemDetailed(context.Background(), imgBytes, "image/png", "", config.ModelGemini4Helium); err != nil || res.Book == nil {
		t.Fatalf("IdentifySingleItemDetailed vertex: res=%+v err=%v", res, err)
	}
	if seenModel != config.ModelGemini4Hydrogen {
		t.Fatalf("expected vertex rewrite to %q, got %q", config.ModelGemini4Hydrogen, seenModel)
	}

	// TriageSingleItem & TriageImage with nil ctx and mock Decisions server returning empty response.
	decisionSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(&decisions.CreateDecisionResponse{
			Answers: map[string]decisions.Answer{
				"contains_book": decisions.NewAnswer(decisions.NoulAnswer{Noul: 0.9}),
			},
		})
	}))
	defer decisionSrv.Close()

	anDec := NewGeminiAnalyzer("dummy-key-r132", "")
	anDec.clientFactory = func(fCtx context.Context, target aiclient.Target, _ ...genai.HTTPOptions) (*genai.Client, error) {
		return genai.NewClient(fCtx, &genai.ClientConfig{
			Backend: genai.BackendGeminiAPI,
			APIKey:  target.APIKey,
			HTTPOptions: genai.HTTPOptions{
				BaseURL:    decisionSrv.URL,
				APIVersion: "v1beta",
			},
		})
	}
	if _, err := anDec.TriageSingleItem(nilCtx, imgBytes, "image/png", ""); err != nil {
		t.Fatalf("TriageSingleItem(nilCtx): %v", err)
	}
	if _, err := anDec.TriageImage(nilCtx, imgBytes, "image/png", ""); err != nil {
		t.Fatalf("TriageImage(nilCtx): %v", err)
	}

	// runVisionInteractionWithConfig with nil ctx and clientFactory error.
	anErr := NewGeminiAnalyzer("dummy-key-r132", "")
	anErr.clientFactory = func(_ context.Context, _ aiclient.Target, _ ...genai.HTTPOptions) (*genai.Client, error) {
		return nil, errors.New("factory failed")
	}
	if _, err := anErr.runVisionInteractionWithConfig(nilCtx, "p", shelfSchema, imgBytes, "image/png", "", "model", interactions.MediaResolutionLow, interactions.ThinkingLevelMinimal, 64); err == nil {
		t.Fatalf("expected client factory error")
	}

	// probeModel rejects control characters in host URL.
	if _, _, err := probeModel(nilCtx, http.DefaultClient, "http://example.invalid/\x7f", "dummy-key-r132", "model"); err == nil {
		t.Fatalf("expected request error for bad host URL")
	}

	// Concurrent getClient cache race check.
	var factoryCalls atomic.Int64
	anRace := NewGeminiAnalyzer("dummy-race-r132", "")
	anRace.clientFactory = func(fCtx context.Context, target aiclient.Target, _ ...genai.HTTPOptions) (*genai.Client, error) {
		factoryCalls.Add(1)
		time.Sleep(5 * time.Millisecond)
		return genai.NewClient(fCtx, &genai.ClientConfig{
			Backend: genai.BackendGeminiAPI,
			APIKey:  target.APIKey,
			HTTPOptions: genai.HTTPOptions{
				BaseURL:    decisionSrv.URL,
				APIVersion: "v1beta",
			},
		})
	}
	target := aiclient.ForAPIKey("dummy-race-r132")
	var wg sync.WaitGroup
	clients := make([]*genai.Client, 8)
	for i := range clients {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			c, err := anRace.getClient(target, "v1beta")
			if err != nil {
				t.Errorf("getClient[%d]: %v", idx, err)
				return
			}
			clients[idx] = c
		}(i)
	}
	wg.Wait()
	for i := 1; i < len(clients); i++ {
		if clients[i] != clients[0] {
			t.Fatalf("expected shared cached vision client")
		}
	}

	// RunBatchExtraction: workers > limit and mid-batch cancel under -race.
	ctx, cancel := context.WithCancel(context.Background())
	var started atomic.Int32
	summary := RunBatchExtraction(ctx, []BatchItemRequest{
		{ID: "b1"},
		{ID: "b2"},
	}, func(_ context.Context, item BatchItemRequest) (string, error) {
		if started.Add(1) == 1 {
			cancel()
		}
		if item.ID == "b1" {
			return `{"items":[{"box_2d":[0,0,100,100],"title":"One"}]}`, nil
		}
		return `{"items":[{"box_2d":[0,0,100,100],"title":"Two"}]}`, nil
	}, BatchOptions{
		MaxWorkers: 8,
	})
	if len(summary.Results) != 2 {
		t.Fatalf("expected 2 batch results, got %d", len(summary.Results))
	}
}

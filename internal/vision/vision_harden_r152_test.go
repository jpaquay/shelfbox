package vision

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/aiclient"
	"github.com/jpaquay/shelfbox/internal/config"
	"google.golang.org/genai"
	"google.golang.org/genai/interactions/models/interactions"
)

func makeTestPNGR152(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: uint8((x * 3) % 256), G: uint8((y * 5) % 256), B: 180, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func makeTestJPEGR152(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: uint8((x * 9) % 256), G: uint8((y * 4) % 256), B: 120, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}

func TestVisionBatchContextCanceledInWorkerPoolR152(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	var calls atomic.Int32

	items := make([]BatchItemRequest, 8)
	for i := range items {
		items[i] = BatchItemRequest{ID: "item-r152-" + string(rune('a'+i))}
	}

	var once sync.Once
	summary := RunBatchExtraction(ctx, items, func(callCtx context.Context, _ BatchItemRequest) (string, error) {
		n := calls.Add(1)
		if n <= 2 {
			entered <- struct{}{}
			// Wait until both workers are busy so the remaining 6 items sit waiting on sem/ctx.Done.
			once.Do(func() {
				go func() {
					<-entered
					<-entered
					time.Sleep(15 * time.Millisecond)
					cancel()
					time.Sleep(10 * time.Millisecond)
					close(release)
				}()
			})
			<-release
			return `{"items":[{"title":"Book One","author":"Author A","box_2d":[10,10,200,200],"confidence":"high"}]}`, nil
		}
		return "", callCtx.Err()
	}, BatchOptions{MaxWorkers: 2, MaxAttempts: 1})

	if summary.TotalItems != len(items) {
		t.Fatalf("expected %d total items, got %d", len(items), summary.TotalItems)
	}
	if summary.FailedItems == 0 {
		t.Fatal("expected at least one canceled item in batch")
	}
	if summary.SucceededItems+summary.FailedItems != summary.TotalItems {
		t.Fatalf("count mismatch: ok=%d fail=%d total=%d", summary.SucceededItems, summary.FailedItems, summary.TotalItems)
	}
	if summary.AcceptedCount+summary.NeedsReviewCount != len(summary.Deduplicated) {
		t.Fatalf("routed count mismatch: accepted=%d review=%d dedup=%d",
			summary.AcceptedCount, summary.NeedsReviewCount, len(summary.Deduplicated))
	}
}

func TestVisionAnalyzeDetailedPass1TiledAndCancelEdgesR152(t *testing.T) {
	pngBytes := makeTestPNGR152(t, 640, 480)

	// Offline mock server returning HTTP 503 so Pass 0 decision triage fails transiently
	// without ever reaching the real Gemini API endpoint.
	triageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"code":503,"message":"transient mock failure","status":"UNAVAILABLE"}}`))
	}))
	t.Cleanup(triageSrv.Close)

	mockFactory := func(ctx context.Context, _ aiclient.Target, opts ...genai.HTTPOptions) (*genai.Client, error) {
		cfg := &genai.ClientConfig{
			APIKey:  "dummy-vision-key-r152",
			Backend: genai.BackendGeminiAPI,
			HTTPOptions: genai.HTTPOptions{
				BaseURL: triageSrv.URL,
			},
		}
		if len(opts) > 0 {
			cfg.HTTPOptions.APIVersion = opts[0].APIVersion
		}
		return genai.NewClient(ctx, cfg)
	}

	// Case 1: Triage fails (transient), Pass 1 layout returns bands, Pass 2 tiled runs cleanly.
	var sawLayout, sawTile atomic.Int32
	g := NewGeminiAnalyzer("dummy-vision-key-r152", config.ModelGemini4Hydrogen)
	g.clientFactory = mockFactory
	g.TileMaxRetries = 0
	g.TileWorkers = 0 // hits workers < 1 guard in runTiledAnalysis
	g.runVisionFunc = func(ctx context.Context, prompt string, schema map[string]any, _ []byte, _, _, _ string, _ interactions.MediaResolution, _ interactions.ThinkingLevel, _ int) (string, error) {
		sawLayout.Add(1)
		return `{"shelves":[{"box_2d":[50,10,450,990],"estimated_books":20,"visibility":"full"}]}`, nil
	}
	g.runTileFunc = func(ctx context.Context, _ string, _ []byte, _, _ string) (string, error) {
		sawTile.Add(1)
		return `{"items":[{"title":"Tile Book","box_2d":[100,100,800,300],"confidence":"high"}]}`, nil
	}
	res, err := g.analyzeDetailed(context.Background(), pngBytes, "image/png", "", "", config.ScanModeFullShelf, nil)
	if err != nil {
		t.Fatalf("analyzeDetailed tiled failed: %v", err)
	}
	if sawLayout.Load() == 0 || sawTile.Load() == 0 || res.TileCount == 0 {
		t.Fatalf("expected layout+tile execution, layout=%d tile=%d tileCount=%d", sawLayout.Load(), sawTile.Load(), res.TileCount)
	}

	// Case 2: Pass 1 returns empty bands -> falls back to analyzeSinglePass.
	gFallback := NewGeminiAnalyzer("dummy-vision-key-r152", config.ModelGemini4Hydrogen)
	gFallback.clientFactory = mockFactory
	gFallback.TileMaxRetries = 0
	var singlePassCalls atomic.Int32
	gFallback.runVisionFunc = func(ctx context.Context, _ string, _ map[string]any, _ []byte, _, _, _ string, _ interactions.MediaResolution, _ interactions.ThinkingLevel, _ int) (string, error) {
		if singlePassCalls.Add(1) == 1 {
			return `{"shelves":[]}`, nil
		}
		return `{"items":[{"title":"Fallback Single Book","box_2d":[50,50,400,200],"confidence":"high"}]}`, nil
	}
	resFB, err := gFallback.analyzeDetailed(context.Background(), pngBytes, "image/png", "", "", config.ScanModeFullShelf, nil)
	if err != nil {
		t.Fatalf("analyzeDetailed fallback failed: %v", err)
	}
	if len(resFB.Books) != 1 || resFB.Books[0].Title != "Fallback Single Book" {
		t.Fatalf("unexpected fallback books: %+v", resFB.Books)
	}

	// Case 3: Canceled context during triage returns context.Canceled immediately.
	ctxCanceled, cancel := context.WithCancel(context.Background())
	cancel()
	gCancel := NewGeminiAnalyzer("dummy-vision-key-r152", config.ModelGemini4Hydrogen)
	gCancel.clientFactory = mockFactory
	if _, err := gCancel.analyzeDetailed(ctxCanceled, pngBytes, "image/png", "", "", config.ScanModeFullShelf, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	// Case 4: Un-decodable image bytes fall through to analyzeSinglePass and surface its error.
	gBadImg := NewGeminiAnalyzer("dummy-vision-key-r152", config.ModelGemini4Hydrogen)
	gBadImg.clientFactory = mockFactory
	sentinel := errors.New("single pass error r152")
	gBadImg.runVisionFunc = func(context.Context, string, map[string]any, []byte, string, string, string, interactions.MediaResolution, interactions.ThinkingLevel, int) (string, error) {
		return "", sentinel
	}
	if _, err := gBadImg.analyzeDetailed(context.Background(), []byte("not-an-image"), "image/jpeg", "", "", config.ScanModeFullShelf, nil); !errors.Is(err, sentinel) {
		t.Fatalf("expected single pass error %v, got %v", sentinel, err)
	}

	// Case 5: Direct runTiledAnalysis with empty tiles falls back cleanly to analyzeSinglePass.
	img, _, err := image.Decode(bytes.NewReader(pngBytes))
	if err != nil {
		t.Fatalf("image.Decode: %v", err)
	}
	gEmptyTiles := NewGeminiAnalyzer("dummy-vision-key-r152", config.ModelGemini4Hydrogen)
	gEmptyTiles.runVisionFunc = func(context.Context, string, map[string]any, []byte, string, string, string, interactions.MediaResolution, interactions.ThinkingLevel, int) (string, error) {
		return `{"items":[{"title":"Empty Tiles Fallback","box_2d":[10,10,100,100],"confidence":"high"}]}`, nil
	}
	resET, err := gEmptyTiles.runTiledAnalysis(context.Background(), img, nil, nil, pngBytes, "image/png", "", config.ModelGemini4Hydrogen, config.ScanModeFullShelf, interactions.MediaResolutionMedium, nil)
	if err != nil || len(resET.Books) != 1 {
		t.Fatalf("expected empty tiles fallback success, got %+v err=%v", resET, err)
	}
}

func TestVisionStrictParseEmptyResponsesAndGeometryEdgesR152(t *testing.T) {
	// Malformed items array triggers json.Unmarshal error branch.
	if _, err := ParseVisionResponseStrict(`{"items":[{"title":"x"},]}`); err == nil {
		t.Fatal("expected error for malformed items array")
	}

	// Empty-response handling for Interactions and Decisions against mock HTTP server.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)

	g := NewGeminiAnalyzer("dummy-vision-key-r152", config.ModelGemini4Hydrogen)
	g.clientFactory = func(ctx context.Context, target aiclient.Target, opts ...genai.HTTPOptions) (*genai.Client, error) {
		cfg := &genai.ClientConfig{
			APIKey:  "dummy-vision-key-r152",
			Backend: genai.BackendGeminiAPI,
			HTTPOptions: genai.HTTPOptions{
				BaseURL: srv.URL,
			},
		}
		if len(opts) > 0 {
			cfg.HTTPOptions.APIVersion = opts[0].APIVersion
		}
		return genai.NewClient(ctx, cfg)
	}

	if _, err := g.runVisionInteractionWithConfig(context.Background(), "prompt", shelfSchema, []byte("img"), "image/jpeg", "", config.ModelGemini4Hydrogen, interactions.MediaResolutionLow, interactions.ThinkingLevelMinimal, 128); err == nil {
		t.Fatal("expected error for empty interaction response")
	}

	// IdentifySingleItem surfaces error when runVisionFunc returns no items.
	gNoItem := NewGeminiAnalyzer("dummy-vision-key-r152", config.ModelGemini4Hydrogen)
	gNoItem.runVisionFunc = func(context.Context, string, map[string]any, []byte, string, string, string, interactions.MediaResolution, interactions.ThinkingLevel, int) (string, error) {
		return `{"items":[]}`, nil
	}
	if _, err := gNoItem.IdentifySingleItem(context.Background(), []byte("img"), "image/jpeg", "", ""); err == nil {
		t.Fatal("expected error when no book detected")
	}

	// resolveTarget returns error when analyzer is unconfigured and no API key passed.
	gUnconf := NewGeminiAnalyzer("", "")
	if _, err := gUnconf.resolveTarget(""); err == nil {
		t.Fatal("expected resolveTarget error for unconfigured analyzer")
	}

	// recoverTruncatedItems rejects text without array start.
	if items, ok := recoverTruncatedItems(`{"other":"value"}`); ok || len(items) != 0 {
		t.Fatalf("expected recoverTruncatedItems false, got ok=%v len=%d", ok, len(items))
	}

	// Degenerate geometry helpers return 0 cleanly.
	if got := boxIoU([4]int{10, 10, 10, 10}, [4]int{10, 10, 10, 10}); got != 0 {
		t.Fatalf("expected boxIoU 0, got %v", got)
	}
	if got := verticalOverlapRatio(10, 10, 10, 20); got != 0 {
		t.Fatalf("expected verticalOverlapRatio 0, got %v", got)
	}
	if got := horizOverlapRatio([4]int{0, 10, 10, 10}, [4]int{0, 10, 10, 20}); got != 0 {
		t.Fatalf("expected horizOverlapRatio 0, got %v", got)
	}
	if got := tokenOverlapRatio("", ""); got != 0 {
		t.Fatalf("expected tokenOverlapRatio 0, got %v", got)
	}
}

func TestVisionTileCropEXIFAndPlanEdgesR152(t *testing.T) {
	// readJPEGEXIFOrientation handles fill bytes + truncated APP1 length safely.
	truncatedAPP1 := []byte{0xFF, 0xD8, 0xFF, 0xFF, 0xE1, 0x00}
	if got := readJPEGEXIFOrientation(truncatedAPP1); got != 1 {
		t.Fatalf("expected default orientation 1 for truncated APP1, got %d", got)
	}
	withStandalone := []byte{0xFF, 0xD8, 0xFF, 0x01, 0xFF, 0xD0, 0xFF, 0xD9}
	if got := readJPEGEXIFOrientation(withStandalone); got != 1 {
		t.Fatalf("expected default orientation 1 with standalone markers, got %d", got)
	}

	// Valid JPEG header with EXIF orientation 6 encoded in TIFF IFD0.
	var tiff bytes.Buffer
	tiff.WriteString("II")
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(42))
	_ = binary.Write(&tiff, binary.LittleEndian, uint32(8))
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(1))
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(0x0112))
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(3))
	_ = binary.Write(&tiff, binary.LittleEndian, uint32(1))
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(6))
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(0))
	_ = binary.Write(&tiff, binary.LittleEndian, uint32(0))
	exifPayload := append([]byte("Exif\x00\x00"), tiff.Bytes()...)
	var app1 bytes.Buffer
	app1.Write([]byte{0xFF, 0xE1})
	_ = binary.Write(&app1, binary.BigEndian, uint16(len(exifPayload)+2))
	app1.Write(exifPayload)
	rawJPEG := makeTestJPEGR152(t, 40, 30)
	orientedJPEG := append(append([]byte{0xFF, 0xD8}, app1.Bytes()...), rawJPEG[2:]...)
	if got := readJPEGEXIFOrientation(orientedJPEG); got != 6 {
		t.Fatalf("expected orientation 6, got %d", got)
	}

	// Truncated JPEG with valid dimensions hits image.Decode error path in decodeAndOrientImage.
	if _, _, _, err := decodeAndOrientImage(rawJPEG[:len(rawJPEG)/2]); err == nil {
		t.Fatal("expected decode error for truncated JPEG body")
	}

	// encodeJPEGNormalizedCrop clamps bounds and rejects degenerate boxes.
	src := image.NewRGBA(image.Rect(0, 0, 200, 100))
	if _, err := encodeJPEGNormalizedCrop(src, [4]int{500, 500, 500, 500}, 0); err == nil {
		t.Fatal("expected error for degenerate crop box")
	}
	cropBytes, err := encodeJPEGNormalizedCrop(src, [4]int{-20, -20, 1050, 1050}, 600)
	if err != nil || len(cropBytes) == 0 {
		t.Fatalf("expected clamped crop JPEG, got len=%d err=%v", len(cropBytes), err)
	}

	// planTilesWithLimits keeps tile count capped and covers band edges.
	bands := []shelfBand{{Box2D: [4]int{0, 0, 500, 1000}, EstimatedBooks: 60, Visibility: "full"}}
	tiles := planTilesWithLimits(bands, 3000, 6, 4)
	if len(tiles) == 0 || len(tiles) > 4 {
		t.Fatalf("expected 1..4 tiles, got %d", len(tiles))
	}
	if tiles[0].Box2D[1] != 0 || tiles[len(tiles)-1].Box2D[3] != 1000 {
		t.Fatalf("expected tiles to cover [0..1000], got first=%v last=%v", tiles[0].Box2D, tiles[len(tiles)-1].Box2D)
	}

	// Concurrent computeRetryDelay calls under -race verify bounds and non-negative jitter.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(attempt int) {
			defer wg.Done()
			d := computeRetryDelay(errors.New("HTTP 429 Retry-After: 0"), attempt, 10*time.Millisecond)
			if d < 0 || math.IsNaN(float64(d)) {
				t.Errorf("invalid retry delay %v for attempt %d", d, attempt)
			}
		}(i)
	}
	wg.Wait()
}

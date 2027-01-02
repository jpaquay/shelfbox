package vision

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/aiclient"
	"github.com/jpaquay/shelfbox/internal/config"
	"google.golang.org/genai"
	"google.golang.org/genai/interactions/models/apierrors"
	"google.golang.org/genai/interactions/models/interactions"
)

func makePNGR141(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: uint8((x + 11) % 256), G: uint8((y + 29) % 256), B: 90, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func newDirectSingleDecisionServerR141(t *testing.T, glare float64) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		resp := map[string]any{
			"answers": map[string]any{
				"contains_books": map[string]any{
					"type":       "noul",
					"noul":       0.99,
					"confidence": 0.99,
				},
				"shot_type": map[string]any{
					"type":       "choice",
					"choice":     "single_item",
					"confidence": 0.95,
				},
				"spine_density": map[string]any{
					"type":       "score",
					"score":      0.1,
					"confidence": 0.95,
				},
				"recommended_horizontal_tiles": map[string]any{
					"type":       "choice",
					"choice":     "1",
					"confidence": 0.95,
				},
				"has_foliage": map[string]any{
					"type":       "noul",
					"noul":       0.05,
					"confidence": 0.95,
				},
				"has_glare": map[string]any{
					"type":       "noul",
					"noul":       glare,
					"confidence": 0.95,
				},
				"has_narrow_spines": map[string]any{
					"type":       "noul",
					"noul":       0.05,
					"confidence": 0.95,
				},
				"has_non_book_clutter": map[string]any{
					"type":       "noul",
					"noul":       0.05,
					"confidence": 0.95,
				},
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
}

func TestVisionDirectSingleVertexAndEscalationR141(t *testing.T) {
	pngBytes := makePNGR141(t, 200, 140)
	decSrv := newDirectSingleDecisionServerR141(t, 0.05)
	defer decSrv.Close()
	decGlareSrv := newDirectSingleDecisionServerR141(t, 0.85)
	defer decGlareSrv.Close()

	makeFactory := func(srv *httptest.Server) func(context.Context, aiclient.Target, ...genai.HTTPOptions) (*genai.Client, error) {
		return func(_ context.Context, _ aiclient.Target, _ ...genai.HTTPOptions) (*genai.Client, error) {
			return genai.NewClient(context.Background(), &genai.ClientConfig{
				APIKey:  "dummy-vision-key",
				Backend: genai.BackendGeminiAPI,
				HTTPOptions: genai.HTTPOptions{
					BaseURL: srv.URL,
				},
				HTTPClient: srv.Client(),
			})
		}
	}

	// Case 1: Vertex target remaps Helium reader model to Hydrogen on directSingle route.
	var seenModel string
	gVertex := &GeminiAnalyzer{
		DefaultModel:  config.ModelGemini4Helium,
		ServerTarget:  aiclient.ForVertex("test-proj", "us-central1"),
		clientFactory: makeFactory(decGlareSrv),
		runVisionFunc: func(_ context.Context, _ string, _ map[string]any, _ []byte, _, _, model string, _ interactions.MediaResolution, _ interactions.ThinkingLevel, _ int) (string, error) {
			seenModel = model
			return `{"items":[{"title":"Vertex Direct Book","confidence":"high","box_2d":[0,0,500,500]}]}`, nil
		},
	}
	resV, err := gVertex.AnalyzeBookshelfWithProgress(context.Background(), pngBytes, "image/png", "", config.ModelGemini4Helium, ScanModeSingleShelf, nil)
	if err != nil {
		t.Fatalf("vertex directSingle failed: %v", err)
	}
	if resV == nil || len(resV.Books) != 1 || seenModel == "" {
		t.Fatalf("expected directSingle Vertex book, got model=%q res=%+v", seenModel, resV)
	}
	if config.DefaultVisionModel == config.ModelGemini4Helium && seenModel != config.ModelGemini4Hydrogen {
		t.Fatalf("expected Hydrogen remap for Helium default, got %q", seenModel)
	}

	// Case 2: directSingle escalates and succeeds -> sets route single_item_escalated.
	var seqEsc atomic.Int32
	gEsc := &GeminiAnalyzer{
		DefaultAPIKey: "dummy-vision-key",
		DefaultModel:  config.ModelGemini35FlashLite,
		clientFactory: makeFactory(decSrv),
		runVisionFunc: func(_ context.Context, _ string, _ map[string]any, _ []byte, _, _, _ string, _ interactions.MediaResolution, _ interactions.ThinkingLevel, _ int) (string, error) {
			if seqEsc.Add(1) == 1 {
				return "", errors.New("transient primary failure")
			}
			return `{"items":[{"title":"Escalated Cover","confidence":"high","box_2d":[0,0,500,500]}]}`, nil
		},
	}
	resEsc, err := gEsc.AnalyzeBookshelfWithProgress(context.Background(), pngBytes, "image/png", "", "", ScanModeSingleShelf, nil)
	if err != nil || resEsc == nil || len(resEsc.Books) != 1 {
		t.Fatalf("expected escalated directSingle success, got res=%+v err=%v", resEsc, err)
	}
	if resEsc.Triage == nil || resEsc.Triage.Route != "single_item_escalated" {
		t.Fatalf("expected triage route single_item_escalated, got %+v", resEsc.Triage)
	}

	// Case 3: directSingle escalation hits non-retryable 401 auth error -> returns immediately.
	var seqAuth atomic.Int32
	gAuth := &GeminiAnalyzer{
		DefaultAPIKey: "dummy-vision-key",
		DefaultModel:  config.ModelGemini35FlashLite,
		clientFactory: makeFactory(decSrv),
		runVisionFunc: func(_ context.Context, _ string, _ map[string]any, _ []byte, _, _, _ string, _ interactions.MediaResolution, _ interactions.ThinkingLevel, _ int) (string, error) {
			if seqAuth.Add(1) == 1 {
				return "", errors.New("primary unusable")
			}
			return "", &apierrors.APIError{StatusCode: http.StatusUnauthorized, Message: "unauthorized"}
		},
	}
	if _, err := gAuth.AnalyzeBookshelfWithProgress(context.Background(), pngBytes, "image/png", "", "", ScanModeSingleShelf, nil); err == nil {
		t.Fatalf("expected auth error on directSingle escalation")
	}

	// Case 4: directSingle both passes fail with non-auth errors -> falls through to layout_fallback.
	var seqFall atomic.Int32
	gFall := &GeminiAnalyzer{
		DefaultAPIKey: "dummy-vision-key",
		DefaultModel:  config.ModelGemini35FlashLite,
		clientFactory: makeFactory(decSrv),
		runVisionFunc: func(_ context.Context, _ string, _ map[string]any, _ []byte, _, _, _ string, _ interactions.MediaResolution, _ interactions.ThinkingLevel, _ int) (string, error) {
			switch seqFall.Add(1) {
			case 1, 2:
				return "", errors.New("single pass failed")
			case 3:
				return `{"bands":[]}`, nil
			default:
				return `{"items":[{"title":"Layout Fallback Book","confidence":"high","box_2d":[0,0,100,100]}]}`, nil
			}
		},
	}
	resFall, err := gFall.AnalyzeBookshelfWithProgress(context.Background(), pngBytes, "image/png", "", "", ScanModeSingleShelf, nil)
	if err != nil || resFall == nil || len(resFall.Books) != 1 || resFall.Books[0].Title != "Layout Fallback Book" {
		t.Fatalf("expected layout_fallback book, got res=%+v err=%v", resFall, err)
	}
}

func TestVisionLayoutErrorsAndSinglePassFallbacksR141(t *testing.T) {
	pngBytes := makePNGR141(t, 180, 120)

	// detectShelfBands returning 401 auth error aborts immediately.
	gLayoutAuth := &GeminiAnalyzer{
		DefaultAPIKey: "dummy-vision-key",
		DefaultModel:  config.ModelGemini35FlashLite,
		clientFactory: func(_ context.Context, _ aiclient.Target, _ ...genai.HTTPOptions) (*genai.Client, error) {
			return nil, errors.New("skip triage")
		},
		runVisionFunc: func(_ context.Context, _ string, _ map[string]any, _ []byte, _, _, _ string, _ interactions.MediaResolution, _ interactions.ThinkingLevel, _ int) (string, error) {
			return "", &apierrors.APIError{StatusCode: http.StatusForbidden, Message: "forbidden"}
		},
	}
	if _, err := gLayoutAuth.AnalyzeBookshelfWithProgress(context.Background(), pngBytes, "image/png", "", "", ScanModeSingleShelf, nil); err == nil {
		t.Fatalf("expected auth error when detectShelfBands returns 403")
	}

	// detectShelfBands canceling context returns context.Canceled.
	ctx, cancel := context.WithCancel(context.Background())
	gLayoutCancel := &GeminiAnalyzer{
		DefaultAPIKey: "dummy-vision-key",
		DefaultModel:  config.ModelGemini35FlashLite,
		clientFactory: func(_ context.Context, _ aiclient.Target, _ ...genai.HTTPOptions) (*genai.Client, error) {
			return nil, errors.New("skip triage")
		},
		runVisionFunc: func(_ context.Context, _ string, _ map[string]any, _ []byte, _, _, _ string, _ interactions.MediaResolution, _ interactions.ThinkingLevel, _ int) (string, error) {
			cancel()
			return "", context.Canceled
		},
	}
	if _, err := gLayoutCancel.AnalyzeBookshelfWithProgress(ctx, pngBytes, "image/png", "", "", ScanModeSingleShelf, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from detectShelfBands, got %v", err)
	}

	// Non-nil client returning empty HTTP response in runVisionInteractionWithConfig.
	emptySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`null`))
	}))
	defer emptySrv.Close()

	gEmpty := &GeminiAnalyzer{
		DefaultAPIKey: "dummy-vision-key",
		clientFactory: func(_ context.Context, _ aiclient.Target, _ ...genai.HTTPOptions) (*genai.Client, error) {
			return genai.NewClient(context.Background(), &genai.ClientConfig{
				APIKey:      "dummy-vision-key",
				Backend:     genai.BackendGeminiAPI,
				HTTPOptions: genai.HTTPOptions{BaseURL: emptySrv.URL},
				HTTPClient:  emptySrv.Client(),
			})
		},
	}
	if _, err := gEmpty.runVisionInteractionWithConfig(context.Background(), "prompt", nil, pngBytes, "image/png", "", config.ModelGemini35FlashLite, interactions.MediaResolutionLow, interactions.ThinkingLevelMinimal, 64); err == nil || !strings.Contains(err.Error(), "empty response") {
		t.Fatalf("expected empty response error, got %v", err)
	}

	// Non-nil client returning completed interaction with blank text returns status-annotated error.
	blankSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"v-1","status":"completed","outputs":[{"type":"text","text":"   "}]}`))
	}))
	defer blankSrv.Close()

	gBlank := &GeminiAnalyzer{
		DefaultAPIKey: "dummy-vision-key",
		clientFactory: func(_ context.Context, _ aiclient.Target, _ ...genai.HTTPOptions) (*genai.Client, error) {
			return genai.NewClient(context.Background(), &genai.ClientConfig{
				APIKey:      "dummy-vision-key",
				Backend:     genai.BackendGeminiAPI,
				HTTPOptions: genai.HTTPOptions{BaseURL: blankSrv.URL},
				HTTPClient:  blankSrv.Client(),
			})
		},
	}
	if _, err := gBlank.runVisionInteractionWithConfig(context.Background(), "prompt", nil, pngBytes, "image/png", "", config.ModelGemini35FlashLite, interactions.MediaResolutionLow, interactions.ThinkingLevelMinimal, 64); err == nil || !strings.Contains(err.Error(), "empty response") {
		t.Fatalf("expected blank output text error, got %v", err)
	}

	// runTiledAnalysis returns firstErr when all tiles fail with non-auth errors.
	img := image.NewRGBA(image.Rect(0, 0, 120, 80))
	gAllFail := &GeminiAnalyzer{
		DefaultAPIKey:      "dummy-vision-key",
		TileMaxRetries:     0,
		TileRetryBaseDelay: time.Millisecond,
		TileWorkers:        2,
		runTileWithResFunc: func(_ context.Context, _ string, _ []byte, _, _ string, _ interactions.MediaResolution) (string, error) {
			return "", errors.New("tile upstream boom")
		},
	}
	tiles := []tilePlan{
		{Index: 0, Box2D: [4]int{0, 0, 500, 500}},
		{Index: 1, Box2D: [4]int{0, 500, 500, 1000}},
	}
	if _, err := gAllFail.runTiledAnalysis(context.Background(), img, tiles, nil, pngBytes, "image/png", "", config.ModelGemini35FlashLite, ScanModeSingleShelf, interactions.MediaResolutionLow, nil); err == nil || !strings.Contains(err.Error(), "tile upstream boom") {
		t.Fatalf("expected tile error when all tiles fail, got %v", err)
	}

	// runTiledAnalysis with pre-canceled context fails cleanly under -race.
	canceledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	if _, err := gAllFail.runTiledAnalysis(canceledCtx, img, tiles, nil, pngBytes, "image/png", "", config.ModelGemini35FlashLite, ScanModeSingleShelf, interactions.MediaResolutionLow, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from runTiledAnalysis, got %v", err)
	}

	// executeTileWithRetry propagates SleepFunc non-context error immediately.
	customSleepErr := errors.New("sleep aborted")
	gSleepErr := &GeminiAnalyzer{
		DefaultAPIKey:      "dummy-vision-key",
		TileMaxRetries:     2,
		TileRetryBaseDelay: 5 * time.Millisecond,
		SleepFunc: func(_ context.Context, _ time.Duration) error {
			return customSleepErr
		},
		runTileWithResFunc: func(_ context.Context, _ string, _ []byte, _, _ string, _ interactions.MediaResolution) (string, error) {
			return "", &apierrors.APIError{StatusCode: http.StatusTooManyRequests, Message: "rate limited"}
		},
	}
	if _, retries, err := gSleepErr.executeTileWithRetry(context.Background(), "p", pngBytes, "", config.ModelGemini35FlashLite, interactions.MediaResolutionLow, nil); !errors.Is(err, customSleepErr) || retries != 1 {
		t.Fatalf("expected sleep aborted after 1 retry, got retries=%d err=%v", retries, err)
	}
}

func TestVisionCropEXIFAndScaleEdgesR141(t *testing.T) {
	// encodeJPEGNormalizedCrop clamps out-of-range boxes and caps upscale on tall narrow strips.
	tall := image.NewRGBA(image.Rect(0, 0, 40, 2200))
	if _, err := encodeJPEGNormalizedCrop(tall, [4]int{-100, -100, 1200, 1200}, 5000); err != nil {
		t.Fatalf("expected clamped crop with height/pixel upscale cap to succeed, got %v", err)
	}
	if _, err := encodeJPEGNormalizedCrop(tall, [4]int{0, 0, 1, 1}, 0); err == nil || !strings.Contains(err.Error(), "degenerate") {
		t.Fatalf("expected degenerate crop error, got %v", err)
	}

	// downscaleForPass01 guards nil image, non-positive maxSide, and already-small image.
	fallback := []byte("raw")
	if b, m := downscaleForPass01(nil, fallback, "image/png", 512); string(b) != "raw" || m != "image/png" {
		t.Fatalf("expected fallback for nil image")
	}
	if b, m := downscaleForPass01(tall, fallback, "image/png", 0); string(b) != "raw" || m != "image/png" {
		t.Fatalf("expected fallback for maxSide<=0")
	}
	small := image.NewRGBA(image.Rect(0, 0, 32, 32))
	if b, m := downscaleForPass01(small, fallback, "image/png", 128); string(b) != "raw" || m != "image/png" {
		t.Fatalf("expected fallback when image fits within maxSide")
	}
	if b, m := downscaleForPass01(tall, fallback, "image/png", 256); len(b) == 0 || m != "image/jpeg" {
		t.Fatalf("expected downscaled JPEG output, got len=%d mime=%q", len(b), m)
	}

	// readJPEGEXIFOrientation edge cases.
	if o := readJPEGEXIFOrientation([]byte{0xFF, 0xD8, 0x00, 0x00}); o != 1 {
		t.Fatalf("expected orientation 1 for non-0xFF marker, got %d", o)
	}
	if o := readJPEGEXIFOrientation([]byte{0xFF, 0xD8, 0xFF, 0xFF, 0xFF, 0xDA}); o != 1 {
		t.Fatalf("expected orientation 1 after fill bytes and SOS, got %d", o)
	}
	if o := readJPEGEXIFOrientation([]byte{0xFF, 0xD8, 0xFF, 0x01, 0xFF, 0xD9}); o != 1 {
		t.Fatalf("expected orientation 1 after standalone marker, got %d", o)
	}
	if o := readJPEGEXIFOrientation([]byte{0xFF, 0xD8, 0xFF, 0xE1, 0x00, 0x01}); o != 1 {
		t.Fatalf("expected orientation 1 for invalid segment length < 2, got %d", o)
	}
	// Valid Exif APP1 little-endian TIFF with Orientation tag (0x0112) = 6.
	var jpegBuf bytes.Buffer
	jpegBuf.Write([]byte{0xFF, 0xD8, 0xFF, 0xE1})
	tiff := make([]byte, 26)
	copy(tiff[0:2], "II")
	binary.LittleEndian.PutUint16(tiff[2:4], 42)
	binary.LittleEndian.PutUint32(tiff[4:8], 8)
	binary.LittleEndian.PutUint16(tiff[8:10], 1)
	binary.LittleEndian.PutUint16(tiff[10:12], 0x0112)
	binary.LittleEndian.PutUint16(tiff[12:14], 3)
	binary.LittleEndian.PutUint32(tiff[14:18], 1)
	binary.LittleEndian.PutUint16(tiff[18:20], 6)
	exifPayload := append([]byte("Exif\x00\x00"), tiff...)
	_ = binary.Write(&jpegBuf, binary.BigEndian, uint16(len(exifPayload)+2))
	jpegBuf.Write(exifPayload)
	jpegBuf.Write([]byte{0xFF, 0xD9})
	if o := readJPEGEXIFOrientation(jpegBuf.Bytes()); o != 6 {
		t.Fatalf("expected orientation 6 from valid EXIF APP1, got %d", o)
	}

	// decodeAndOrientImage returns error on corrupt bytes.
	if _, _, _, err := decodeAndOrientImage([]byte("not-an-image")); err == nil {
		t.Fatalf("expected error from decodeAndOrientImage on invalid bytes")
	}
}

func TestVisionBatchCapAndGeometryEdgesR141(t *testing.T) {
	// Zero-area and disjoint overlap ratios return 0.
	if got := boxIoU([4]int{10, 10, 10, 20}, [4]int{10, 10, 20, 20}); got != 0 {
		t.Fatalf("expected 0 boxIoU for degenerate box, got %v", got)
	}
	if got := verticalOverlapRatio(0, 100, 200, 300); got != 0 {
		t.Fatalf("expected 0 verticalOverlapRatio for disjoint boxes, got %v", got)
	}
	if got := horizOverlapRatio([4]int{0, 0, 100, 100}, [4]int{0, 200, 100, 300}); got != 0 {
		t.Fatalf("expected 0 horizOverlapRatio for disjoint boxes, got %v", got)
	}
	if got := tokenOverlapRatio("", "alpha beta"); got != 0 {
		t.Fatalf("expected 0 tokenOverlapRatio for empty input, got %v", got)
	}

	// RunBatchExtraction truncates partial overflow cleanly at maxBatchExtractionTotal under -race.
	items := make([]BatchItemRequest, 5)
	for i := range items {
		items[i] = BatchItemRequest{ID: fmt.Sprintf("cap-%d", i)}
	}
	var seq atomic.Int32
	summary := RunBatchExtraction(context.Background(), items, func(_ context.Context, req BatchItemRequest) (string, error) {
		n := seq.Add(1)
		books := make([]map[string]any, 500)
		for j := range books {
			books[j] = map[string]any{
				"title":      fmt.Sprintf("Book %s-%d-%d", req.ID, n, j),
				"confidence": "high",
				"box_2d":     []int{0, j % 900, 100, (j % 900) + 50},
			}
		}
		raw, err := json.Marshal(map[string]any{"items": books})
		return string(raw), err
	}, BatchOptions{
		MaxWorkers: 3,
	})
	if summary.SucceededItems != len(items) {
		t.Fatalf("expected %d succeeded items, got %d", len(items), summary.SucceededItems)
	}
	if len(summary.Deduplicated) > maxBatchExtractionTotal {
		t.Fatalf("expected deduplicated <= %d, got %d", maxBatchExtractionTotal, len(summary.Deduplicated))
	}
}

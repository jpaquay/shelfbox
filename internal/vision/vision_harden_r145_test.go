package vision

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	"google.golang.org/genai"
	"google.golang.org/genai/interactions/models/interactions"
)

func makePNGR145(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: uint8((x * 3) % 256), G: uint8((y * 5) % 256), B: 110, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func makeVisionClientFactoryR145(srv *httptest.Server) func(context.Context, aiclient.Target, ...genai.HTTPOptions) (*genai.Client, error) {
	return func(_ context.Context, _ aiclient.Target, _ ...genai.HTTPOptions) (*genai.Client, error) {
		return genai.NewClient(context.Background(), &genai.ClientConfig{
			APIKey:  "dummy-vision-key-r145",
			Backend: genai.BackendGeminiAPI,
			HTTPOptions: genai.HTTPOptions{
				BaseURL: srv.URL,
			},
			HTTPClient: srv.Client(),
		})
	}
}

func makeVisionDecisionSingleServerR145(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		resp := map[string]any{
			"answers": map[string]any{
				"contains_book":   map[string]any{"type": "noul", "noul": 0.99, "confidence": 0.99},
				"shot_subject":    map[string]any{"type": "choice", "choice": "front_cover", "confidence": 0.95},
				"text_legibility": map[string]any{"type": "choice", "choice": "clear_large", "confidence": 0.95},
				"has_glare":       map[string]any{"type": "noul", "noul": 0.05, "confidence": 0.95},
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
}

func TestVisionBatchCancelWhileWaitingAndTotalCapR145(t *testing.T) {
	// Cancel ctx while items 1..3 wait on semaphore (workers=1).
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	items := []BatchItemRequest{
		{ID: "item-0"},
		{ID: "item-1"},
		{ID: "item-2"},
		{ID: "item-3"},
	}
	summary := RunBatchExtraction(ctx, items, func(c context.Context, req BatchItemRequest) (string, error) {
		if req.ID == "item-0" {
			close(started)
			cancel()
			return "", c.Err()
		}
		return fmt.Sprintf(`{"items":[{"title":%q,"confidence":"high","box_2d":[0,0,500,500]}]}`, req.ID), nil
	}, BatchOptions{MaxWorkers: 1, MaxAttempts: 1})
	<-started
	if summary.FailedItems < 1 || summary.Results[0].Err == nil {
		t.Fatalf("expected canceled failure on item-0, got summary=%+v", summary)
	}

	// Cumulative books exceeding maxBatchExtractionTotal get trimmed cleanly.
	bigItems := []BatchItemRequest{
		{ID: "batch-a"},
		{ID: "batch-b"},
		{ID: "batch-c"},
		{ID: "batch-d"},
		{ID: "batch-e"},
	}
	capSummary := RunBatchExtraction(context.Background(), bigItems, func(_ context.Context, req BatchItemRequest) (string, error) {
		var sb strings.Builder
		sb.WriteString(`{"items":[`)
		for i := 0; i < 500; i++ {
			if i > 0 {
				sb.WriteByte(',')
			}
			fmt.Fprintf(&sb, `{"title":"%s-book-%d","authors":"Author","confidence":"high","box_2d":[0,0,100,100]}`, req.ID, i)
		}
		sb.WriteString(`]}`)
		return sb.String(), nil
	}, BatchOptions{MaxWorkers: 2, MaxAttempts: 1})
	if capSummary.SucceededItems != 5 {
		t.Fatalf("expected all 5 items to succeed, got %d (failed=%d)", capSummary.SucceededItems, capSummary.FailedItems)
	}
	if len(capSummary.Deduplicated) > maxBatchExtractionTotal {
		t.Fatalf("expected deduplicated <= %d, got %d", maxBatchExtractionTotal, len(capSummary.Deduplicated))
	}
}

func TestVisionStrictParseDedupAndGeometryEdgesR145(t *testing.T) {
	// Non-array "items" fails strict parse with clear error.
	if _, err := parseVisionResponseStrict(`{"items":{"title":"not-a-list"}}`, true); err == nil || !strings.Contains(err.Error(), `must be a json array`) {
		t.Fatalf("expected non-array items error, got %v", err)
	}

	// SameBookMetadata matches when full titles differ in Jaccard (< 0.80) but stripped titles match.
	a := DetectedBook{
		Title:        "Horizon Chronicles - Blue Gate",
		SeriesName:   "Horizon Chronicles",
		VolumeNumber: "5",
	}
	b := DetectedBook{
		Title:        "Blue Gate",
		VolumeNumber: "5",
	}
	if !SameBookMetadata(a, b) {
		t.Fatalf("expected SameBookMetadata true when stripped titles match")
	}

	// tokenOverlapRatio with short/stop-word-only inputs returns 0.
	if got := tokenOverlapRatio("a of to", "in on at"); got != 0 {
		t.Fatalf("expected 0 for stopword-only overlap, got %v", got)
	}

	// Degenerate zero-size boxes return 0 across all overlap helpers.
	if got := boxIoU([4]int{50, 50, 50, 50}, [4]int{50, 50, 50, 50}); got != 0 {
		t.Fatalf("expected 0 boxIoU for zero-area boxes, got %v", got)
	}
	if got := verticalOverlapRatio(10, 10, 10, 10); got != 0 {
		t.Fatalf("expected 0 verticalOverlapRatio for zero-height boxes, got %v", got)
	}
	if got := horizOverlapRatio([4]int{0, 10, 100, 10}, [4]int{0, 10, 100, 10}); got != 0 {
		t.Fatalf("expected 0 horizOverlapRatio for zero-width boxes, got %v", got)
	}

	// recoverTruncatedItems rejects non-array text cleanly.
	if items, ok := recoverTruncatedItems("plain non-json text"); ok || len(items) != 0 {
		t.Fatalf("expected false for non-json text, got ok=%v items=%v", ok, items)
	}
}

func TestVisionEmptyResponsesAuthNoEscalateAndTileEdgesR145(t *testing.T) {
	pngBytes := makePNGR145(t, 64, 64)

	// Server returning JSON null for both decisions and interactions.
	nullSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("null"))
	}))
	defer nullSrv.Close()

	gNull := &GeminiAnalyzer{
		DefaultAPIKey: "dummy-vision-key-r145",
		clientFactory: makeVisionClientFactoryR145(nullSrv),
	}
	if triage, err := gNull.TriageImage(context.Background(), pngBytes, "image/png", "dummy-vision-key-r145"); err == nil && triage == nil {
		t.Fatalf("expected non-nil triage or error from TriageImage on JSON null")
	}
	if triage, err := gNull.TriageSingleItem(context.Background(), pngBytes, "image/png", "dummy-vision-key-r145"); err == nil && triage == nil {
		t.Fatalf("expected non-nil triage or error from TriageSingleItem on JSON null")
	}
	if _, err := gNull.runVisionInteractionWithConfig(
		context.Background(),
		"prompt",
		nil,
		pngBytes,
		"image/png",
		"dummy-vision-key-r145",
		"gemini-2.5-flash",
		interactions.MediaResolutionLow,
		interactions.ThinkingLevelMinimal,
		128,
	); err == nil {
		t.Fatalf("expected error from runVisionInteractionWithConfig on empty response")
	}

	// IdentifySingleItemDetailed does not escalate on non-retryable 401 auth error from reader pass.
	decSrv := makeVisionDecisionSingleServerR145(t)
	defer decSrv.Close()

	var visionCalls atomic.Int32
	gAuth := &GeminiAnalyzer{
		DefaultAPIKey: "dummy-vision-key-r145",
		clientFactory: makeVisionClientFactoryR145(decSrv),
		runVisionFunc: func(_ context.Context, _ string, _ map[string]any, _ []byte, _, _, _ string, _ interactions.MediaResolution, _ interactions.ThinkingLevel, _ int) (string, error) {
			visionCalls.Add(1)
			return "", &genai.APIError{Code: http.StatusUnauthorized, Message: "unauthorized", Status: "UNAUTHENTICATED"}
		},
	}
	if _, err := gAuth.IdentifySingleItem(context.Background(), pngBytes, "image/png", "dummy-vision-key-r145", ""); err == nil {
		t.Fatalf("expected auth error from IdentifySingleItem")
	}
	if got := visionCalls.Load(); got != 1 {
		t.Fatalf("expected no escalation on 401 auth error (1 call), got %d", got)
	}

	// AnalyzeBookshelfWithProgress handles nil ctx safely (triage 500 falls back to single-pass).
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer errSrv.Close()
	gValid := &GeminiAnalyzer{
		DefaultAPIKey: "dummy-vision-key-r145",
		clientFactory: makeVisionClientFactoryR145(errSrv),
		runVisionFunc: func(_ context.Context, _ string, _ map[string]any, _ []byte, _, _, _ string, _ interactions.MediaResolution, _ interactions.ThinkingLevel, _ int) (string, error) {
			return `{"items":[{"title":"Single Shelf Hit","confidence":"high","box_2d":[0,0,500,500]}]}`, nil
		},
	}
	var nilCtx context.Context
	res, err := gValid.AnalyzeBookshelfWithProgress(nilCtx, pngBytes, "image/png", "dummy-vision-key-r145", "", ScanModeSingleShelf, nil)
	if err != nil {
		t.Fatalf("AnalyzeBookshelfWithProgress(nilCtx) failed: %v", err)
	}
	if res == nil || len(res.Books) != 1 {
		t.Fatalf("expected 1 book result, got %+v", res)
	}

	// Concurrent AnalyzeBookshelfDetailed with missing API key fails cleanly under -race.
	gResolveErr := &GeminiAnalyzer{}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := gResolveErr.AnalyzeBookshelfDetailed(context.Background(), pngBytes, "image/png", "", "", ScanModeSingleShelf); err == nil {
				t.Errorf("expected missing key error")
			}
		}()
	}
	wg.Wait()
}

func TestVisionTilePlanCropAndEXIFTruncationEdgesR145(t *testing.T) {
	// planTilesWithLimits clamps estimated books and narrow shelves.
	bands := []shelfBand{{Box2D: [4]int{0, 0, 500, 1000}, EstimatedBooks: 0}}
	tiles := planTilesWithLimits(bands, 1200, 10, 8)
	if len(tiles) != 1 {
		t.Fatalf("expected 1 tile for zero estimated books, got %d", len(tiles))
	}

	// encodeJPEGNormalizedCrop clamps out-of-range boxes and caps upscale by maxCropUpscalePixels.
	large := image.NewRGBA(image.Rect(0, 0, 1000, 1000))
	for y := 0; y < 1000; y += 20 {
		for x := 0; x < 1000; x += 20 {
			large.SetRGBA(x, y, color.RGBA{R: 120, G: 80, B: 200, A: 255})
		}
	}
	out, err := encodeJPEGNormalizedCrop(large, [4]int{-50, -50, 1200, 1200}, 3000)
	if err != nil {
		t.Fatalf("encodeJPEGNormalizedCrop failed: %v", err)
	}
	if len(out) == 0 {
		t.Fatalf("expected non-empty JPEG output")
	}

	// readJPEGEXIFOrientation handles truncated trailing 0xFF and truncated length field.
	if o := readJPEGEXIFOrientation([]byte{0xFF, 0xD8, 0xFF, 0xFF, 0xFF, 0xFF}); o != 1 {
		t.Fatalf("expected orientation 1 for trailing 0xFF fill bytes, got %d", o)
	}
	if o := readJPEGEXIFOrientation([]byte{0xFF, 0xD8, 0xFF, 0xE1, 0x00}); o != 1 {
		t.Fatalf("expected orientation 1 for truncated segment length, got %d", o)
	}

	// runTiledAnalysis cancels cleanly when outer context cancels mid-flight.
	var entered atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	g := &GeminiAnalyzer{
		DefaultAPIKey: "dummy-vision-key-r145",
		runVisionFunc: func(c context.Context, _ string, _ map[string]any, _ []byte, _, _, _ string, _ interactions.MediaResolution, _ interactions.ThinkingLevel, _ int) (string, error) {
			if entered.Add(1) == 1 {
				cancel()
			}
			select {
			case <-c.Done():
				return "", c.Err()
			case <-time.After(100 * time.Millisecond):
				return "", errors.New("tile transient")
			}
		},
	}
	small := image.NewRGBA(image.Rect(0, 0, 200, 200))
	tileList := []tilePlan{
		{Box2D: [4]int{0, 0, 500, 1000}, Index: 0},
		{Box2D: [4]int{500, 0, 1000, 1000}, Index: 1},
	}
	_, err = g.runTiledAnalysis(ctx, small, tileList, nil, makePNGR145(t, 32, 32), "image/png", "dummy-vision-key-r145", "gemini-2.5-flash", ScanModeSingleShelf, interactions.MediaResolutionLow, nil)
	if err == nil {
		t.Fatalf("expected error when context canceled during tiled analysis")
	}
}

package vision

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/aiclient"
	"github.com/jpaquay/shelfbox/internal/config"
	"google.golang.org/genai"
	"google.golang.org/genai/interactions/models/apierrors"
	"google.golang.org/genai/interactions/models/decisions"
	"google.golang.org/genai/interactions/models/interactions"
)

func makePNGR137(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: uint8((x + 19) % 256), G: uint8((y + 37) % 256), B: 110, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func TestVisionDedupGeometryAndConfidenceEdgesR137(t *testing.T) {
	// Missing volume number on one side still matches when stripped-series title matches.
	if !SameBookMetadata(
		DetectedBook{SeriesName: "Star Chronicles", VolumeNumber: "3", Title: "Star Chronicles Iron Horizon"},
		DetectedBook{SeriesName: "Star Chronicles", VolumeNumber: "", Title: "Iron Horizon"},
	) {
		t.Fatalf("expected SameBookMetadata match with missing volume when stripped title matches")
	}
	// tokenOverlapRatio with stopwords/punctuation only returns 0.
	if r := tokenOverlapRatio("the and of !!!", "le la de ???"); r != 0 {
		t.Fatalf("expected 0 tokenOverlapRatio for non-significant tokens, got %v", r)
	}

	// boxIoU / verticalOverlapRatio / horizOverlapRatio degenerate bounds.
	if got := boxIoU([4]int{10, 10, 10, 50}, [4]int{0, 0, 100, 100}); got != 0 {
		t.Fatalf("expected 0 boxIoU for zero-height box, got %v", got)
	}
	if got := boxIoU([4]int{0, 0, 10, 10}, [4]int{50, 50, 60, 60}); got != 0 {
		t.Fatalf("expected 0 boxIoU for disjoint boxes, got %v", got)
	}
	if got := verticalOverlapRatio(10, 10, 0, 50); got != 0 {
		t.Fatalf("expected 0 verticalOverlapRatio for zero-height box, got %v", got)
	}
	if got := horizOverlapRatio([4]int{0, 20, 100, 20}, [4]int{0, 0, 100, 50}); got != 0 {
		t.Fatalf("expected 0 horizOverlapRatio for zero-width box, got %v", got)
	}

	// parseVisionResponseStrict edge cases.
	if _, err := parseVisionResponseStrict(`{"other":[]}`, false); err == nil {
		t.Fatalf("expected error for missing items array")
	}
	if _, err := parseVisionResponseStrict(`{"items":{}}`, false); err == nil {
		t.Fatalf("expected error for non-array items")
	}
	if _, err := parseVisionResponseStrict(`{"items":[`, false); err == nil {
		t.Fatalf("expected error for malformed items array")
	}
	var b strings.Builder
	b.WriteString(`{"items":[`)
	for i := 0; i < maxVisionItems+1; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`{"title":"Book"}`)
	}
	b.WriteString(`]}`)
	if _, err := parseVisionResponseStrict(b.String(), false); err == nil {
		t.Fatalf("expected error exceeding maxVisionItems")
	}

	// computeRetryDelay: Retry-After integer, negative, overflow, zero baseDelay.
	mkErr := func(ra string) error {
		return apierrors.NewAPIError("rl", 429, "", &http.Response{
			StatusCode: 429,
			Header:     http.Header{"Retry-After": []string{ra}},
		})
	}
	if d := computeRetryDelay(mkErr("2"), 0, 50*time.Millisecond); d != 2*time.Second {
		t.Fatalf("expected 2s retry-after delay, got %v", d)
	}
	if d := computeRetryDelay(mkErr("99999999999999999999999999"), 0, 50*time.Millisecond); d != maxTileRetryDelay {
		t.Fatalf("expected clamped maxTileRetryDelay on range overflow, got %v", d)
	}
	if d := computeRetryDelay(mkErr("-5"), 0, 0); d <= 0 || d > maxTileRetryDelay {
		t.Fatalf("expected safe positive delay for negative Retry-After and zero baseDelay, got %v", d)
	}
}

func TestVisionCropEXIFAndImageBoundsEdgesR137(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 200, 1200))
	if _, err := encodeJPEGNormalizedCrop(src, [4]int{0, 0, 1, 1}, 0); err == nil {
		t.Fatalf("expected degenerate crop rejection")
	}
	// Very tall narrow crop with huge minWidthPx triggers height/pixel upscale caps safely.
	cropBytes, err := encodeJPEGNormalizedCrop(src, [4]int{0, 0, 1000, 200}, 600)
	if err != nil {
		t.Fatalf("encodeJPEGNormalizedCrop tall narrow: %v", err)
	}
	if len(cropBytes) == 0 {
		t.Fatalf("expected non-empty encoded crop")
	}

	// decodeAndOrientImage rejects corrupt bytes.
	if _, _, _, err := decodeAndOrientImage([]byte("not an image")); err == nil {
		t.Fatalf("expected error decoding corrupt bytes")
	}

	// readJPEGEXIFOrientation malformed/truncated APP1 headers safely return 1.
	malformed := [][]byte{
		{0xFF, 0xD8, 0xFF, 0xFF, 0xFF},                           // fill bytes to EOF
		{0xFF, 0xD8, 0xFF, 0xE1, 0x00},                           // truncated seg length
		{0xFF, 0xD8, 0xFF, 0xE1, 0x00, 0x01},                     // segLen < 2
		{0xFF, 0xD8, 0xFF, 0xE1, 0x00, 0x20, 'E', 'x', 'i', 'f'}, // truncated APP1
	}
	for i, raw := range malformed {
		if got := readJPEGEXIFOrientation(raw); got != 1 {
			t.Fatalf("case %d: expected orientation 1, got %d", i, got)
		}
	}
}

func TestVisionAnalyzeDetailedEscalationAndFallbacksR137(t *testing.T) {
	var nilAnalyzer *GeminiAnalyzer
	if _, err := nilAnalyzer.AnalyzeBookshelfWithProgress(nil, nil, "image/png", "", "", "", nil); !errors.Is(err, ErrMissingAPIKey) {
		t.Fatalf("expected ErrMissingAPIKey for nil analyzer, got %v", err)
	}
	if _, err := nilAnalyzer.IdentifySingleItemDetailed(nil, nil, "image/png", "", ""); !errors.Is(err, ErrMissingAPIKey) {
		t.Fatalf("expected ErrMissingAPIKey for nil IdentifySingleItemDetailed, got %v", err)
	}
	if _, err := nilAnalyzer.runVisionInteractionWithConfig(nil, "p", nil, nil, "image/png", "", "", interactions.MediaResolutionLow, interactions.ThinkingLevelMinimal, 0); !errors.Is(err, ErrMissingAPIKey) {
		t.Fatalf("expected ErrMissingAPIKey for nil runVisionInteractionWithConfig, got %v", err)
	}

	pngBytes := makePNGR137(t, 160, 120)

	// Canceled ctx returns ctx.Err() in runVisionInteractionWithConfig & IdentifySingleItemDetailed.
	g := NewGeminiAnalyzer("dummy-vision-key", config.ModelGemini35FlashLite)
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := g.runVisionInteractionWithConfig(cancelCtx, "p", nil, pngBytes, "image/png", "", "", interactions.MediaResolutionLow, interactions.ThinkingLevelMinimal, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if _, err := g.IdentifySingleItemDetailed(cancelCtx, pngBytes, "image/png", "", ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled in IdentifySingleItemDetailed, got %v", err)
	}

	// clientFactory returning nil Interactions produces explicit error.
	gNilClient := &GeminiAnalyzer{
		DefaultAPIKey: "dummy-vision-key",
		clientFactory: func(_ context.Context, _ aiclient.Target, _ ...genai.HTTPOptions) (*genai.Client, error) {
			return &genai.Client{}, nil
		},
	}
	if _, err := gNilClient.runVisionInteractionWithConfig(context.Background(), "p", nil, pngBytes, "image/png", "", "", interactions.MediaResolutionLow, interactions.ThinkingLevelMinimal, 128); err == nil {
		t.Fatalf("expected error for nil Interactions client")
	}

	// directSingle escalation path: first pass returns unusable item, escalation returns valid book.
	var calls atomic.Int32
	gEsc := &GeminiAnalyzer{
		DefaultAPIKey: "dummy-vision-key",
		DefaultModel:  config.ModelGemini35FlashLite,
		runSingleTriageFunc: func(_ context.Context, _ []byte, _, _ string) (*SingleItemTriage, error) {
			return &SingleItemTriage{ContainsBookProb: 0.99, ShotSubject: "front_cover", TextLegibility: "clear_large"}, nil
		},
		runVisionFunc: func(_ context.Context, _ string, _ map[string]any, _ []byte, _, _, model string, _ interactions.MediaResolution, _ interactions.ThinkingLevel, _ int) (string, error) {
			n := calls.Add(1)
			if n == 1 {
				return `{"items":[{"title":"","confidence":"low"}]}`, nil
			}
			return `{"items":[{"title":"Escalated Book","authors":"Test Author","confidence":"high","box_2d":[0,0,500,500]}]}`, nil
		},
	}
	res, err := gEsc.IdentifySingleItem(context.Background(), pngBytes, "image/png", "", "")
	if err != nil || res == nil || res.Title != "Escalated Book" {
		t.Fatalf("expected escalated single item success, got res=%+v err=%v", res, err)
	}

	// AnalyzeBookshelfWithProgress falls back cleanly to single pass when image bytes cannot decode.
	gDecodeFallback := &GeminiAnalyzer{
		DefaultAPIKey: "dummy-vision-key",
		DefaultModel:  config.ModelGemini35FlashLite,
		runVisionFunc: func(_ context.Context, _ string, _ map[string]any, _ []byte, _, _, _ string, _ interactions.MediaResolution, _ interactions.ThinkingLevel, _ int) (string, error) {
			return `{"items":[{"title":"Fallback Shelf Book","confidence":"high","box_2d":[0,0,100,100]}]}`, nil
		},
		clientFactory: func(_ context.Context, _ aiclient.Target, _ ...genai.HTTPOptions) (*genai.Client, error) {
			return nil, errors.New("triage skipped")
		},
	}
	scanRes, err := gDecodeFallback.AnalyzeBookshelfWithProgress(context.Background(), []byte("corrupt-bytes"), "image/jpeg", "", "", ScanModeSingleShelf, nil)
	if err != nil || scanRes == nil || len(scanRes.Books) != 1 || scanRes.Books[0].Title != "Fallback Shelf Book" {
		t.Fatalf("expected single-pass fallback on undecodable bytes, got res=%+v err=%v", scanRes, err)
	}

	// AnalyzeBookshelfWithProgress falls back to single pass when detectShelfBands returns empty.
	var layoutSeq atomic.Int32
	gEmptyLayout := &GeminiAnalyzer{
		DefaultAPIKey: "dummy-vision-key",
		DefaultModel:  config.ModelGemini35FlashLite,
		runVisionFunc: func(_ context.Context, _ string, _ map[string]any, _ []byte, _, _, _ string, _ interactions.MediaResolution, _ interactions.ThinkingLevel, _ int) (string, error) {
			if layoutSeq.Add(1) == 1 {
				return `{"bands":[]}`, nil
			}
			return `{"items":[{"title":"Single Pass Book","confidence":"high","box_2d":[0,0,100,100]}]}`, nil
		},
		clientFactory: func(_ context.Context, _ aiclient.Target, _ ...genai.HTTPOptions) (*genai.Client, error) {
			return nil, errors.New("triage unavailable")
		},
	}
	scanRes2, err := gEmptyLayout.AnalyzeBookshelfWithProgress(context.Background(), pngBytes, "image/png", "", "", ScanModeSingleShelf, nil)
	if err != nil || scanRes2 == nil || len(scanRes2.Books) != 1 {
		t.Fatalf("expected single-pass fallback on empty layout, got res=%+v err=%v", scanRes2, err)
	}

	// Single-item decision triage error path on nil client Decisions.
	gDecNil := &GeminiAnalyzer{
		DefaultAPIKey: "dummy-vision-key",
		clientFactory: func(_ context.Context, _ aiclient.Target, _ ...genai.HTTPOptions) (*genai.Client, error) {
			return &genai.Client{}, nil
		},
	}
	if _, err := gDecNil.TriageSingleItem(context.Background(), pngBytes, "image/png", ""); err == nil {
		t.Fatalf("expected error for nil Decisions client in TriageSingleItem")
	}
	if _, err := gDecNil.TriageImage(context.Background(), pngBytes, "image/png", ""); err == nil {
		t.Fatalf("expected error for nil Decisions client in TriageImage")
	}

	// Verify decisions package types stay exercised cleanly.
	_ = decisions.CreateDecisionResponse{}
}

func TestVisionRunBatchExtractionCancelAndCapRaceR137(t *testing.T) {
	// Cancel context mid-batch while workers wait on semaphore under -race.
	ctx, cancel := context.WithCancel(context.Background())
	var started atomic.Int32
	items := make([]BatchItemRequest, 6)
	for i := range items {
		items[i] = BatchItemRequest{ID: fmt.Sprintf("b-%d", i)}
	}
	sumCancel := RunBatchExtraction(ctx, items, func(c context.Context, _ BatchItemRequest) (string, error) {
		if started.Add(1) == 1 {
			cancel()
		}
		<-c.Done()
		return "", c.Err()
	}, BatchOptions{
		MaxWorkers:  2,
		MaxAttempts: 1,
	})
	if sumCancel.FailedItems == 0 {
		t.Fatalf("expected failed items on canceled batch, got %+v", sumCancel)
	}

	// Cap allRouted at maxBatchExtractionTotal across concurrent workers.
	capItems := make([]BatchItemRequest, 6)
	for i := range capItems {
		capItems[i] = BatchItemRequest{ID: fmt.Sprintf("cap-%d", i)}
	}
	rawJSON := func(idx int) string {
		var sb strings.Builder
		sb.WriteString(`{"items":[`)
		for j := 0; j < 400; j++ {
			if j > 0 {
				sb.WriteByte(',')
			}
			fmt.Fprintf(&sb, `{"title":"Item %d-%d","confidence":"high","box_2d":[0,0,50,50]}`, idx, j)
		}
		sb.WriteString(`]}`)
		return sb.String()
	}
	var seq atomic.Int32
	sumCap := RunBatchExtraction(context.Background(), capItems, func(_ context.Context, _ BatchItemRequest) (string, error) {
		return rawJSON(int(seq.Add(1))), nil
	}, BatchOptions{
		MaxWorkers:  3,
		MaxAttempts: 1,
	})
	if len(sumCap.Deduplicated) > maxBatchExtractionTotal {
		t.Fatalf("expected deduplicated count <= %d, got %d", maxBatchExtractionTotal, len(sumCap.Deduplicated))
	}
	if sumCap.SucceededItems != len(capItems) {
		t.Fatalf("expected all %d items to succeed, got %d", len(capItems), sumCap.SucceededItems)
	}
}

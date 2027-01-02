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
	"image/jpeg"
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
	"google.golang.org/genai/interactions/models/interactions"
)

func makePNGR149(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: uint8((x * 5) % 256), G: uint8((y * 9) % 256), B: 140, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func makeJPEGWithFillAndEXIFOrientR149(t *testing.T, w, h int, orient uint16, includeStandalone bool) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: 180, G: 90, B: 60, A: 255})
		}
	}
	var raw bytes.Buffer
	if err := jpeg.Encode(&raw, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	b := raw.Bytes()
	// Build minimal APP1 Exif segment with little-endian TIFF Orientation tag (0x0112).
	var tiff bytes.Buffer
	tiff.WriteString("II")
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(42))
	_ = binary.Write(&tiff, binary.LittleEndian, uint32(8))
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(1))      // 1 IFD entry
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(0x0112)) // Orientation
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(3))      // SHORT
	_ = binary.Write(&tiff, binary.LittleEndian, uint32(1))      // count=1
	_ = binary.Write(&tiff, binary.LittleEndian, orient)
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(0))
	_ = binary.Write(&tiff, binary.LittleEndian, uint32(0)) // next IFD = 0

	payload := append([]byte("Exif\x00\x00"), tiff.Bytes()...)
	var out bytes.Buffer
	out.Write([]byte{0xFF, 0xD8})
	if includeStandalone {
		// Fill byte + standalone TEM (0x01) + RST0 (0xD0) markers before APP1.
		out.Write([]byte{0xFF, 0xFF, 0x01, 0xFF, 0xD0})
	}
	out.Write([]byte{0xFF, 0xE1})
	_ = binary.Write(&out, binary.BigEndian, uint16(len(payload)+2))
	out.Write(payload)
	out.Write(b[2:])
	return out.Bytes()
}

func makeVisionHTTPClientR149(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv
}

func newAnalyzerWithServerR149(srv *httptest.Server) *GeminiAnalyzer {
	return &GeminiAnalyzer{
		DefaultAPIKey: "dummy-vision-key-r149",
		DefaultModel:  config.ModelGemini4Helium,
		clientFactory: func(_ context.Context, target aiclient.Target, opts ...genai.HTTPOptions) (*genai.Client, error) {
			httpOpts := genai.HTTPOptions{BaseURL: srv.URL}
			if len(opts) > 0 {
				httpOpts.APIVersion = opts[0].APIVersion
			}
			return genai.NewClient(context.Background(), &genai.ClientConfig{
				APIKey:      target.APIKey,
				Backend:     genai.BackendGeminiAPI,
				HTTPOptions: httpOpts,
			})
		},
	}
}

func TestVisionBatchSemCancelAndTotalSliceCapR149(t *testing.T) {
	// Item 0 cancels ctx while item 1 waits on worker semaphore.
	ctx, cancel := context.WithCancel(context.Background())
	items := []BatchItemRequest{{ID: "first"}, {ID: "second"}, {ID: "third"}}
	summary := RunBatchExtraction(ctx, items, func(_ context.Context, item BatchItemRequest) (string, error) {
		if item.ID == "first" {
			cancel()
			return `{"items":[{"title":"Kept Book","box_2d":[0,0,100,100],"confidence":"high"}]}`, nil
		}
		return "", errors.New("should not run after cancel")
	}, BatchOptions{
		MaxWorkers:  2,
		MaxAttempts: 1,
		Sleep:       func(context.Context, time.Duration) error { return nil },
	})
	if summary.FailedItems < 1 {
		t.Fatalf("expected at least 1 canceled/failed item, got %+v", summary)
	}

	// Single item exceeding remaining maxBatchExtractionTotal slices books cleanly.
	bigItems := []BatchItemRequest{{ID: "bulk-a"}, {ID: "bulk-b"}, {ID: "bulk-c"}, {ID: "bulk-d"}, {ID: "bulk-e"}}
	var seq atomic.Int32
	capSummary := RunBatchExtraction(context.Background(), bigItems, func(_ context.Context, item BatchItemRequest) (string, error) {
		var sb strings.Builder
		sb.WriteString(`{"items":[`)
		for i := 0; i < 405; i++ {
			if i > 0 {
				sb.WriteByte(',')
			}
			n := seq.Add(1)
			fmt.Fprintf(&sb, `{"title":"Book %d","box_2d":[0,%d,100,%d],"confidence":"high"}`, n, i%900, (i%900)+50)
		}
		sb.WriteString(`]}`)
		return sb.String(), nil
	}, BatchOptions{
		MaxWorkers:  1,
		MaxAttempts: 1,
	})
	if capSummary.SucceededItems != 5 {
		t.Fatalf("expected 5 succeeded items, got %+v", capSummary)
	}
	if len(capSummary.Deduplicated) > maxBatchExtractionTotal {
		t.Fatalf("expected deduplicated <= %d, got %d", maxBatchExtractionTotal, len(capSummary.Deduplicated))
	}
}

func TestVisionStrictParseDecisionNilAndGeometryEdgesR149(t *testing.T) {
	// Malformed JSON array after '[' fails strict parse.
	if _, err := parseVisionResponseStrict(`{"items":[invalid]}`, true); err == nil {
		t.Fatal("expected error on invalid items array")
	}
	// Missing items key and non-array items.
	if _, err := parseVisionResponseStrict(`{"other":[]}`, true); err == nil {
		t.Fatal("expected missing items error")
	}
	if _, err := parseVisionResponseStrict(`{"items":{}}`, true); err == nil {
		t.Fatal("expected non-array items error")
	}

	// Nil Decisions client error in TriageSingleItem.
	gNilDec := &GeminiAnalyzer{
		DefaultAPIKey: "dummy-vision-key-r149",
		clientFactory: func(_ context.Context, _ aiclient.Target, _ ...genai.HTTPOptions) (*genai.Client, error) {
			return &genai.Client{}, nil
		},
	}
	pngBytes := makePNGR149(t, 20, 20)
	if _, err := gNilDec.TriageSingleItem(context.Background(), pngBytes, "image/png", ""); err == nil || !strings.Contains(err.Error(), "nil decisions client") {
		t.Fatalf("expected nil decisions client error, got %v", err)
	}

	// Empty decision response (HTTP 200 `null`) in both TriageSingleItem and TriageImage.
	emptySrv := makeVisionHTTPClientR149(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`null`))
	})
	gEmpty := newAnalyzerWithServerR149(emptySrv)
	if triage, err := gEmpty.TriageSingleItem(context.Background(), pngBytes, "image/png", ""); err == nil && triage == nil {
		t.Fatal("expected non-nil triage or error on null single-item decision response")
	}
	if triage, err := gEmpty.TriageImage(context.Background(), pngBytes, "image/png", ""); err == nil && triage == nil {
		t.Fatal("expected non-nil triage or error on null shelf decision response")
	}

	// tokenOverlapRatio with empty / punctuation-only tokens.
	if got := tokenOverlapRatio("!!!", "book"); got != 0 {
		t.Fatalf("expected 0 overlap for punctuation-only string, got %v", got)
	}
	// boxIoU, verticalOverlapRatio, and horizOverlapRatio with degenerate zero-area/inverted boxes.
	if got := boxIoU([4]int{10, 10, 10, 50}, [4]int{10, 10, 50, 50}); got != 0 {
		t.Fatalf("expected 0 IoU for zero-height box, got %v", got)
	}
	if got := verticalOverlapRatio(10, 10, 10, 50); got != 0 {
		t.Fatalf("expected 0 vertical overlap for zero-height interval, got %v", got)
	}
	if got := horizOverlapRatio([4]int{0, 50, 100, 50}, [4]int{0, 0, 100, 100}); got != 0 {
		t.Fatalf("expected 0 horizontal overlap for zero-width box, got %v", got)
	}

	// recoverTruncatedItems with bare JSON array (no "items" wrapper).
	rawArr := `[{"title":"Alpha Book","confidence":"high"},{"title":"Cut Off`
	items, ok := recoverTruncatedItems(rawArr)
	if !ok || len(items) != 1 || items[0].Title != "Alpha Book" {
		t.Fatalf("expected 1 recovered item from bare array, got ok=%v items=%+v", ok, items)
	}
}

func TestVisionGeminiSingleItemAndEmptyInteractionEdgesR149(t *testing.T) {
	// nil receiver resolveTarget returns ErrMissingAPIKey.
	var nilG *GeminiAnalyzer
	if _, err := nilG.resolveTarget(""); !errors.Is(err, ErrMissingAPIKey) {
		t.Fatalf("expected ErrMissingAPIKey for nil analyzer, got %v", err)
	}

	pngBytes := makePNGR149(t, 24, 24)

	// IdentifySingleItem propagates error when detailed returns ErrNoBooksDetected (empty items).
	srvEmptyBook := makeVisionHTTPClientR149(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		resp := map[string]any{
			"id":     "int-1",
			"status": "completed",
			"steps": []map[string]any{
				{
					"type": "model_output",
					"content": []map[string]any{
						{"type": "text", "text": `{"items":[]}`},
					},
				},
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	})
	g := newAnalyzerWithServerR149(srvEmptyBook)
	g.runSingleTriageFunc = func(context.Context, []byte, string, string) (*SingleItemTriage, error) {
		return &SingleItemTriage{ContainsBookProb: 0.99, ShotSubject: "front_cover"}, nil
	}
	if _, err := g.IdentifySingleItem(context.Background(), pngBytes, "image/png", "", ""); err == nil {
		t.Fatal("expected error when no book detected")
	}

	// runVisionInteractionWithConfig rejects nil/empty interaction output.
	srvBlank := makeVisionHTTPClientR149(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"int-blank","status":"completed","outputs":[]}`))
	})
	gBlank := newAnalyzerWithServerR149(srvBlank)
	if _, err := gBlank.runVisionInteractionWithConfig(
		context.Background(),
		"read",
		shelfSchema,
		pngBytes,
		"image/png",
		"",
		config.ModelGemini4Helium,
		interactions.MediaResolutionLow,
		interactions.ThinkingLevelMinimal,
		256,
	); err == nil || !strings.Contains(err.Error(), "empty response") {
		t.Fatalf("expected empty response error, got %v", err)
	}

	// runSingleItemPass with empty items slice.
	gEmptySlice := newAnalyzerWithServerR149(srvEmptyBook)
	if _, err := gEmptySlice.runSingleItemPass(
		context.Background(),
		"read",
		pngBytes,
		"image/png",
		"",
		config.ModelGemini4Helium,
		interactions.MediaResolutionLow,
		256,
	); err == nil || !strings.Contains(err.Error(), "no book or barcode") {
		t.Fatalf("expected no book or barcode error, got %v", err)
	}
}

func TestVisionTileAnalyzeFallbacksAuthAndEXIFR149(t *testing.T) {
	pngBytes := makePNGR149(t, 40, 40)

	// 1. Triage auth error short-circuits analyzeDetailed without calling interactions.
	var interactionCalls atomic.Int32
	srvAuthTriage := makeVisionHTTPClientR149(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "decisions") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"UNAUTHENTICATED","message":"unauthorized"}}`))
			return
		}
		interactionCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":     "int-ok",
			"status": "completed",
			"steps": []map[string]any{
				{
					"type":    "model_output",
					"content": []map[string]any{{"type": "text", "text": `{"items":[{"title":"Fallback Book","box_2d":[0,0,1000,1000],"confidence":"high"}]}`}},
				},
			},
		})
	})
	gAuth := newAnalyzerWithServerR149(srvAuthTriage)
	if _, err := gAuth.analyzeDetailed(context.Background(), pngBytes, "image/png", "", "", ScanModeSingleShelf, nil); err == nil {
		t.Fatal("expected auth error from triage")
	}
	if interactionCalls.Load() != 0 {
		t.Fatalf("expected 0 interaction calls after triage auth error, got %d", interactionCalls.Load())
	}

	// 2. directSingle fast path returning 401 does NOT escalate.
	var directCalls401 atomic.Int32
	srvDirect401 := makeVisionHTTPClientR149(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "decisions") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"contains_books": map[string]any{"type": "noul", "noul": 0.99},
					"shot_type":      map[string]any{"type": "choice", "choice": "single_item", "confidence": 0.98},
					"spine_density":  map[string]any{"type": "score", "score": 0.2},
				},
			})
			return
		}
		directCalls401.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"code":"UNAUTHENTICATED","message":"unauthorized"}}`))
	})
	gDirect401 := newAnalyzerWithServerR149(srvDirect401)
	if _, err := gDirect401.analyzeDetailed(context.Background(), pngBytes, "image/png", "", "", ScanModeSingleShelf, nil); err == nil {
		t.Fatal("expected 401 error from directSingle fast path")
	}
	if directCalls401.Load() != 1 {
		t.Fatalf("expected exactly 1 interaction call without escalation on 401, got %d", directCalls401.Load())
	}

	// 3. Layout returns empty shelves -> falls back cleanly to analyzeSinglePass.
	var layoutSteps atomic.Int32
	srvEmptyLayout := makeVisionHTTPClientR149(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "decisions") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"contains_books":   map[string]any{"type": "noul", "noul": 0.99},
					"shot_type":        map[string]any{"type": "choice", "choice": "multi_shelf_bookcase", "confidence": 0.95},
					"full_shelf_tiers": map[string]any{"type": "choice", "choice": "2", "confidence": 0.5},
				},
			})
			return
		}
		n := layoutSteps.Add(1)
		text := `{"shelves":[]}`
		if n > 1 {
			text = `{"items":[{"title":"Single Pass Fallback","box_2d":[10,10,900,300],"confidence":"high"}]}`
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":     fmt.Sprintf("int-%d", n),
			"status": "completed",
			"steps": []map[string]any{
				{
					"type":    "model_output",
					"content": []map[string]any{{"type": "text", "text": text}},
				},
			},
		})
	})
	gLayout := newAnalyzerWithServerR149(srvEmptyLayout)
	res, err := gLayout.analyzeDetailed(context.Background(), pngBytes, "image/png", "", "", ScanModeFullShelf, nil)
	if err != nil || res == nil || len(res.Books) != 1 || res.Books[0].Title != "Single Pass Fallback" {
		t.Fatalf("expected single-pass fallback book, got res=%+v err=%v", res, err)
	}

	// 4. Concurrent analyzeDetailed calls under -race with shared GeminiAnalyzer.
	srvOK := makeVisionHTTPClientR149(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "decisions") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"contains_books": map[string]any{"type": "noul", "noul": 0.99},
					"shot_type":      map[string]any{"type": "choice", "choice": "single_item", "confidence": 0.98},
					"spine_density":  map[string]any{"type": "score", "score": 0.2},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":     "int-conc",
			"status": "completed",
			"steps": []map[string]any{
				{
					"type":    "model_output",
					"content": []map[string]any{{"type": "text", "text": `{"items":[{"title":"Concurrent Book","box_2d":[0,0,1000,1000],"confidence":"high"}]}`}},
				},
			},
		})
	})
	gConc := newAnalyzerWithServerR149(srvOK)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = gConc.analyzeDetailed(context.Background(), pngBytes, "image/png", "", "", ScanModeSingleShelf, nil)
		}()
	}
	wg.Wait()

	// 5. decodeAndOrientImage with valid header + truncated body returns decode error.
	if len(pngBytes) > 40 {
		if _, _, _, err := decodeAndOrientImage(pngBytes[:32]); err == nil {
			t.Fatal("expected error decoding truncated PNG body")
		}
	}

	// 6. readJPEGEXIFOrientation handles 0xFF fill bytes and standalone markers before APP1.
	exifFillJPG := makeJPEGWithFillAndEXIFOrientR149(t, 20, 12, 6, true)
	if orient := readJPEGEXIFOrientation(exifFillJPG); orient != 6 {
		t.Fatalf("expected EXIF orientation 6 with fill/standalone markers, got %d", orient)
	}
	// Clean APP1 EXIF JPEG rotates 20x12 -> 12x20 via decodeAndOrientImage.
	exifJPG := makeJPEGWithFillAndEXIFOrientR149(t, 20, 12, 6, false)
	img, _, oriented, err := decodeAndOrientImage(exifJPG)
	if err != nil || !oriented || img.Bounds().Dx() != 12 || img.Bounds().Dy() != 20 {
		t.Fatalf("expected rotated 12x20 image, got %v oriented=%v err=%v", img, oriented, err)
	}

	// 7. encodeJPEGNormalizedCrop rejects empty source image and clamps out-of-range boxes.
	if _, err := encodeJPEGNormalizedCrop(image.NewRGBA(image.Rectangle{}), [4]int{0, 0, 1000, 1000}, 0); err == nil {
		t.Fatal("expected error on empty source image")
	}
	src := image.NewRGBA(image.Rect(0, 0, 200, 200))
	if out, err := encodeJPEGNormalizedCrop(src, [4]int{-50, -50, 1500, 1500}, 400); err != nil || len(out) == 0 {
		t.Fatalf("expected clamped+upscaled jpeg bytes, got len=%d err=%v", len(out), err)
	}
	// Very tall narrow crop hits height upscale cap.
	tall := image.NewRGBA(image.Rect(0, 0, 100, 3000))
	if out, err := encodeJPEGNormalizedCrop(tall, [4]int{0, 0, 1000, 1000}, 1000); err != nil || len(out) == 0 {
		t.Fatalf("expected height-capped crop jpeg bytes, got len=%d err=%v", len(out), err)
	}
}

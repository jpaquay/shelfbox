package vision

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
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
	"google.golang.org/genai/interactions/models/interactions"
)

func buildJPEGWithEXIFOrientationR124(t *testing.T, w, h int, bo binary.ByteOrder, orient uint16) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	img.SetRGBA(0, 0, color.RGBA{R: 255, G: 0, B: 0, A: 255})
	img.SetRGBA(w-1, h-1, color.RGBA{R: 0, G: 0, B: 255, A: 255})
	var rawBuf bytes.Buffer
	if err := jpeg.Encode(&rawBuf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	raw := rawBuf.Bytes()

	tiff := make([]byte, 8+2+12+4)
	if bo == binary.LittleEndian {
		tiff[0], tiff[1] = 'I', 'I'
	} else {
		tiff[0], tiff[1] = 'M', 'M'
	}
	bo.PutUint16(tiff[2:4], 42)
	bo.PutUint32(tiff[4:8], 8)
	bo.PutUint16(tiff[8:10], 1)
	bo.PutUint16(tiff[10:12], 0x0112)
	bo.PutUint16(tiff[12:14], 3)
	bo.PutUint32(tiff[14:18], 1)
	bo.PutUint16(tiff[18:20], orient)

	payload := append([]byte("Exif\x00\x00"), tiff...)
	segLen := uint16(len(payload) + 2)
	app1 := make([]byte, 4+len(payload))
	app1[0], app1[1] = 0xFF, 0xE1
	binary.BigEndian.PutUint16(app1[2:4], segLen)
	copy(app1[4:], payload)

	var out bytes.Buffer
	out.Write(raw[:2])
	out.Write(app1)
	out.Write(raw[2:])
	return out.Bytes()
}

func TestVisionEXIFOrientationAndCropBoundsR124(t *testing.T) {
	t.Parallel()

	for _, bo := range []binary.ByteOrder{binary.LittleEndian, binary.BigEndian} {
		for orient := uint16(1); orient <= 8; orient++ {
			data := buildJPEGWithEXIFOrientationR124(t, 24, 16, bo, orient)
			if got := readJPEGEXIFOrientation(data); got != int(orient) {
				t.Fatalf("bo=%v orient=%d: readJPEGEXIFOrientation = %d", bo, orient, got)
			}
			img, format, oriented, err := decodeAndOrientImage(data)
			if err != nil || format != "jpeg" {
				t.Fatalf("decodeAndOrientImage(orient=%d): (%v, %q, %v)", orient, img, format, err)
			}
			if orient == 1 && oriented {
				t.Fatal("expected orientation 1 to report oriented=false")
			}
			if orient >= 2 && !oriented {
				t.Fatalf("expected orientation %d to report oriented=true", orient)
			}
			b := img.Bounds()
			if orient >= 5 && (b.Dx() != 16 || b.Dy() != 24) {
				t.Fatalf("orient=%d expected swapped bounds 16x24, got %dx%d", orient, b.Dx(), b.Dy())
			}
		}
	}

	// Standalone TEM marker (0xFF 0x01) is skipped safely by readJPEGEXIFOrientation.
	withTEM := buildJPEGWithEXIFOrientationR124(t, 12, 8, binary.BigEndian, 6)
	withTEM = append(append([]byte{}, withTEM[:2]...), append([]byte{0xFF, 0x01}, withTEM[2:]...)...)
	if got := readJPEGEXIFOrientation(withTEM); got != 6 {
		t.Fatalf("expected orientation 6 after TEM marker, got %d", got)
	}

	// Malformed EXIF / non-JPEG inputs fall back safely to orientation 1.
	for _, bad := range [][]byte{
		nil,
		[]byte("not-jpeg"),
		{0xFF, 0xD8, 0xFF, 0xE1, 0x00, 0x01},
		{0xFF, 0xD8, 0xFF, 0xD9},
	} {
		if got := readJPEGEXIFOrientation(bad); got != 1 {
			t.Fatalf("expected orientation 1 for malformed bytes, got %d", got)
		}
	}
	if got := parseTIFFOrientation([]byte("XX\x00\x2a\x00\x00\x00\x08")); got != 1 {
		t.Fatalf("expected 1 for bad byte order, got %d", got)
	}
	if got := parseTIFFOrientation([]byte("II\x99\x99\x08\x00\x00\x00")); got != 1 {
		t.Fatalf("expected 1 for bad TIFF magic, got %d", got)
	}

	// applyEXIFOrientation generic fallback (*image.NRGBA) and *image.RGBA.
	nrgba := image.NewNRGBA(image.Rect(0, 0, 6, 4))
	nrgba.SetNRGBA(0, 0, color.NRGBA{R: 10, G: 20, B: 30, A: 255})
	rot := applyEXIFOrientation(nrgba, 6)
	if rot.Bounds().Dx() != 4 || rot.Bounds().Dy() != 6 {
		t.Fatalf("expected rotated NRGBA 4x6, got %v", rot.Bounds())
	}
	rgba := image.NewRGBA(image.Rect(0, 0, 6, 4))
	rgba.SetRGBA(0, 0, color.RGBA{R: 100, G: 110, B: 120, A: 255})
	rotRGBA := applyEXIFOrientation(rgba, 8)
	if rotRGBA.Bounds().Dx() != 4 || rotRGBA.Bounds().Dy() != 6 {
		t.Fatalf("expected rotated RGBA 4x6, got %v", rotRGBA.Bounds())
	}

	// encodeJPEGNormalizedCrop edge cases.
	if _, err := encodeJPEGNormalizedCrop(image.NewRGBA(image.Rect(0, 0, 0, 0)), [4]int{0, 0, 1000, 1000}, 100); err == nil {
		t.Fatal("expected empty image error")
	}
	if _, err := encodeJPEGNormalizedCrop(image.NewRGBA(image.Rect(0, 0, 100, 100)), [4]int{0, 0, 10, 10}, 100); err == nil {
		t.Fatal("expected degenerate crop error")
	}
	cropBytes, err := encodeJPEGNormalizedCrop(image.NewRGBA(image.Rect(0, 0, 40, 200)), [4]int{0, 0, 1000, 1000}, 400)
	if err != nil || len(cropBytes) == 0 {
		t.Fatalf("expected valid upscaled crop, got len=%d err=%v", len(cropBytes), err)
	}
}

func TestVisionAnalyzeDetailedAndTiledRaceR124(t *testing.T) {
	t.Parallel()

	sampleJPEG := buildJPEGWithEXIFOrientationR124(t, 400, 300, binary.LittleEndian, 1)

	// 1. not_books route returns ErrNoBooksDetected via real Decisions HTTP payload.
	decisionNotBooks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"answers":{"contains_books":{"type":"noul","noul":0.02},"shot_type":{"type":"choice","choice":"single_book","confidence":0.95}}}`))
	}))
	defer decisionNotBooks.Close()
	anNotBooks := &GeminiAnalyzer{
		DefaultAPIKey: "dummy-key-r124",
		clientFactory: func(ctx context.Context, _ aiclient.Target, _ ...genai.HTTPOptions) (*genai.Client, error) {
			return genai.NewClient(ctx, &genai.ClientConfig{
				APIKey:  "dummy-key-r124",
				Backend: genai.BackendGeminiAPI,
				HTTPOptions: genai.HTTPOptions{
					BaseURL: decisionNotBooks.URL,
				},
			})
		},
	}
	if _, err := anNotBooks.analyzeDetailed(nil, sampleJPEG, "image/jpeg", "", "", "auto", nil); !errors.Is(err, ErrNoBooksDetected) {
		t.Fatalf("expected ErrNoBooksDetected, got %v", err)
	}

	// 2. directSingle fast path unusable -> escalates -> succeeds.
	decisionSingle := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"answers":{"contains_books":{"type":"noul","noul":0.99},"shot_type":{"type":"choice","choice":"single_item","confidence":0.98},"density_score":{"type":"score","score":0.2}}}`))
	}))
	defer decisionSingle.Close()
	var calls atomic.Int32
	anEsc := &GeminiAnalyzer{
		DefaultAPIKey: "dummy-key-r124",
		clientFactory: func(ctx context.Context, _ aiclient.Target, _ ...genai.HTTPOptions) (*genai.Client, error) {
			return genai.NewClient(ctx, &genai.ClientConfig{
				APIKey:  "dummy-key-r124",
				Backend: genai.BackendGeminiAPI,
				HTTPOptions: genai.HTTPOptions{
					BaseURL: decisionSingle.URL,
				},
			})
		},
		runVisionFunc: func(_ context.Context, _ string, _ map[string]any, _ []byte, _, _, _ string, _ interactions.MediaResolution, _ interactions.ThinkingLevel, _ int) (string, error) {
			if calls.Add(1) == 1 {
				return `{"items":[]}`, nil
			}
			return `{"items":[{"title":"Escalated Title","confidence":"high","box_2d":[10,10,900,900]}]}`, nil
		},
	}
	resEsc, err := anEsc.analyzeDetailed(context.Background(), sampleJPEG, "image/jpeg", "", "", "auto", nil)
	if err != nil || len(resEsc.Books) != 1 || resEsc.Books[0].Title != "Escalated Title" || resEsc.Triage == nil || resEsc.Triage.Route != "single_item_escalated" {
		t.Fatalf("unexpected escalated single-item result: (%+v, %v)", resEsc, err)
	}

	// 3. runTiledAnalysis concurrent tiles with retry and sequential FIFO progress delivery.
	var tileAttempts atomic.Int32
	var progMu sync.Mutex
	var activeProg atomic.Int32
	var maxConcurrentProg atomic.Int32
	var sawRetry atomic.Bool
	img, _, _, _ := decodeAndOrientImage(sampleJPEG)
	tiles := []tilePlan{
		{Index: 0, Box2D: [4]int{0, 0, 500, 600}},
		{Index: 1, Box2D: [4]int{0, 400, 500, 1000}},
		{Index: 2, Box2D: [4]int{500, 0, 1000, 600}},
		{Index: 3, Box2D: [4]int{500, 400, 1000, 1000}},
	}
	var progCount int
	anTiled := &GeminiAnalyzer{
		DefaultAPIKey: "dummy-key-r124",
		TileWorkers:   3,
		SleepFunc:     func(context.Context, time.Duration) error { return nil },
		runVisionFunc: func(_ context.Context, _ string, _ map[string]any, _ []byte, _, _, _ string, _ interactions.MediaResolution, _ interactions.ThinkingLevel, _ int) (string, error) {
			n := tileAttempts.Add(1)
			if n == 1 {
				return "", errors.New("http 429 rate limited")
			}
			return fmt.Sprintf(`{"items":[{"title":"Tile Book %d","confidence":"high","box_2d":[50,50,900,300]}]}`, n), nil
		},
	}
	resTiled, err := anTiled.runTiledAnalysis(
		context.Background(),
		img,
		tiles,
		&ScanTriage{Route: "tiled"},
		sampleJPEG,
		"image/jpeg",
		"",
		"dummy-model",
		"accurate",
		interactions.MediaResolutionHigh,
		func(p ScanProgress) {
			cur := activeProg.Add(1)
			for {
				prev := maxConcurrentProg.Load()
				if cur <= prev || maxConcurrentProg.CompareAndSwap(prev, cur) {
					break
				}
			}
			if p.RetriedTiles > 0 {
				sawRetry.Store(true)
			}
			progMu.Lock()
			progCount++
			progMu.Unlock()
			activeProg.Add(-1)
		},
	)
	if err != nil || resTiled == nil || len(resTiled.Books) == 0 {
		t.Fatalf("unexpected tiled analysis result: (%+v, %v)", resTiled, err)
	}
	if maxConcurrentProg.Load() != 1 {
		t.Fatalf("expected strictly sequential onProgress callbacks, max concurrent = %d", maxConcurrentProg.Load())
	}
	if !sawRetry.Load() || progCount == 0 {
		t.Fatalf("expected retry progress callback, sawRetry=%v progCount=%d", sawRetry.Load(), progCount)
	}
}

func TestVisionParseDedupAndBatchEdgesR124(t *testing.T) {
	t.Parallel()

	// Oversized JSON rejected.
	if _, err := ParseAndSortShelfResponse(`{"items":[]}` + string(bytes.Repeat([]byte(" "), maxVisionResponseBytes))); err == nil {
		t.Fatal("expected oversized response error")
	}

	// Placeholder title promoted to SeriesName #VolumeNumber or dropped.
	raw := `{"items":[` +
		`{"title":"illegible","series_name":"Dune","volume_number":"2","box_2d":[0,0,500,100]},` +
		`{"title":"unknown","box_2d":[0,150,500,250]},` +
		`{"title":"Valid Book","authors":"A","confidence":"low","box_2d":[0,300,500,400]},` +
		`{"title":"Valid Book","publisher":"Pub","confidence":"high","box_2d":[0,305,500,405]}` +
		`]}`
	books, err := ParseAndSortShelfResponse(raw)
	if err != nil {
		t.Fatalf("ParseAndSortShelfResponse: %v", err)
	}
	if len(books) != 2 {
		t.Fatalf("expected 2 books (placeholder dropped, duplicate merged), got %d: %+v", len(books), books)
	}
	if books[0].Title != "Dune #2" {
		t.Fatalf("expected promoted title Dune #2, got %q", books[0].Title)
	}
	if books[1].Authors != "A" || books[1].Publisher != "Pub" || books[1].Confidence != "high" {
		t.Fatalf("expected merged high-confidence book preserving complementary fields, got %+v", books[1])
	}

	// SameBookMetadata & sameBookMetadataNorm edge cases.
	b1 := DetectedBook{SeriesName: "Saga", Title: "Saga 1", VolumeNumber: "1"}
	b2 := DetectedBook{SeriesName: "Saga", Title: "Saga 3", VolumeNumber: "3"}
	b3 := DetectedBook{SeriesName: "Saga", Title: "Saga The Beginning"}
	b4 := DetectedBook{SeriesName: "Saga", Title: "Saga The Beginning", VolumeNumber: "1"}
	if SameBookMetadata(b1, b2) {
		t.Fatal("expected different volumes to not match")
	}
	if !SameBookMetadata(b3, b4) {
		t.Fatal("expected distinctive title without volume to match")
	}
	if sameBookMetadataNorm(precomputeBookMeta(b1), precomputeBookMeta(b2)) {
		t.Fatal("expected normalized different volumes to not match")
	}
	if !sameBookMetadataNorm(precomputeBookMeta(b3), precomputeBookMeta(b4)) {
		t.Fatal("expected normalized distinctive title match")
	}

	// Concurrent DeduplicateAcrossScans under -race.
	input := []DetectedBook{
		{Title: "Alpha", ISBN: "9780306406157", Confidence: "low", Box2D: [4]int{0, 0, 500, 100}},
		{Title: "Alpha", ISBN: "978-0-306-40615-7", Confidence: "high", Authors: "Writer", Box2D: [4]int{0, 0, 500, 100}},
		{Title: "Beta 1", Box2D: [4]int{0, 120, 500, 220}},
		{Title: "Beta 3", Box2D: [4]int{0, 240, 500, 340}},
	}
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			dedup := DeduplicateAcrossScans(input)
			if len(dedup) != 3 {
				t.Errorf("expected 3 deduplicated books, got %d", len(dedup))
			}
		}()
	}
	wg.Wait()

	// RunBatchExtraction: nil fn, max items overflow, retry + sleep cancel, partial failure.
	nilSum := RunBatchExtraction(nil, []BatchItemRequest{{ID: "a"}}, nil, BatchOptions{})
	if nilSum.FailedItems != 1 || nilSum.Results[0].Err == nil {
		t.Fatalf("expected nil fn failure, got %+v", nilSum)
	}
	many := make([]BatchItemRequest, maxBatchExtractionItems+2)
	for i := range many {
		many[i] = BatchItemRequest{ID: fmt.Sprintf("i-%d", i)}
	}
	ctxCancel, cancel := context.WithCancel(context.Background())
	var retryHits atomic.Int32
	sum := RunBatchExtraction(ctxCancel, many, func(_ context.Context, item BatchItemRequest) (string, error) {
		if item.ID == "i-0" {
			return "", errors.New("http 503 temporary")
		}
		if item.ID == "i-1" {
			return `{"items":[{"title":"OK Book","confidence":"high","box_2d":[0,0,500,100]}]}`, nil
		}
		return `{"items":[]}`, nil
	}, BatchOptions{
		MaxWorkers:  4,
		MaxAttempts: 2,
		BaseDelay:   time.Millisecond,
		MaxDelay:    5 * time.Millisecond,
		OnRetry: func(string, int, error, time.Duration) {
			retryHits.Add(1)
		},
		Sleep: func(context.Context, time.Duration) error {
			cancel()
			return context.Canceled
		},
	})
	if sum.FailedItems < 2 || retryHits.Load() == 0 {
		t.Fatalf("expected overflow failures and retry hook invoked, got failed=%d retries=%d", sum.FailedItems, retryHits.Load())
	}
}

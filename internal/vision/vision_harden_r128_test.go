package vision

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/aiclient"
	"github.com/jpaquay/shelfbox/internal/config"
)

func TestVisionDedupAndMergeEdgesR128(t *testing.T) {
	// significantTokens keeps single-digit numbers and drops single letters and stopwords.
	toks := significantTokens("a the dune 1 x 3")
	if len(toks) != 3 || toks[0] != "dune" || toks[1] != "1" || toks[2] != "3" {
		t.Fatalf("unexpected significantTokens: %v", toks)
	}
	if got := stripSeriesFromTitle("le la", "series"); got != "" {
		t.Fatalf("expected stopword-only title stripped to empty, got %q", got)
	}
	if got := stripSeriesFromTitle("", "dune"); got != "" {
		t.Fatalf("expected empty stripSeriesFromTitle, got %q", got)
	}
	if got := stripSeriesFromTitle("dune messiah", "the a"); got != "dune messiah" {
		t.Fatalf("expected unchanged title when series has only stopwords, got %q", got)
	}

	if r := tokenOverlapRatio("", "dune"); r != 0 {
		t.Fatalf("expected 0 overlap for empty input, got %v", r)
	}
	if r := tokenOverlapRatio("the a", "dune"); r != 0 {
		t.Fatalf("expected 0 overlap for stopword-only input, got %v", r)
	}

	// SameBookMetadata edge cases.
	if !SameBookMetadata(
		DetectedBook{ISBN: "9780131103627", Title: "Alpha"},
		DetectedBook{ISBN: "978-0-13-110362-7", Title: "Beta"},
	) {
		t.Fatalf("expected matching ISBNs to match")
	}
	if SameBookMetadata(
		DetectedBook{SeriesName: "Alpha", VolumeNumber: "1", Title: "One"},
		DetectedBook{SeriesName: "Alpha", VolumeNumber: "2", Title: "Two"},
	) {
		t.Fatalf("expected conflicting volumes to not match")
	}
	if SameBookMetadata(
		DetectedBook{SeriesName: "Alpha Saga", VolumeNumber: "1"},
		DetectedBook{SeriesName: "Beta Chronicles", VolumeNumber: "1"},
	) {
		t.Fatalf("expected mismatched series to not match")
	}
	if !SameBookMetadata(
		DetectedBook{SeriesName: "Alpha Saga", VolumeNumber: "1"},
		DetectedBook{SeriesName: "Alpha Saga", VolumeNumber: "01"},
	) {
		t.Fatalf("expected same normalized volume in same series to match")
	}
	if !SameBookMetadata(
		DetectedBook{Title: "Silent Horizon", SeriesName: "Horizon"},
		DetectedBook{Title: "Silent Horizon", SeriesName: "Horizon", VolumeNumber: "1"},
	) {
		t.Fatalf("expected identical title to match when one volume is missing")
	}

	// bookCompletenessScore covers confidence tiers and all metadata fields.
	lowScore := bookCompletenessScore(DetectedBook{Confidence: "low", Title: "A"})
	medScore := bookCompletenessScore(DetectedBook{Confidence: "medium", Title: "A"})
	highScore := bookCompletenessScore(DetectedBook{
		Confidence:   "high",
		ISBN:         "9780131103627",
		SeriesName:   "S",
		VolumeNumber: "1",
		Authors:      "Author",
		Illustrators: "Artist",
		Publisher:    "Pub",
		Language:     "en",
		Subtitle:     "Sub",
		RawSpineText: "Raw",
		Title:        "A Longer Title",
	})
	if !(lowScore < medScore && medScore < highScore) {
		t.Fatalf("expected low < med < high scores, got %d, %d, %d", lowScore, medScore, highScore)
	}

	// mergeDetectedBookFields fills missing fields without overwriting primary.
	merged := mergeDetectedBookFields(
		DetectedBook{Title: "Primary Title", Authors: "Primary Author"},
		DetectedBook{ISBN: "9780131103627", Title: "Secondary", Authors: "Secondary", Publisher: "PubX", Language: "en"},
	)
	if merged.Title != "Primary Title" || merged.Authors != "Primary Author" || merged.ISBN != "9780131103627" || merged.Publisher != "PubX" || merged.Language != "en" {
		t.Fatalf("unexpected merged book: %+v", merged)
	}

	// DeduplicateAcrossScans and DeduplicateRoutedDetections under concurrent -race execution.
	scans := []DetectedBook{
		{Title: "Star Atlas", SeriesName: "Atlas", VolumeNumber: "1", Confidence: "low", ISBN: "978-0-13-110362-7"},
		{Title: "Star Atlas", SeriesName: "Atlas", VolumeNumber: "1", Confidence: "high", Authors: "Author A"},
		{Title: "Distinct Book", SeriesName: "Other", VolumeNumber: "2", Confidence: "medium"},
	}
	routed := []RoutedDetection{
		{Book: scans[0], ReviewStatus: ReviewStatusNeedsReview, ConfidenceScore: 0.4, Warnings: []string{"w1"}},
		{Book: scans[1], ReviewStatus: ReviewStatusAccepted, ConfidenceScore: 0.9, Warnings: []string{"w2", "w1"}},
		{Book: scans[2], ReviewStatus: ReviewStatusAccepted, ConfidenceScore: 0.8},
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d := DeduplicateAcrossScans(scans)
			if len(d) != 2 || d[0].Confidence != "high" || d[0].ISBN != "9780131103627" {
				t.Errorf("unexpected DeduplicateAcrossScans result: %+v", d)
			}
			r := DeduplicateRoutedDetections(routed)
			if len(r) != 2 || r[0].ReviewStatus != ReviewStatusAccepted || len(r[0].Warnings) != 2 {
				t.Errorf("unexpected DeduplicateRoutedDetections result: %+v", r)
			}
		}()
	}
	wg.Wait()
}

func TestVisionTileGeometryAndCutProximityR128(t *testing.T) {
	if got := planTilesWithLimits(nil, 1000, 10, 8); got != nil {
		t.Fatalf("expected nil tiles for empty bands")
	}
	// Single sparse full-frame shelf requires no tiling.
	if got := planTilesWithLimits([]shelfBand{{Box2D: [4]int{50, 50, 950, 950}, EstimatedBooks: 5}}, 1000, 12, 8); got != nil {
		t.Fatalf("expected nil tiles for sparse full-frame shelf, got %+v", got)
	}
	// Tiny degenerate band skipped.
	if got := planTilesWithLimits([]shelfBand{{Box2D: [4]int{10, 10, 20, 20}, EstimatedBooks: 5}}, 1000, 0, 0); len(got) != 0 {
		t.Fatalf("expected tiny band skipped, got %+v", got)
	}
	// Narrow image caps tile splits at 2 even for dense shelf.
	narrowTiles := planTilesWithLimits([]shelfBand{{Box2D: [4]int{100, 100, 500, 900}, EstimatedBooks: 40}}, 500, 10, 8)
	if len(narrowTiles) != 2 {
		t.Fatalf("expected narrow image capped at 2 tiles, got %d", len(narrowTiles))
	}
	// Wide dense shelf splits into >=3 tiles.
	wideTiles := planTilesWithLimits([]shelfBand{{Box2D: [4]int{100, 50, 500, 950}, EstimatedBooks: 40}}, 2000, 10, 8)
	if len(wideTiles) < 3 {
		t.Fatalf("expected wide dense shelf >= 3 tiles, got %d", len(wideTiles))
	}

	// evaluateCutProximity covers all four cut boundaries.
	tp := tilePlan{CutLeft: true, CutRight: true, CutTop: true, CutBottom: true}
	if touches, dist := evaluateCutProximity([4]int{200, 2, 700, 30}, tp); !touches || dist != 2 {
		t.Fatalf("expected left cut touch dist=2, got %v %d", touches, dist)
	}
	if touches, dist := evaluateCutProximity([4]int{200, 970, 700, 995}, tp); !touches || dist != 5 {
		t.Fatalf("expected right cut touch dist=5, got %v %d", touches, dist)
	}
	if touches, dist := evaluateCutProximity([4]int{3, 200, 60, 300}, tp); !touches || dist != 3 {
		t.Fatalf("expected top cut touch dist=3, got %v %d", touches, dist)
	}
	if touches, dist := evaluateCutProximity([4]int{940, 200, 994, 300}, tp); !touches || dist != 6 {
		t.Fatalf("expected bottom cut touch dist=6, got %v %d", touches, dist)
	}
	if touches, _ := evaluateCutProximity([4]int{200, 200, 700, 300}, tp); touches {
		t.Fatalf("expected interior box not to touch cut")
	}

	// Overlap / IoU / boxesSamePhysicalBook edge cases.
	if got := boxIoU([4]int{10, 10, 10, 20}, [4]int{0, 0, 100, 100}); got != 0 {
		t.Fatalf("expected 0 IoU for degenerate box, got %v", got)
	}
	if got := boxIoU([4]int{0, 0, 10, 10}, [4]int{20, 20, 30, 30}); got != 0 {
		t.Fatalf("expected 0 IoU for disjoint boxes, got %v", got)
	}
	if got := horizOverlapRatio([4]int{0, 10, 100, 10}, [4]int{0, 0, 100, 20}); got != 0 {
		t.Fatalf("expected 0 horizOverlapRatio for zero-width box, got %v", got)
	}
	if got := verticalOverlapRatio(10, 10, 0, 20); got != 0 {
		t.Fatalf("expected 0 verticalOverlapRatio for zero-height box, got %v", got)
	}

	detA := tileDetection{Book: DetectedBook{Title: "Dune", VolumeNumber: "1", Box2D: [4]int{100, 100, 500, 180}}}
	detB := tileDetection{Book: DetectedBook{Title: "Dune", VolumeNumber: "1", Box2D: [4]int{100, 210, 500, 290}}}
	if !boxesSamePhysicalBook(detA, detB) {
		t.Fatalf("expected same metadata nearby shifted boxes to match")
	}
	detC := tileDetection{Book: DetectedBook{Title: "Other", Box2D: [4]int{700, 100, 900, 180}}}
	if boxesSamePhysicalBook(detA, detC) {
		t.Fatalf("expected vertically disjoint boxes not to match")
	}

	sInterior := detectionScore(tileDetection{TouchesCut: false, InteriorMin: 100, Book: DetectedBook{Confidence: "high", SeriesName: "S", VolumeNumber: "1", Authors: "A"}})
	sCut := detectionScore(tileDetection{TouchesCut: true, InteriorMin: 5, Book: DetectedBook{Confidence: "low"}})
	if sInterior <= sCut {
		t.Fatalf("expected interior score (%d) > cut score (%d)", sInterior, sCut)
	}
}

func TestVisionCropScaleEXIFAndSortEdgesR128(t *testing.T) {
	// encodeJPEGNormalizedCrop error & upscale edges.
	if _, err := encodeJPEGNormalizedCrop(image.NewRGBA(image.Rect(0, 0, 0, 0)), [4]int{0, 0, 1000, 1000}, 100); err == nil {
		t.Fatalf("expected error on empty source image")
	}
	small := image.NewRGBA(image.Rect(0, 0, 50, 100))
	for y := 0; y < 100; y++ {
		for x := 0; x < 50; x++ {
			small.SetRGBA(x, y, color.RGBA{R: 120, G: 180, B: 220, A: 255})
		}
	}
	if _, err := encodeJPEGNormalizedCrop(small, [4]int{0, 0, 10, 10}, 100); err == nil {
		t.Fatalf("expected degenerate crop error")
	}
	if jpegBytes, err := encodeJPEGNormalizedCrop(small, [4]int{0, 0, 1000, 1000}, 200); err != nil || len(jpegBytes) == 0 {
		t.Fatalf("expected upscaled crop jpeg, got len=%d err=%v", len(jpegBytes), err)
	}

	// bilinearScale zero/negative dims return empty RGBA safely.
	if dst := bilinearScale(small, 0, 10); dst.Bounds().Dx() != 0 {
		t.Fatalf("expected 0-width image for zero dstW")
	}

	// decodeAndOrientImage rejects invalid bytes and decodes valid PNG.
	if _, _, _, err := decodeAndOrientImage([]byte("not-an-image")); err == nil {
		t.Fatalf("expected error on invalid image bytes")
	}
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, small); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	if _, fmtName, oriented, err := decodeAndOrientImage(pngBuf.Bytes()); err != nil || fmtName != "png" || oriented {
		t.Fatalf("unexpected PNG decode result: fmt=%q oriented=%v err=%v", fmtName, oriented, err)
	}

	// readJPEGEXIFOrientation & parseTIFFOrientation malformed inputs.
	if got := readJPEGEXIFOrientation([]byte{0x00, 0x01, 0x02, 0x03}); got != 1 {
		t.Fatalf("expected 1 for non-JPEG, got %d", got)
	}
	if got := readJPEGEXIFOrientation([]byte{0xFF, 0xD8, 0xFF, 0xFF, 0xD9, 0x00}); got != 1 {
		t.Fatalf("expected 1 for EOI with fill bytes, got %d", got)
	}
	if got := readJPEGEXIFOrientation([]byte{0xFF, 0xD8, 0xFF, 0xD0, 0xFF, 0xDA}); got != 1 {
		t.Fatalf("expected 1 for standalone marker + SOS, got %d", got)
	}
	if got := parseTIFFOrientation([]byte("short")); got != 1 {
		t.Fatalf("expected 1 for short TIFF, got %d", got)
	}
	if got := parseTIFFOrientation([]byte("XX\x00\x2a\x00\x00\x00\x08")); got != 1 {
		t.Fatalf("expected 1 for bad byte order, got %d", got)
	}
	badMagic := []byte{'I', 'I', 0x29, 0x00, 0x08, 0x00, 0x00, 0x00}
	if got := parseTIFFOrientation(badMagic); got != 1 {
		t.Fatalf("expected 1 for bad TIFF magic, got %d", got)
	}
	outOfRange := make([]byte, 8+2+12)
	outOfRange[0], outOfRange[1] = 'M', 'M'
	binary.BigEndian.PutUint16(outOfRange[2:4], 42)
	binary.BigEndian.PutUint32(outOfRange[4:8], 8)
	binary.BigEndian.PutUint16(outOfRange[8:10], 1)
	binary.BigEndian.PutUint16(outOfRange[10:12], 0x0112)
	binary.BigEndian.PutUint16(outOfRange[12:14], 3)
	binary.BigEndian.PutUint32(outOfRange[14:18], 1)
	binary.BigEndian.PutUint16(outOfRange[18:20], 99)
	if got := parseTIFFOrientation(outOfRange); got != 1 {
		t.Fatalf("expected 1 for out-of-range orientation, got %d", got)
	}

	// SortBooksByShelf handles 0, 1, and multi-row tie breaking.
	SortBooksByShelf(nil)
	single := []DetectedBook{{Title: "Only", Box2D: [4]int{10, 10, 50, 50}}}
	SortBooksByShelf(single)
	multi := []DetectedBook{
		{Title: "Row2Right", Box2D: [4]int{500, 300, 800, 350}},
		{Title: "Row1Right", Box2D: [4]int{100, 200, 400, 250}},
		{Title: "Row1Left", Box2D: [4]int{100, 50, 400, 100}},
		{Title: "Row2Left", Box2D: [4]int{500, 50, 800, 100}},
	}
	SortBooksByShelf(multi)
	if multi[0].Title != "Row1Left" || multi[1].Title != "Row1Right" || multi[2].Title != "Row2Left" || multi[3].Title != "Row2Right" {
		t.Fatalf("unexpected shelf sort order: %+v", multi)
	}

	// isPlaceholderTitle edge cases.
	for _, raw := range []string{"", "   ", "[illegible]", "unknown", "unreadable title"} {
		if !isPlaceholderTitle(DetectedBook{Title: raw}) {
			t.Errorf("expected placeholder for %q", raw)
		}
	}
	if isPlaceholderTitle(DetectedBook{Title: "Foundation"}) {
		t.Fatalf("expected real title not to be flagged as placeholder")
	}
}

func TestVisionGeminiConfigTriageAndBatchRaceR128(t *testing.T) {
	// Nil receiver guards across analyzer entry points.
	var nilG *GeminiAnalyzer
	nilG.ApplyConfig(config.Config{})
	if _, err := nilG.resolveTarget(""); !errors.Is(err, ErrMissingAPIKey) {
		t.Fatalf("expected ErrMissingAPIKey on nil resolveTarget, got %v", err)
	}
	if _, err := nilG.AnalyzeBookshelf(context.Background(), nil, "image/jpeg", "", "", ""); !errors.Is(err, ErrMissingAPIKey) {
		t.Fatalf("expected ErrMissingAPIKey on nil AnalyzeBookshelf")
	}
	if _, err := nilG.AnalyzeBookshelfWithProgress(context.Background(), nil, "image/jpeg", "", "", "", nil); !errors.Is(err, ErrMissingAPIKey) {
		t.Fatalf("expected ErrMissingAPIKey on nil AnalyzeBookshelfWithProgress")
	}
	if _, err := nilG.IdentifySingleItem(context.Background(), nil, "image/jpeg", "", ""); !errors.Is(err, ErrMissingAPIKey) {
		t.Fatalf("expected ErrMissingAPIKey on nil IdentifySingleItem")
	}
	if _, err := nilG.IdentifySingleItemDetailed(context.Background(), nil, "image/jpeg", "", ""); !errors.Is(err, ErrMissingAPIKey) {
		t.Fatalf("expected ErrMissingAPIKey on nil IdentifySingleItemDetailed")
	}
	if _, err := nilG.TriageSingleItem(context.Background(), nil, "image/jpeg", ""); !errors.Is(err, ErrMissingAPIKey) {
		t.Fatalf("expected ErrMissingAPIKey on nil TriageSingleItem")
	}
	if _, err := nilG.TriageImage(context.Background(), nil, "image/jpeg", ""); !errors.Is(err, ErrMissingAPIKey) {
		t.Fatalf("expected ErrMissingAPIKey on nil TriageImage")
	}

	g := &GeminiAnalyzer{DefaultAPIKey: "dummy-vision-key"}
	g.ApplyConfig(config.Config{VisionTileMaxRetries: 0})
	if g.TileMaxRetries != -1 {
		t.Fatalf("expected TileMaxRetries -1 when config is 0, got %d", g.TileMaxRetries)
	}
	target, err := g.resolveTarget("")
	if err != nil || !target.IsAIStudio() {
		t.Fatalf("expected DefaultAPIKey fallback target, got %+v err=%v", target, err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := g.TriageSingleItem(canceledCtx, nil, "image/jpeg", ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from TriageSingleItem, got %v", err)
	}
	if _, err := g.TriageImage(canceledCtx, nil, "image/jpeg", ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from TriageImage, got %v", err)
	}

	// probeModel with nil ctx against local httptest server.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"bad key"}}`))
	}))
	defer srv.Close()
	code, _, err := probeModel(nil, srv.Client(), srv.URL, "dummy-probe-key", "test-model")
	if err != nil || code != http.StatusUnauthorized {
		t.Fatalf("unexpected probeModel result: code=%d err=%v", code, err)
	}
	if errCode, _ := classifyProbeError(http.StatusUnauthorized, `{"error":{"message":"api_key_invalid"}}`); errCode != "INVALID_KEY" {
		t.Fatalf("expected INVALID_KEY, got %s", errCode)
	}

	// RunBatchExtraction with concurrent workers, sleep hook error, parse error isolation, and race check.
	var calls atomic.Int32
	items := []BatchItemRequest{
		{ID: "ok-1"},
		{ID: "bad-json"},
		{ID: "sleep-err"},
		{ID: "ok-2"},
	}
	transientErr := errors.New("transient batch error")
	sleepErr := errors.New("injected sleep failure")
	summary := RunBatchExtraction(nil, items, func(_ context.Context, it BatchItemRequest) (string, error) {
		calls.Add(1)
		switch it.ID {
		case "bad-json":
			return "{not valid json", nil
		case "sleep-err":
			return "", transientErr
		default:
			return `{"items":[{"title":"Book ` + it.ID + `","confidence":"high","box_2d":[100,100,500,200]}]}`, nil
		}
	}, BatchOptions{
		MaxAttempts: 2,
		MaxWorkers:  3,
		BaseDelay:   time.Millisecond,
		MaxDelay:    2 * time.Millisecond,
		IsRetryable: func(_ context.Context, err error) bool {
			return errors.Is(err, transientErr)
		},
		Sleep: func(_ context.Context, _ time.Duration) error {
			return sleepErr
		},
	})
	if summary.SucceededItems != 2 || summary.FailedItems != 2 || !summary.PartialFailure {
		t.Fatalf("unexpected batch extraction summary: %+v", summary)
	}
	if !errors.Is(summary.Results[2].Err, sleepErr) {
		t.Fatalf("expected injected sleep error on item 2, got %v", summary.Results[2].Err)
	}
	// Ensure aiclient import stays referenced for target equality check.
	if target == (aiclient.Target{}) {
		t.Fatalf("unexpected zero target")
	}
}

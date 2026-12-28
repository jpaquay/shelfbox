package vision

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"hash/crc32"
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
	"google.golang.org/genai/interactions/models/apierrors"
	"google.golang.org/genai/interactions/models/interactions"
)

func TestParseAndSortShelfResponse(t *testing.T) {
	raw := "```json\n" + `{
		"items": [
			{"box_2d": [520, 400, 920, 460], "title": "Bottom Right", "item_type": "book", "confidence": "high"},
			{"box_2d": [-10, 300, 410, 360], "title": "Top Right", "item_type": "comic", "confidence": "high"},
			{"box_2d": [50, 100, 420, 150], "title": "Top Left", "series_name": "Astérix", "volume_number": "1", "item_type": "comic", "confidence": "high"},
			{"box_2d": [510, 120, 910, 190], "title": "Bottom Left", "item_type": "book", "confidence": "medium"},
			{"box_2d": [100, 100, 100, 200], "title": "Degenerate", "item_type": "book", "confidence": "low"}
		]
	}` + "\n```"

	items, err := ParseAndSortShelfResponse(raw)
	if err != nil {
		t.Fatalf("ParseAndSortShelfResponse failed: %v", err)
	}
	if len(items) != 4 {
		t.Fatalf("expected 4 valid items, got %d", len(items))
	}

	expectedOrder := []string{"Top Left", "Top Right", "Bottom Left", "Bottom Right"}
	for i, exp := range expectedOrder {
		if items[i].Title != exp {
			t.Fatalf("index %d: expected %q, got %q", i, exp, items[i].Title)
		}
	}
	if items[1].Box2D[0] != 0 {
		t.Fatalf("expected negative ymin clamped to 0, got %d", items[1].Box2D[0])
	}
}

func TestFullBookcaseThreeTierOrderingAndIoUDedup(t *testing.T) {
	raw := `{
		"items": [
			{"box_2d": [705, 500, 950, 560], "title": "Row3-B", "item_type": "book", "confidence": "high"},
			{"box_2d": [365, 110, 620, 170], "title": "Row2-A", "item_type": "comic", "confidence": "high"},
			{"box_2d": [60, 420, 310, 480], "title": "Row1-B", "item_type": "comic", "confidence": "high"},
			{"box_2d": [45, 100, 295, 160], "title": "Row1-A", "item_type": "comic", "confidence": "high"},
			{"box_2d": [47, 102, 294, 159], "title": "Row1-A", "item_type": "comic", "confidence": "high"},
			{"box_2d": [690, 120, 940, 180], "title": "Row3-A", "item_type": "book", "confidence": "medium"},
			{"box_2d": [380, 450, 635, 510], "title": "Row2-B", "item_type": "comic", "confidence": "high"}
		]
	}`

	items, err := ParseAndSortShelfResponse(raw)
	if err != nil {
		t.Fatalf("ParseAndSortShelfResponse failed: %v", err)
	}
	expected := []string{"Row1-A", "Row1-B", "Row2-A", "Row2-B", "Row3-A", "Row3-B"}
	if len(items) != len(expected) {
		t.Fatalf("expected %d deduped items, got %d (%+v)", len(expected), len(items), items)
	}
	for i, exp := range expected {
		if items[i].Title != exp {
			t.Fatalf("index %d: expected %q, got %q", i, exp, items[i].Title)
		}
	}
}

func TestResolutionForMode(t *testing.T) {
	if got := resolutionForMode(ScanModeFullShelf); got != interactions.MediaResolutionUltraHigh {
		t.Fatalf("expected ultra_high for full_shelf, got %v", got)
	}
	if got := resolutionForMode(""); got != interactions.MediaResolutionHigh {
		t.Fatalf("expected high for default (single_shelf) mode, got %v", got)
	}
	if got := resolutionForMode(ScanModeSingleShelf); got != interactions.MediaResolutionHigh {
		t.Fatalf("expected high for single_shelf, got %v", got)
	}

	g := NewGeminiAnalyzer("", "")
	g.ApplyConfig(config.Config{
		DefaultScanMode:             config.ScanModeFullShelf,
		VisionSingleShelfResolution: config.MediaResolutionMedium,
		VisionFullShelfResolution:   config.MediaResolutionHigh,
	})
	if got := g.resolutionForMode(""); got != interactions.MediaResolutionHigh {
		t.Fatalf("expected configured full_shelf resolution high, got %v", got)
	}
	if got := g.resolutionForMode(ScanModeSingleShelf); got != interactions.MediaResolutionMedium {
		t.Fatalf("expected configured single_shelf resolution medium, got %v", got)
	}
}

func TestSanitizeISBN(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"978-2-205-05491-0", "9782205054910"},
		{"9782877642576", "9782877642576"},
		{"9782205054911", ""},           // invalid ISBN-13 check digit
		{"2-205-05491-0", "2205054910"}, // valid ISBN-10
		{"2-205-05491-1", ""},           // invalid ISBN-10 check digit
		{"0306406152", "0306406152"},
		{"043942089X", "043942089X"},
		{"1234567890123", ""}, // non-978/979 prefix
		{"", ""},
	}
	for _, tc := range cases {
		if got := SanitizeISBN(tc.in); got != tc.want {
			t.Errorf("SanitizeISBN(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestNormalizeAndDeduplicateAcrossScans(t *testing.T) {
	if got := NormalizeText("L'Arabe du futur — Édition"); got != "l arabe du futur edition" {
		t.Fatalf("NormalizeText got %q", got)
	}
	if got := NormalizeVolume("Tome IV"); got != "4" {
		t.Fatalf("NormalizeVolume Tome IV got %q", got)
	}
	if got := NormalizeVolume("Intégrale 1/2"); got != "integrale-1-2" {
		t.Fatalf("NormalizeVolume Intégrale got %q", got)
	}

	in := []DetectedBook{
		{Title: "Black Op - Tome 1", SeriesName: "Black Op", VolumeNumber: "1", ISBN: "978-2-205-05491-0"},
		{Title: "Black Op Tome 1", SeriesName: "Black Op", VolumeNumber: "01"}, // duplicate across scans
		{Title: "Black Op - Tome 3", SeriesName: "Black Op", VolumeNumber: "3"},
		{Title: "Le Manuscrit", SeriesName: "Le Décalogue", VolumeNumber: "I"},
		{Title: "Le Manuscrit", SeriesName: "Le Decalogue", VolumeNumber: "1"}, // Roman I == 1
	}
	out := DeduplicateAcrossScans(in)
	if len(out) != 3 {
		t.Fatalf("expected 3 deduped items, got %d (%+v)", len(out), out)
	}
	if out[0].ISBN != "9782205054910" {
		t.Fatalf("expected sanitized ISBN preserved, got %q", out[0].ISBN)
	}
}

func TestPlanTilesAndReproject(t *testing.T) {
	// Sparse full-frame shelf needs no tiling.
	if tiles := planTiles([]shelfBand{{Box2D: [4]int{50, 40, 950, 960}, EstimatedBooks: 15, Visibility: "full"}}, 1024); tiles != nil {
		t.Fatalf("expected nil tiles for single sparse shelf, got %d", len(tiles))
	}

	// Narrow portrait image (577px) keeps <= 2 horizontal splits per shelf row.
	narrowBands := []shelfBand{{Box2D: [4]int{20, 10, 270, 990}, EstimatedBooks: 45, Visibility: "full"}}
	narrowTiles := planTiles(narrowBands, 577)
	if len(narrowTiles) != 2 {
		t.Fatalf("expected 2 tiles for narrow dense row, got %d", len(narrowTiles))
	}

	// Wide landscape single shelf (1024px, 65 books) splits into 3 overlapping tiles.
	wideBands := []shelfBand{{Box2D: [4]int{150, 20, 850, 980}, EstimatedBooks: 65, Visibility: "full"}}
	wideTiles := planTiles(wideBands, 1024)
	if len(wideTiles) < 3 {
		t.Fatalf("expected >=3 tiles for wide 65-book shelf, got %d", len(wideTiles))
	}

	box := reprojectBox([4]int{0, 500, 1000, 1000}, [4]int{100, 200, 500, 600})
	if box != [4]int{100, 400, 500, 600} {
		t.Fatalf("unexpected reprojected box: %v", box)
	}
}

func TestMergeTileDetectionsPreservesSameTileDupesAndPrunesSlivers(t *testing.T) {
	t0 := tilePlan{Index: 0, Box2D: [4]int{0, 0, 1000, 600}, CutRight: true}
	t1 := tilePlan{Index: 1, Box2D: [4]int{0, 400, 1000, 1000}, CutLeft: true}

	dets := []tileDetection{
		// Same-tile physical duplicate copies side-by-side -> MUST BOTH be kept.
		{Book: DetectedBook{Title: "Chansons d'Édith Piaf", Box2D: [4]int{100, 100, 800, 130}, Confidence: "high"}, Tile: t0, LocalBox: [4]int{100, 167, 800, 217}, InteriorMin: 300},
		{Book: DetectedBook{Title: "Chansons d'Édith Piaf", Box2D: [4]int{100, 132, 800, 162}, Confidence: "high"}, Tile: t0, LocalBox: [4]int{100, 220, 800, 270}, InteriorMin: 300},
		// Cut-edge sliver in tile 0 covered cleanly in tile 1 interior -> sliver dropped.
		{Book: DetectedBook{Title: "Perp...", Box2D: [4]int{100, 588, 800, 600}, Confidence: "low"}, Tile: t0, LocalBox: [4]int{100, 980, 800, 1000}, TouchesCut: true, InteriorMin: 0},
		{Book: DetectedBook{Title: "Perpendiculaire au soleil", Box2D: [4]int{100, 575, 800, 630}, Confidence: "high"}, Tile: t1, LocalBox: [4]int{100, 292, 800, 383}, InteriorMin: 292},
		// Overlap-zone duplicate detected in both tiles -> merged into 1.
		{Book: DetectedBook{Title: "Lanfeust 1", SeriesName: "Lanfeust de Troy", VolumeNumber: "1", Box2D: [4]int{100, 460, 800, 480}, Confidence: "medium"}, Tile: t0, LocalBox: [4]int{100, 767, 800, 800}, InteriorMin: 200},
		{Book: DetectedBook{Title: "L'Ivoire du Magohamoth", SeriesName: "Lanfeust de Troy", VolumeNumber: "1", Box2D: [4]int{100, 462, 800, 482}, Confidence: "high"}, Tile: t1, LocalBox: [4]int{100, 103, 800, 137}, InteriorMin: 103},
	}

	merged := mergeTileDetections(dets)
	if len(merged) != 4 {
		t.Fatalf("expected 4 merged books (2 Edith Piaf + Perpendiculaire + Lanfeust 1), got %d: %+v", len(merged), merged)
	}
	if merged[2].Title != "L'Ivoire du Magohamoth" || merged[3].Title != "Perpendiculaire au soleil" {
		t.Fatalf("unexpected merged order/titles: %+v", merged)
	}
}

func TestPlaceholderFilteringAndTruncatedRecovery(t *testing.T) {
	truncated := `{"items":[
		{"box_2d":[10,10,200,50],"title":"Unknown","item_type":"book","confidence":"low"},
		{"box_2d":[10,55,200,90],"title":"[illegible white spine]","series_name":"Astérix","volume_number":"38","item_type":"comic","confidence":"medium"},
		{"box_2d":[10,95,200,140],"title":"Blacksad - Quelque part entre les ombres","series_name":"Blacksad","volume_number":"1","isbn":"invalid-999","item_type":"comic","confidence":"high"},
		{"box_2d":[10,145,200,180],"title":"Truncated string never closes`

	items, err := ParseAndSortShelfResponse(truncated)
	if err != nil {
		t.Fatalf("expected truncated recovery to succeed, got %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 recovered valid items (skipping Unknown placeholder), got %d: %+v", len(items), items)
	}
	if items[0].Title != "Astérix #38" {
		t.Fatalf("expected series+vol fallback title, got %q", items[0].Title)
	}
	if items[1].ISBN != "" {
		t.Fatalf("expected invalid ISBN stripped, got %q", items[1].ISBN)
	}
}

func TestPlanFromTriageRoutes(t *testing.T) {
	// 1. not_books
	_, route, _, skip1, _ := planFromTriage(&ScanTriage{ContainsBooksProb: 0.08}, 1024, ScanModeFullShelf, "gemini-4-neon")
	if route != "not_books" || !skip1 {
		t.Fatalf("expected not_books skipPass1, got route=%q skip=%v", route, skip1)
	}

	// 2. single_item
	_, route, _, skip1, directSingle := planFromTriage(&ScanTriage{
		ContainsBooksProb: 0.99,
		ShotType:          "single_item",
		ShotConfidence:    0.92,
		DensityScore:      0.2,
	}, 1024, ScanModeFullShelf, "gemini-4-neon")
	if route != "single_item" || !skip1 || !directSingle {
		t.Fatalf("expected single_item fast-path, got route=%q skip=%v direct=%v", route, skip1, directSingle)
	}

	// 3. decision_fast_shelf -> Helium
	bands, route, reader, skip1, _ := planFromTriage(&ScanTriage{
		ContainsBooksProb: 0.99,
		ShotType:          "dense_single_shelf",
		ShotConfidence:    0.88,
		DensityScore:      1.74,
		HasNarrowSpines:   0.48,
		HasGlare:          0.11,
		MainShelfTop:      "y150",
		MainShelfTopConf:  0.80,
		MainShelfBottom:   "y800",
		MainShelfBotConf:  0.85,
		RecommendedTiles:  2,
	}, 1024, ScanModeFullShelf, "gemini-4-neon")
	if route != "decision_fast_shelf" || reader != "gemini-4-helium" || !skip1 || len(bands) != 1 {
		t.Fatalf("expected decision_fast_shelf helium, got route=%q reader=%q skip=%v bands=%d", route, reader, skip1, len(bands))
	}

	// 4. decision_single_shelf with secondary lower & upper readable shelves
	bands, route, reader, skip1, _ = planFromTriage(&ScanTriage{
		ContainsBooksProb:  0.99,
		ShotType:           "dense_single_shelf",
		ShotConfidence:     0.85,
		DensityScore:       4.2,
		HasNarrowSpines:    0.85,
		MainShelfTop:       "y150",
		MainShelfTopConf:   0.85,
		MainShelfBottom:    "y700",
		MainShelfBotConf:   0.92,
		UpperShelfReadable: 0.90,
		LowerShelfReadable: 0.87,
		RecommendedTiles:   3,
	}, 1024, ScanModeFullShelf, "gemini-4-neon")
	if route != "decision_single_shelf" || reader != "gemini-4-neon" || !skip1 || len(bands) != 3 {
		t.Fatalf("expected decision_single_shelf with 3 bands, got route=%q reader=%q skip=%v bands=%d", route, reader, skip1, len(bands))
	}

	// 5. decision_multi_tier -> 4 uniform bands skipping Pass 1
	bands, route, reader, skip1, _ = planFromTriage(&ScanTriage{
		ContainsBooksProb: 0.99,
		ShotType:          "multi_shelf_bookcase",
		ShotConfidence:    0.96,
		ShelfTiers:        4,
		TiersConfidence:   0.92,
		DensityScore:      4.67,
		MainShelfTop:      "multi",
		MainShelfBottom:   "multi",
	}, 577, ScanModeFullShelf, "gemini-4-neon")
	if route != "decision_multi_tier" || reader != "gemini-4-neon" || !skip1 || len(bands) != 4 {
		t.Fatalf("expected decision_multi_tier 4 bands, got route=%q reader=%q skip=%v bands=%d", route, reader, skip1, len(bands))
	}

	// 6. layout_fallback when triage nil or uncertain
	_, route, reader, skip1, _ = planFromTriage(nil, 1024, ScanModeFullShelf, "gemini-4-neon")
	if route != "layout_fallback" || reader != "gemini-4-neon" || skip1 {
		t.Fatalf("expected layout_fallback on nil triage, got route=%q skip=%v", route, skip1)
	}
}

func TestBuildAdaptiveTilePrompt(t *testing.T) {
	p := buildAdaptiveTilePrompt(&ScanTriage{
		PrimaryMedia: "manga",
		HasFoliage:   0.85,
		HasGlare:     0.65,
		HasClutter:   0.90,
	})
	for _, want := range []string{"Manga", "Foliage occlusion", "Light glare", "Non-book clutter"} {
		if !strings.Contains(p, want) {
			t.Errorf("expected adaptive prompt to contain %q", want)
		}
	}
}

func TestEvalHarnessHelpers(t *testing.T) {
	if got := classifyOrientation(1600, 900); got != "landscape" {
		t.Errorf("expected landscape, got %q", got)
	}
	if got := classifyOrientation(577, 1024); got != "portrait" {
		t.Errorf("expected portrait, got %q", got)
	}
	if got := classifyOrientation(1000, 1000); got != "square" {
		t.Errorf("expected square, got %q", got)
	}
	if got := classifyOrientation(0, 1000); got != "" {
		t.Errorf("expected empty orientation for zero width, got %q", got)
	}

	books := []DetectedBook{
		{Title: "No ISBN", ISBN: ""},
		{Title: "Valid ISBN-13", ISBN: "978-2-205-00123-5"},
		{Title: "Invalid ISBN", ISBN: "978-0-000-00000-0"},
		{Title: "Junk ISBN", ISBN: "not-an-isbn"},
	}
	if got := countInvalidISBNs(books); got != 2 {
		t.Fatalf("expected 2 invalid ISBNs, got %d", got)
	}

	allRuns := []evalPhotoResult{
		{ID: "shelf_a", Run: 1, ImageWidth: 1600, ImageHeight: 900, Orientation: "landscape", DurationSec: 4.0, Count: 42, InvalidISBNs: 0},
		{ID: "shelf_b", Run: 1, ImageWidth: 577, ImageHeight: 1024, Orientation: "portrait", DurationSec: 8.0, Count: 50, InvalidISBNs: 1},
		{ID: "shelf_a", Run: 2, ImageWidth: 1600, ImageHeight: 900, Orientation: "landscape", DurationSec: 6.0, Count: 48, InvalidISBNs: 0},
		{ID: "shelf_b", Run: 2, ImageWidth: 577, ImageHeight: 1024, Orientation: "portrait", DurationSec: 10.0, Count: 36, InvalidISBNs: 0, Error: "timeout"},
	}
	summary := summarizeEvalVariance(allRuns)
	if len(summary) != 2 {
		t.Fatalf("expected 2 summary entries, got %d", len(summary))
	}
	if summary[0].ID != "shelf_a" || summary[0].MinCount != 42 || summary[0].MaxCount != 48 || summary[0].CountDelta != 6 || summary[0].MeanDurationSec != 5.0 || summary[0].InvalidISBNs != 0 || summary[0].Errors != 0 {
		t.Fatalf("unexpected summary[0]: %+v", summary[0])
	}
	if summary[1].ID != "shelf_b" || summary[1].MinCount != 36 || summary[1].MaxCount != 50 || summary[1].CountDelta != 14 || summary[1].MeanDurationSec != 9.0 || summary[1].InvalidISBNs != 1 || summary[1].Errors != 1 {
		t.Fatalf("unexpected summary[1]: %+v", summary[1])
	}
}

func TestGeminiAnalyzerTargetAndClientReuse(t *testing.T) {
	// Default model aligns with config.DefaultVisionModel.
	a := NewGeminiAnalyzer("", "")
	if a.DefaultModel != config.DefaultVisionModel {
		t.Fatalf("expected default model %q, got %q", config.DefaultVisionModel, a.DefaultModel)
	}
	if _, err := a.resolveTarget(""); !errors.Is(err, ErrMissingAPIKey) {
		t.Fatalf("expected ErrMissingAPIKey when unconfigured, got %v", err)
	}

	// Vertex server target with BYOK AI Studio override.
	vTarget := aiclient.ForVertex("my-gcp-project", "europe-west4")
	va := NewGeminiAnalyzerWithTarget(vTarget, "")
	resolvedServer, err := va.resolveTarget("")
	if err != nil || !resolvedServer.IsVertex() || resolvedServer.Project != "my-gcp-project" || resolvedServer.Location != "europe-west4" {
		t.Fatalf("expected Vertex server target, got %+v err=%v", resolvedServer, err)
	}
	resolvedBYOK, err := va.resolveTarget("AIzaSyTestKey123456789012345678901234")
	if err != nil || !resolvedBYOK.IsAIStudio() || resolvedBYOK.APIKey != "AIzaSyTestKey123456789012345678901234" {
		t.Fatalf("expected BYOK AI Studio target override, got %+v err=%v", resolvedBYOK, err)
	}

	// Client reuse per (target, apiVersion).
	var factoryCalls atomic.Int32
	va.clientFactory = func(_ context.Context, target aiclient.Target, opts ...genai.HTTPOptions) (*genai.Client, error) {
		factoryCalls.Add(1)
		return &genai.Client{}, nil
	}
	k1 := aiclient.ForAPIKey("AIzaSyKeyOne00000000000000000000000000")
	k2 := aiclient.ForAPIKey("AIzaSyKeyTwo00000000000000000000000000")

	c1, err := va.getClient(k1, "")
	if err != nil {
		t.Fatalf("getClient k1: %v", err)
	}
	c2, err := va.getClient(k1, "")
	if err != nil {
		t.Fatalf("getClient k1 repeat: %v", err)
	}
	if c1 != c2 {
		t.Fatal("expected cached client pointer to be reused for identical key and API version")
	}
	c3, err := va.getClient(k2, "")
	if err != nil || c3 == c1 {
		t.Fatalf("expected distinct client for different API key, err=%v", err)
	}
	c4, err := va.getClient(k1, "v1beta")
	if err != nil || c4 == c1 {
		t.Fatalf("expected distinct client for different API version, err=%v", err)
	}
	if got := factoryCalls.Load(); got != 3 {
		t.Fatalf("expected 3 factory calls (1 cached hit), got %d", got)
	}
}

func makeJPEGWithEXIFOrientation(t *testing.T, img image.Image, orient uint16, littleEndian bool) []byte {
	t.Helper()
	var rawBuf bytes.Buffer
	if err := jpeg.Encode(&rawBuf, img, &jpeg.Options{Quality: 100}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	raw := rawBuf.Bytes()
	if len(raw) < 2 || raw[0] != 0xFF || raw[1] != 0xD8 {
		t.Fatal("invalid jpeg SOI")
	}

	var bo binary.ByteOrder = binary.BigEndian
	hdr := []byte{'M', 'M'}
	if littleEndian {
		bo = binary.LittleEndian
		hdr = []byte{'I', 'I'}
	}
	tiff := make([]byte, 8+2+12+4)
	copy(tiff[0:2], hdr)
	bo.PutUint16(tiff[2:4], 42)
	bo.PutUint32(tiff[4:8], 8) // IFD0 offset
	bo.PutUint16(tiff[8:10], 1)
	bo.PutUint16(tiff[10:12], 0x0112) // Orientation tag
	bo.PutUint16(tiff[12:14], 3)      // SHORT
	bo.PutUint32(tiff[14:18], 1)      // count
	bo.PutUint16(tiff[18:20], orient)
	bo.PutUint32(tiff[22:26], 0) // next IFD

	payload := append([]byte("Exif\x00\x00"), tiff...)
	segLen := uint16(len(payload) + 2)
	var out bytes.Buffer
	out.Write(raw[:2])
	out.Write([]byte{0xFF, 0xE1, byte(segLen >> 8), byte(segLen)})
	out.Write(payload)
	out.Write(raw[2:])
	return out.Bytes()
}

func TestEXIFOrientationAndWebPDecode(t *testing.T) {
	// 32x16 asymmetric image (large enough to avoid JPEG 4:2:0 8x8 chroma subsampling bleed):
	// top-left 16x8 quadrant is red, rest is blue.
	src := image.NewRGBA(image.Rect(0, 0, 32, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 32; x++ {
			if x < 16 && y < 8 {
				src.SetRGBA(x, y, color.RGBA{R: 255, G: 0, B: 0, A: 255})
			} else {
				src.SetRGBA(x, y, color.RGBA{R: 0, G: 0, B: 255, A: 255})
			}
		}
	}

	for _, le := range []bool{true, false} {
		jpg6 := makeJPEGWithEXIFOrientation(t, src, 6, le) // Rotate 90 CW: 32x16 -> 16x32, top-left quadrant -> top-right (x=8..15, y=0..15)
		if got := readJPEGEXIFOrientation(jpg6); got != 6 {
			t.Fatalf("littleEndian=%v: expected EXIF orientation 6, got %d", le, got)
		}
		img, format, oriented, err := decodeAndOrientImage(jpg6)
		if err != nil || format != "jpeg" || !oriented {
			t.Fatalf("decodeAndOrientImage(6) failed: format=%q oriented=%v err=%v", format, oriented, err)
		}
		if img.Bounds().Dx() != 16 || img.Bounds().Dy() != 32 {
			t.Fatalf("expected rotated 16x32 bounds, got %v", img.Bounds())
		}
		r, _, b, _ := img.At(12, 4).RGBA()
		if r>>8 < 200 || b>>8 > 50 {
			t.Fatalf("expected red quadrant rotated to (12,4), got r=%d b=%d", r>>8, b>>8)
		}
	}

	// Orientation 8 (Rotate 270 CW / 90 CCW): 32x16 -> 16x32, top-left quadrant -> bottom-left (x=0..7, y=16..31)
	jpg8 := makeJPEGWithEXIFOrientation(t, src, 8, true)
	img8, _, oriented8, err := decodeAndOrientImage(jpg8)
	if err != nil || !oriented8 || img8.Bounds().Dx() != 16 || img8.Bounds().Dy() != 32 {
		t.Fatalf("orientation 8 failed: bounds=%v oriented=%v err=%v", img8.Bounds(), oriented8, err)
	}
	r8, _, b8, _ := img8.At(4, 24).RGBA()
	if r8>>8 < 200 || b8>>8 > 50 {
		t.Fatalf("expected red quadrant rotated to (4,24), got r=%d b=%d", r8>>8, b8>>8)
	}

	// Malformed EXIF safely falls back to orientation 1.
	if got := readJPEGEXIFOrientation([]byte{0xFF, 0xD8, 0xFF, 0xE1, 0x00, 0x08, 'E', 'x', 'i', 'f'}); got != 1 {
		t.Fatalf("expected malformed EXIF to return 1, got %d", got)
	}

	// Valid 1x1 lossless WebP decoded via golang.org/x/image/webp.
	webpB64 := "UklGRh4AAABXRUJQVlA4TBEAAAAvAAAAAAfQ//73v/+BiOh/AAA="
	webpBytes, err := base64.StdEncoding.DecodeString(webpB64)
	if err != nil {
		t.Fatalf("decode webp fixture: %v", err)
	}
	wImg, wFmt, wOrient, wErr := decodeAndOrientImage(webpBytes)
	if wErr != nil || wFmt != "webp" || wOrient || wImg.Bounds().Dx() != 1 || wImg.Bounds().Dy() != 1 {
		t.Fatalf("expected 1x1 webp decode, got fmt=%q orient=%v bounds=%v err=%v", wFmt, wOrient, wImg.Bounds(), wErr)
	}
}

func TestTileRetryBackoffTimeoutAndPartialFailureTelemetry(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 1000, 400))
	tiles := []tilePlan{
		{Index: 0, Box2D: [4]int{0, 0, 1000, 600}, CutRight: true},
		{Index: 1, Box2D: [4]int{0, 400, 1000, 1000}, CutLeft: true},
	}

	var tile0Calls atomic.Int32
	var tile1Calls atomic.Int32

	analyzer := NewGeminiAnalyzer("AIzaSyTestKey123456789012345678901234", config.DefaultVisionModel)
	analyzer.TileTimeout = 40 * time.Millisecond
	analyzer.TileMaxRetries = 2
	analyzer.TileRetryBaseDelay = 5 * time.Millisecond

	// Distinguish tile 0 vs tile 1 using unique pixel color in each half of img.
	for y := 0; y < 400; y++ {
		for x := 0; x < 400; x++ {
			img.SetRGBA(x, y, color.RGBA{R: 250, G: 10, B: 10, A: 255})
		}
		for x := 600; x < 1000; x++ {
			img.SetRGBA(x, y, color.RGBA{R: 10, G: 10, B: 250, A: 255})
		}
	}

	analyzer.runTileFunc = func(ctx context.Context, _ string, cropBytes []byte, _, _ string) (string, error) {
		decoded, err := jpeg.Decode(bytes.NewReader(cropBytes))
		if err != nil {
			return "", err
		}
		r, _, b, _ := decoded.At(5, 5).RGBA()
		isTile0 := r > b
		if isTile0 {
			n := tile0Calls.Add(1)
			if n == 1 {
				return "", &apierrors.APIError{StatusCode: http.StatusTooManyRequests, Message: "rate limited"}
			}
			if n == 2 {
				return "", &apierrors.APIError{StatusCode: http.StatusServiceUnavailable, Message: "unavailable"}
			}
			return `{"items":[{"box_2d":[50,100,950,220],"title":"Astérix le Gaulois","series_name":"Astérix","volume_number":"1","item_type":"comic","confidence":"high"}]}`, nil
		}
		// Tile 1 simulates hanging past per-tile timeout on every attempt.
		tile1Calls.Add(1)
		<-ctx.Done()
		return "", ctx.Err()
	}

	triage := &ScanTriage{Route: "decision_single_shelf"}
	res, err := analyzer.runTiledAnalysis(context.Background(), img, tiles, triage, nil, "image/jpeg", "", config.DefaultVisionModel, ScanModeFullShelf, interactions.MediaResolutionUltraHigh, nil)
	if err != nil {
		t.Fatalf("expected partial success instead of fatal error, got: %v", err)
	}
	if len(res.Books) != 1 || res.Books[0].Title != "Astérix le Gaulois" {
		t.Fatalf("expected 1 book from retried tile 0, got %+v", res.Books)
	}
	if tile0Calls.Load() != 3 {
		t.Fatalf("expected tile 0 to retry 429 and 503 then succeed on attempt 3, got %d calls", tile0Calls.Load())
	}
	if tile1Calls.Load() != 3 {
		t.Fatalf("expected tile 1 to exhaust 3 attempts (initial + 2 retries), got %d calls", tile1Calls.Load())
	}
	if res.TileCount != 2 || res.FailedTiles != 1 || !res.PartialFailure || res.TileRetries != 4 {
		t.Fatalf("unexpected ScanResult telemetry: tileCount=%d failed=%d partial=%v retries=%d",
			res.TileCount, res.FailedTiles, res.PartialFailure, res.TileRetries)
	}
	if triage.FailedTiles != 1 || !triage.PartialFailure || triage.TileRetries != 4 {
		t.Fatalf("unexpected ScanTriage telemetry: %+v", triage)
	}

	// Non-retryable 400 error should NOT be retried.
	var nonRetryCalls atomic.Int32
	analyzer.runTileFunc = func(_ context.Context, _ string, _ []byte, _, _ string) (string, error) {
		nonRetryCalls.Add(1)
		return "", &apierrors.APIError{StatusCode: http.StatusBadRequest, Message: "bad request"}
	}
	_, retries, err := analyzer.executeTileWithRetry(context.Background(), "p", []byte("x"), "", config.DefaultVisionModel, interactions.MediaResolutionHigh, nil)
	if err == nil || retries != 0 || nonRetryCalls.Load() != 1 {
		t.Fatalf("expected 400 to fail immediately without retry: calls=%d retries=%d err=%v", nonRetryCalls.Load(), retries, err)
	}
}

func TestMergeTileDetectionsFullClusterCheck(t *testing.T) {
	t0 := tilePlan{Index: 0, Box2D: [4]int{0, 0, 1000, 600}, CutRight: true}
	t1 := tilePlan{Index: 1, Box2D: [4]int{0, 350, 1000, 800}, CutLeft: true, CutRight: true}
	t2 := tilePlan{Index: 2, Box2D: [4]int{0, 550, 1000, 1000}, CutLeft: true}

	// Case 1: Tile 0 sees Copy 1; Tile 1 sees Copy 1 (joins cluster [T0, T1]) AND adjacent physical Copy 2.
	// Full-cluster check must see Tile 1 is ALREADY in cluster [T0, T1] and keep Copy 2 separate!
	detsSameTile := []tileDetection{
		{Book: DetectedBook{Title: "Tintin au Tibet", SeriesName: "Tintin", VolumeNumber: "20", Box2D: [4]int{100, 400, 900, 440}, Confidence: "high"}, Tile: t0, InteriorMin: 200},
		{Book: DetectedBook{Title: "Tintin au Tibet", SeriesName: "Tintin", VolumeNumber: "20", Box2D: [4]int{100, 402, 900, 442}, Confidence: "high"}, Tile: t1, InteriorMin: 150},
		{Book: DetectedBook{Title: "Tintin au Tibet", SeriesName: "Tintin", VolumeNumber: "20", Box2D: [4]int{100, 444, 900, 484}, Confidence: "high"}, Tile: t1, InteriorMin: 190},
	}
	mergedSame := mergeTileDetections(detsSameTile)
	if len(mergedSame) != 2 {
		t.Fatalf("expected 2 physical copies preserved via full-cluster same-tile check, got %d: %+v", len(mergedSame), mergedSame)
	}

	// Case 2: Transitive 3-tile overlap where Tile 2 matches Tile 1's box even though it drifted from Tile 0.
	detsThreeTile := []tileDetection{
		{Book: DetectedBook{Title: "Thorgal", Box2D: [4]int{100, 560, 900, 600}, Confidence: "medium"}, Tile: t0, InteriorMin: 100},
		{Book: DetectedBook{Title: "Thorgal - La Magicienne", Box2D: [4]int{100, 575, 900, 615}, Confidence: "high"}, Tile: t1, InteriorMin: 200},
		{Book: DetectedBook{Title: "Thorgal - La Magicienne trahie", Box2D: [4]int{100, 590, 900, 630}, Confidence: "high"}, Tile: t2, InteriorMin: 180},
	}
	mergedThree := mergeTileDetections(detsThreeTile)
	if len(mergedThree) != 1 {
		t.Fatalf("expected 3-tile transitive overlap to collapse into 1 book, got %d: %+v", len(mergedThree), mergedThree)
	}
}

func TestPlaceholderTitleFalseNegativesAndRealTitles(t *testing.T) {
	placeholders := []string{
		"White spine",
		"Thin blue spine",
		"Red book spine",
		"Dos blanc",
		"Tranche rouge",
		"Livre inconnu",
		"BD inconnue",
		"Sans titre",
		"Non identifié",
		"Titre illisible",
		"Partially obscured comic",
		"No title",
		"Blank cover",
		"Cut off spine",
		"Title not readable",
		"Unknown",
		"[illegible]",
		"Album BD",
		"Untitled",
		"???",
	}
	for _, title := range placeholders {
		if !isPlaceholderTitle(DetectedBook{Title: title}) {
			t.Errorf("expected %q to be rejected as placeholder", title)
		}
	}

	realTitles := []string{
		"The Red Book",
		"The Black Book",
		"The Devil's Spine",
		"Astérix le Gaulois",
		"Blacksad 1",
		"L'Arabe du futur",
		"Into the Unknown",
	}
	for _, title := range realTitles {
		if isPlaceholderTitle(DetectedBook{Title: title}) {
			t.Errorf("expected real title %q NOT to be flagged as placeholder", title)
		}
	}
}

func TestNormalizeVolumeAndSameBookMetadata(t *testing.T) {
	volCases := []struct{ in, want string }{
		{"1-2", "1-2"},
		{"Tome 01-02", "1-2"},
		{"1/2", "1-2"},
		{"1 bis", "1-bis"},
		{"1bis", "1-bis"},
		{"Tome 01 bis", "1-bis"},
		{"2 ter", "2-ter"},
		{"IV bis", "4-bis"},
		{"HS1", "hs-1"},
		{"HS 1-2", "hs-1-2"},
		{"Intégrale 1-2", "integrale-1-2"},
		{"T1", "1"},
	}
	for _, tc := range volCases {
		if got := NormalizeVolume(tc.in); got != tc.want {
			t.Errorf("NormalizeVolume(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	if NormalizeVolume("1-2") == NormalizeVolume("1") {
		t.Fatal("1-2 must not collide with 1")
	}
	if NormalizeVolume("1 bis") == NormalizeVolume("1") {
		t.Fatal("1 bis must not collide with 1")
	}

	// SameBookMetadata regression checks.
	if SameBookMetadata(
		DetectedBook{SeriesName: "Thorgal", VolumeNumber: "1", Title: "Thorgal 1"},
		DetectedBook{SeriesName: "Thorgal", VolumeNumber: "1-2", Title: "Thorgal 1-2"},
	) {
		t.Fatal("volume 1 and volume 1-2 must not match")
	}
	if SameBookMetadata(
		DetectedBook{SeriesName: "Spirou", VolumeNumber: "1", Title: "Spirou 1"},
		DetectedBook{SeriesName: "Spirou", VolumeNumber: "1 bis", Title: "Spirou 1 bis"},
	) {
		t.Fatal("volume 1 and volume 1 bis must not match")
	}
	if SameBookMetadata(
		DetectedBook{Title: "Blacksad 1"},
		DetectedBook{Title: "Blacksad 3"},
	) {
		t.Fatal("single-digit numbered titles Blacksad 1 vs Blacksad 3 must not collide")
	}
	if SameBookMetadata(
		DetectedBook{SeriesName: "Astérix", VolumeNumber: "1", Title: "Le Secret"},
		DetectedBook{SeriesName: "Tintin", VolumeNumber: "1", Title: "Le Secret"},
	) {
		t.Fatal("different series with identical title must not match")
	}
	if !SameBookMetadata(
		DetectedBook{SeriesName: "Tintin", VolumeNumber: "5", Title: "Le Lotus bleu"},
		DetectedBook{SeriesName: "Tintin", VolumeNumber: "", Title: "Tintin - Le Lotus bleu"},
	) {
		t.Fatal("same series with distinctive matching title should match when one side omitted volume")
	}
	if SameBookMetadata(
		DetectedBook{SeriesName: "Tintin", VolumeNumber: "5", Title: "Tintin"},
		DetectedBook{SeriesName: "Tintin", VolumeNumber: "", Title: "Tintin"},
	) {
		t.Fatal("series-only title without volume must not match a numbered volume")
	}
}

func TestBilinearScaleDirectPixAndFractionalScale(t *testing.T) {
	// 700x200 image cropped full-width with minWidthPx=900 should scale fractionally to 900x257 (NOT 1400x400).
	src := image.NewRGBA(image.Rect(0, 0, 700, 200))
	for y := 0; y < 200; y++ {
		for x := 0; x < 700; x++ {
			src.SetRGBA(x, y, color.RGBA{R: uint8(x * 255 / 699), G: 120, B: 200, A: 255})
		}
	}
	jpgBytes, err := encodeJPEGNormalizedCrop(src, [4]int{0, 0, 1000, 1000}, 900)
	if err != nil {
		t.Fatalf("encodeJPEGNormalizedCrop: %v", err)
	}
	outImg, err := jpeg.Decode(bytes.NewReader(jpgBytes))
	if err != nil {
		t.Fatalf("jpeg.Decode: %v", err)
	}
	if outImg.Bounds().Dx() != 900 || outImg.Bounds().Dy() != 257 {
		t.Fatalf("expected fractional 900x257 upscale, got %dx%d", outImg.Bounds().Dx(), outImg.Bounds().Dy())
	}

	// Verify bilinearScale direct-Pix preserves constant color and smooth midpoint interpolation.
	grad := image.NewRGBA(image.Rect(0, 0, 2, 2))
	grad.SetRGBA(0, 0, color.RGBA{R: 0, G: 100, B: 200, A: 255})
	grad.SetRGBA(1, 0, color.RGBA{R: 200, G: 100, B: 200, A: 255})
	grad.SetRGBA(0, 1, color.RGBA{R: 0, G: 100, B: 200, A: 255})
	grad.SetRGBA(1, 1, color.RGBA{R: 200, G: 100, B: 200, A: 255})
	scaled := bilinearScale(grad, 3, 3)
	mid := scaled.RGBAAt(1, 1)
	if mid.R != 100 || mid.G != 100 || mid.B != 200 || mid.A != 255 {
		t.Fatalf("unexpected bilinear midpoint pixel: %+v", mid)
	}
}

func TestProbeGeminiAPIKeyDoesNotDowngradeOn5xx(t *testing.T) {
	testKey := "AI" + "zaSyTestKey12345678901234567890123456"

	t.Run("5xx preserves tier without downgrading to free", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, config.DefaultVisionModel) {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"candidates":[]}`))
				return
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"message":"backend overloaded"}}`))
		}))
		defer srv.Close()

		res := ProbeGeminiAPIKey(context.Background(), testKey, srv.URL)
		if !res.Valid {
			t.Fatalf("expected valid=true when Helium succeeds, got %+v", res)
		}
		if res.Tier != "" {
			t.Fatalf("expected indeterminate empty tier on 503 (must NOT downgrade to free), got tier=%q", res.Tier)
		}
		if res.RecommendedVisionModel != "" {
			t.Fatalf("expected empty recommended model on 503, got %q", res.RecommendedVisionModel)
		}
	})

	t.Run("403 on Neon classifies as free", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, config.DefaultVisionModel) {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"candidates":[]}`))
				return
			}
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"message":"billing required"}}`))
		}))
		defer srv.Close()

		res := ProbeGeminiAPIKey(context.Background(), testKey, srv.URL)
		if !res.Valid || res.Tier != "free" || res.RecommendedVisionModel != config.DefaultVisionModel {
			t.Fatalf("expected free tier on 403, got %+v", res)
		}
	})

	t.Run("200 on Neon classifies as paid", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"candidates":[]}`))
		}))
		defer srv.Close()

		res := ProbeGeminiAPIKey(context.Background(), testKey, srv.URL)
		if !res.Valid || res.Tier != "paid" || res.RecommendedVisionModel != config.DefaultPaidVisionModel {
			t.Fatalf("expected paid tier on 200, got %+v", res)
		}
	})
}

func TestVisionDecompressionBombRejectedBeforeDecode(t *testing.T) {
	// Craft a valid minimal PNG header claiming 16000x16000 (256MP) without allocating pixels.
	var hdr bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 1, 1))
	_ = png.Encode(&hdr, img)
	raw := append([]byte(nil), hdr.Bytes()...)
	// PNG IHDR width is bytes [16:20], height is bytes [20:24] (big endian), CRC at [29:33].
	binary.BigEndian.PutUint32(raw[16:20], 16000)
	binary.BigEndian.PutUint32(raw[20:24], 16000)
	binary.BigEndian.PutUint32(raw[29:33], crc32.ChecksumIEEE(raw[12:29]))
	if _, _, err := ValidateImageBounds(raw, MaxVisionImageDim, MaxVisionImagePixels); !errors.Is(err, ErrImageTooLarge) {
		t.Fatalf("expected ErrImageTooLarge from ValidateImageBounds, got %v", err)
	}

	g := NewGeminiAnalyzer("AI"+"zaSyTestKey12345678901234567890123456", config.DefaultVisionModel)
	if _, err := g.AnalyzeBookshelf(context.Background(), raw, "image/png", "", "", ScanModeFullShelf); !errors.Is(err, ErrImageTooLarge) {
		t.Fatalf("expected AnalyzeBookshelf to reject decompression bomb with ErrImageTooLarge, got %v", err)
	}
	if _, err := g.IdentifySingleItem(context.Background(), raw, "image/png", "", ""); !errors.Is(err, ErrImageTooLarge) {
		t.Fatalf("expected IdentifySingleItem to reject decompression bomb with ErrImageTooLarge, got %v", err)
	}
}

func makeSmallTestJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}

func TestPlanSingleItemFromTriageAndEscalation(t *testing.T) {
	// 1. Non-book rejected early.
	r, _, _, _, _ := planSingleItemFromTriage(&SingleItemTriage{ContainsBookProb: 0.1}, config.ModelGemini4Neon)
	if r != "not_books" {
		t.Fatalf("expected not_books, got %q", r)
	}

	// 2. Crisp cover without ISBN -> Flash-Lite @ Medium.
	r, mdl, res, maxSide, maxOut := planSingleItemFromTriage(&SingleItemTriage{
		ContainsBookProb: 0.98,
		ShotSubject:      "front_cover",
		TextLegibility:   "clear_large",
		HasVisibleISBN:   0.1,
	}, config.ModelGemini4Neon)
	if r != "decision_single_fast" || mdl != config.ModelGemini35FlashLite || res != interactions.MediaResolutionMedium || maxSide != 1024 || maxOut != 512 {
		t.Fatalf("unexpected fast cover plan: route=%q model=%q res=%v side=%d out=%d", r, mdl, res, maxSide, maxOut)
	}

	// 3. Barcode / visible ISBN -> Flash-Lite @ High.
	r, mdl, res, _, _ = planSingleItemFromTriage(&SingleItemTriage{
		ContainsBookProb: 0.99,
		ShotSubject:      "back_cover_barcode",
		TextLegibility:   "small_or_stylized",
		HasVisibleISBN:   0.92,
	}, config.ModelGemini4Neon)
	if r != "decision_single_fast" || mdl != config.ModelGemini35FlashLite || res != interactions.MediaResolutionHigh {
		t.Fatalf("unexpected fast barcode plan: route=%q model=%q res=%v", r, mdl, res)
	}

	// 4. Degraded or single-spine -> Helium @ High (never Neon).
	r, mdl, res, maxSide, maxOut = planSingleItemFromTriage(&SingleItemTriage{
		ContainsBookProb: 0.95,
		ShotSubject:      "single_spine",
		TextLegibility:   "degraded",
	}, config.ModelGemini4Neon)
	if r != "decision_single_escalate" || mdl != config.ModelGemini4Helium || res != interactions.MediaResolutionHigh || maxSide != 1280 || maxOut != 768 {
		t.Fatalf("unexpected escalate plan: route=%q model=%q res=%v side=%d out=%d", r, mdl, res, maxSide, maxOut)
	}

	// 5. End-to-end IdentifySingleItemDetailed: non-book fails with ErrNoBooksDetected and zero VLM calls.
	imgBytes := makeSmallTestJPEG(t, 400, 300)
	var visionCalls atomic.Int32
	gNotBook := NewGeminiAnalyzer("AI"+"zaSyTestKey12345678901234567890123456", config.ModelGemini4Neon)
	gNotBook.runSingleTriageFunc = func(_ context.Context, _ []byte, _, _ string) (*SingleItemTriage, error) {
		return &SingleItemTriage{ContainsBookProb: 0.05}, nil
	}
	gNotBook.runVisionFunc = func(_ context.Context, _ string, _ map[string]any, _ []byte, _, _, _ string, _ interactions.MediaResolution, _ interactions.ThinkingLevel, _ int) (string, error) {
		visionCalls.Add(1)
		return `{"items":[]}`, nil
	}
	if _, err := gNotBook.IdentifySingleItemDetailed(context.Background(), imgBytes, "image/jpeg", "", ""); !errors.Is(err, ErrNoBooksDetected) {
		t.Fatalf("expected ErrNoBooksDetected, got %v", err)
	}
	if visionCalls.Load() != 0 {
		t.Fatalf("expected 0 VLM calls on non-book rejection, got %d", visionCalls.Load())
	}

	// 6. End-to-end escalation: Decision picks Flash-Lite, Flash-Lite returns empty placeholder, auto-escalates once to Helium.
	var modelsCalled []string
	gEsc := NewGeminiAnalyzer("AI"+"zaSyTestKey12345678901234567890123456", config.ModelGemini4Neon)
	gEsc.runSingleTriageFunc = func(_ context.Context, _ []byte, _, _ string) (*SingleItemTriage, error) {
		return &SingleItemTriage{
			ContainsBookProb: 0.99,
			ShotSubject:      "front_cover",
			TextLegibility:   "clear_large",
			PrimaryMedia:     "franco_belgian_bd",
			HasVisibleISBN:   0.85,
		}, nil
	}
	gEsc.runVisionFunc = func(_ context.Context, _ string, _ map[string]any, _ []byte, _, _, model string, _ interactions.MediaResolution, _ interactions.ThinkingLevel, _ int) (string, error) {
		modelsCalled = append(modelsCalled, model)
		if model == config.ModelGemini35FlashLite {
			return `{"items":[{"box_2d":[0,0,1000,1000],"title":"Unknown","item_type":"comic","confidence":"low"}]}`, nil
		}
		return `{"items":[{"box_2d":[0,0,1000,1000],"title":"Le Crabe aux Pinces d'Or","series_name":"Tintin","volume_number":"9","isbn":"9782203001084","item_type":"comic","language":"fr","confidence":"high"}]}`, nil
	}
	resDet, err := gEsc.IdentifySingleItemDetailed(context.Background(), imgBytes, "image/jpeg", "", config.ModelGemini4Neon)
	if err != nil {
		t.Fatalf("IdentifySingleItemDetailed failed: %v", err)
	}
	if len(modelsCalled) != 2 || modelsCalled[0] != config.ModelGemini35FlashLite || modelsCalled[1] != config.ModelGemini4Helium {
		t.Fatalf("expected [flash-lite, helium] escalation, got %#v", modelsCalled)
	}
	if resDet.Book == nil || resDet.Book.SeriesName != "Tintin" || resDet.Triage == nil || !resDet.Triage.Escalated || resDet.Triage.Route != "decision_single_escalated_retry" {
		t.Fatalf("unexpected escalated result: book=%+v triage=%+v", resDet.Book, resDet.Triage)
	}
}

func TestVertexDecisionVersionAndModelMapping(t *testing.T) {
	vTarget := aiclient.ForVertex("netdev-edge", "global")
	aTarget := aiclient.ForAPIKey("AI" + "zaSyTestKey12345678901234567890123456")

	if got := decisionAPIVersion(vTarget); got != "" {
		t.Fatalf("expected empty decisionAPIVersion on Vertex (SDK sets v1beta1/projects/locations), got %q", got)
	}
	if got := decisionAPIVersion(aTarget); got != "v1beta" {
		t.Fatalf("expected v1beta decisionAPIVersion on AI Studio, got %q", got)
	}

	g := NewGeminiAnalyzerWithTarget(vTarget, config.ModelGemini4Helium)
	if got := g.resolveModelForTarget(config.ModelGemini4Helium, vTarget); got != config.ModelGemini4Hydrogen {
		t.Fatalf("expected Vertex helium->hydrogen mapping, got %q", got)
	}
	if got := g.resolveModelForTarget(config.ModelGemini4Helium, aTarget); got != config.ModelGemini4Helium {
		t.Fatalf("expected AI Studio helium preserved, got %q", got)
	}
	if got := normalizeThinkingForModel(config.ModelGemini4Neon, interactions.ThinkingLevelMinimal); got != interactions.ThinkingLevelLow {
		t.Fatalf("expected neon minimal thinking upgraded to low, got %v", got)
	}
	if got := normalizeThinkingForModel(config.ModelGemini4Hydrogen, interactions.ThinkingLevelMinimal); got != interactions.ThinkingLevelMinimal {
		t.Fatalf("expected hydrogen minimal thinking preserved, got %v", got)
	}
}

func TestTiledScanRespectsModeResolutionAndEmitsProgress(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 1200, 400))
	tiles := []tilePlan{
		{Index: 0, Box2D: [4]int{0, 0, 1000, 600}, CutRight: true},
		{Index: 1, Box2D: [4]int{0, 400, 1000, 1000}, CutLeft: true},
	}

	analyzer := NewGeminiAnalyzer("AIzaSyTestKey123456789012345678901234", config.ModelGemini4Helium)
	analyzer.TileRetryBaseDelay = 2 * time.Millisecond
	var seenMu sync.Mutex
	var seenRes []interactions.MediaResolution
	var callNum atomic.Int32
	analyzer.runTileWithResFunc = func(_ context.Context, _ string, _ []byte, _, _ string, res interactions.MediaResolution) (string, error) {
		seenMu.Lock()
		seenRes = append(seenRes, res)
		seenMu.Unlock()
		if callNum.Add(1) == 1 {
			return "", &apierrors.APIError{StatusCode: http.StatusServiceUnavailable, Message: "transient"}
		}
		return `{"items":[{"box_2d":[50,100,950,220],"title":"Thorgal","series_name":"Thorgal","volume_number":"1","item_type":"comic","confidence":"high"}]}`, nil
	}

	var events []ScanProgress
	triage := &ScanTriage{Route: "decision_single_shelf"}
	_, err := analyzer.runTiledAnalysis(
		context.Background(),
		img,
		tiles,
		triage,
		nil,
		"image/jpeg",
		"",
		config.ModelGemini4Helium,
		ScanModeSingleShelf,
		analyzer.resolutionForMode(ScanModeSingleShelf),
		func(p ScanProgress) { events = append(events, p) },
	)
	if err != nil {
		t.Fatalf("runTiledAnalysis single_shelf failed: %v", err)
	}
	seenMu.Lock()
	for _, r := range seenRes {
		if r != interactions.MediaResolutionHigh {
			seenMu.Unlock()
			t.Fatalf("expected MediaResolutionHigh for single_shelf tiles, got %v", r)
		}
	}
	seenMu.Unlock()
	if len(events) < 4 {
		t.Fatalf("expected >=4 progress events (start, retry, 2 tiles, merging), got %d", len(events))
	}
	if events[0].Stage != "reading" || events[0].TotalTiles != 2 || events[0].CompletedTiles != 0 {
		t.Fatalf("unexpected initial progress event: %+v", events[0])
	}
	last := events[len(events)-1]
	if last.Stage != "merging" || last.CompletedTiles != 2 || last.RetriedTiles != 1 {
		t.Fatalf("unexpected final merging progress event: %+v", last)
	}

	// Verify full_shelf uses ultra_high.
	seenMu.Lock()
	seenRes = nil
	seenMu.Unlock()
	callNum.Store(10)
	_, err = analyzer.runTiledAnalysis(
		context.Background(),
		img,
		tiles,
		triage,
		nil,
		"image/jpeg",
		"",
		config.ModelGemini4Helium,
		ScanModeFullShelf,
		analyzer.resolutionForMode(ScanModeFullShelf),
		nil,
	)
	if err != nil {
		t.Fatalf("runTiledAnalysis full_shelf failed: %v", err)
	}
	for _, r := range seenRes {
		if r != interactions.MediaResolutionUltraHigh {
			t.Fatalf("expected MediaResolutionUltraHigh for full_shelf tiles, got %v", r)
		}
	}
}

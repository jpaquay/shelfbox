package vision

import (
	"strings"
	"testing"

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
	if got := resolutionForMode(""); got != interactions.MediaResolutionUltraHigh {
		t.Fatalf("expected ultra_high for default mode, got %v", got)
	}
	if got := resolutionForMode(ScanModeSingleShelf); got != interactions.MediaResolutionHigh {
		t.Fatalf("expected high for single_shelf, got %v", got)
	}
}

func TestSanitizeISBN(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"978-2-205-05491-0", "9782205054910"},
		{"9782877642576", "9782877642576"},
		{"9782205054911", ""},             // invalid ISBN-13 check digit
		{"2-205-05491-0", "2205054910"},   // valid ISBN-10
		{"2-205-05491-1", ""},             // invalid ISBN-10 check digit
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

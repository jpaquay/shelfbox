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
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/config"
	"google.golang.org/genai"
	"google.golang.org/genai/interactions/models/apierrors"
	"google.golang.org/genai/interactions/models/decisions"
	"google.golang.org/genai/interactions/models/interactions"
)

func intPtr(v int) *int { return &v }

func TestParseSingleItemDecisionResponse(t *testing.T) {
	res := &decisions.CreateDecisionResponse{
		Usage: &interactions.Usage{
			TotalInputTokens:  intPtr(120),
			TotalOutputTokens: intPtr(0),
		},
		Answers: map[string]decisions.Answer{
			"contains_book": decisions.NewAnswer(decisions.NoulAnswer{Noul: 0.96, Confidence: 0.96}),
			"shot_subject": decisions.NewAnswer(decisions.ChoiceAnswer{
				Choice:     "back_cover_barcode",
				Confidence: 0.88,
			}),
			"text_legibility": decisions.NewAnswer(decisions.ChoiceAnswer{
				Choice:     "clear_large",
				Confidence: 0.91,
			}),
			"primary_media": decisions.NewAnswer(decisions.ChoiceAnswer{
				Choice:     "franco_belgian_bd",
				Confidence: 0.84,
			}),
			"has_visible_isbn": decisions.NewAnswer(decisions.NoulAnswer{Noul: 0.92, Confidence: 0.92}),
		},
	}

	got := parseSingleItemDecisionResponse(res, 42)
	if got.Model != DefaultDecisionModel || got.LatencyMs != 42 {
		t.Fatalf("unexpected header fields: %+v", got)
	}
	if got.InputTokens != 120 || got.OutputTokens != 0 {
		t.Fatalf("unexpected token counts: in=%d out=%d", got.InputTokens, got.OutputTokens)
	}
	if got.ContainsBookProb != 0.96 || got.ShotSubject != "back_cover_barcode" || got.SubjectConf != 0.88 {
		t.Fatalf("unexpected subject fields: %+v", got)
	}
	if got.TextLegibility != "clear_large" || got.LegibilityConf != 0.91 || got.PrimaryMedia != "franco_belgian_bd" || got.HasVisibleISBN != 0.92 {
		t.Fatalf("unexpected detail fields: %+v", got)
	}

	empty := parseSingleItemDecisionResponse(&decisions.CreateDecisionResponse{}, 7)
	if empty.InputTokens != 0 || empty.OutputTokens != 0 || empty.ContainsBookProb != 0 || empty.ShotSubject != "" {
		t.Fatalf("expected zeroed values for empty response, got %+v", empty)
	}
}

func TestParseDecisionResponse(t *testing.T) {
	tierCases := []struct {
		raw  string
		want int
	}{
		{"1", 1},
		{"2", 2},
		{"3", 3},
		{"4", 4},
		{"5_plus", 5},
		{"", 1},
	}
	tileCases := []struct {
		raw  string
		want int
	}{
		{"1", 1},
		{"2", 2},
		{"3", 3},
		{"", 2},
	}

	for i, tc := range tierCases {
		tileCase := tileCases[i%len(tileCases)]
		res := &decisions.CreateDecisionResponse{
			Usage: &interactions.Usage{
				TotalInputTokens:  intPtr(200),
				TotalOutputTokens: intPtr(0),
			},
			Answers: map[string]decisions.Answer{
				"contains_books":               decisions.NewAnswer(decisions.NoulAnswer{Noul: 0.99}),
				"shot_type":                    decisions.NewAnswer(decisions.ChoiceAnswer{Choice: "dense_single_shelf", Confidence: 0.87}),
				"full_shelf_tiers":             decisions.NewAnswer(decisions.ChoiceAnswer{Choice: tc.raw, Confidence: 0.9}),
				"spine_density":                decisions.NewAnswer(decisions.ScoreAnswer{Score: 2.5}),
				"primary_media":                decisions.NewAnswer(decisions.ChoiceAnswer{Choice: "franco_belgian_bd", Confidence: 0.85}),
				"recommended_horizontal_tiles": decisions.NewAnswer(decisions.ChoiceAnswer{Choice: tileCase.raw}),
				"main_shelf_top":               decisions.NewAnswer(decisions.ChoiceAnswer{Choice: "y150", Confidence: 0.72}),
				"main_shelf_bottom":            decisions.NewAnswer(decisions.ChoiceAnswer{Choice: "y800", Confidence: 0.81}),
				"upper_shelf_readable":         decisions.NewAnswer(decisions.NoulAnswer{Noul: 0.9}),
				"lower_shelf_readable":         decisions.NewAnswer(decisions.NoulAnswer{Noul: 0.75}),
				"has_foliage":                  decisions.NewAnswer(decisions.NoulAnswer{Noul: 0.65}),
				"has_glare":                    decisions.NewAnswer(decisions.NoulAnswer{Noul: 0.5}),
				"has_narrow_spines":            decisions.NewAnswer(decisions.NoulAnswer{Noul: 0.8}),
				"has_non_book_clutter":         decisions.NewAnswer(decisions.NoulAnswer{Noul: 0.62}),
			},
		}
		got := parseDecisionResponse(res, 15)
		if got.ShelfTiers != tc.want {
			t.Fatalf("tier %q: got %d, want %d", tc.raw, got.ShelfTiers, tc.want)
		}
		if got.RecommendedTiles != tileCase.want {
			t.Fatalf("tile %q: got %d, want %d", tileCase.raw, got.RecommendedTiles, tileCase.want)
		}
		if got.DensityScore != 2.5 || got.InputTokens != 200 || got.HasFoliage != 0.65 || got.HasClutter != 0.62 {
			t.Fatalf("unexpected parsed fields: %+v", got)
		}
	}

	empty := parseDecisionResponse(&decisions.CreateDecisionResponse{}, 3)
	if empty.ShelfTiers != 1 || empty.RecommendedTiles != 2 || empty.DensityScore != 0 {
		t.Fatalf("unexpected empty response defaults: %+v", empty)
	}
}

func TestDecisionHelpers(t *testing.T) {
	// mapTopCoord / mapBottomCoord
	if mapTopCoord("y000") != 0 || mapTopCoord("y150") != 125 || mapTopCoord("y250") != 195 || mapTopCoord("other") != 120 {
		t.Fatal("unexpected mapTopCoord mapping")
	}
	if mapBottomCoord("y700") != 755 || mapBottomCoord("y800") != 870 || mapBottomCoord("y950") != 1000 || mapBottomCoord("other") != 870 {
		t.Fatal("unexpected mapBottomCoord mapping")
	}

	// estimateTotalBooks
	if got := estimateTotalBooks(-1); got != 5 {
		t.Fatalf("estimateTotalBooks(-1) = %v, want 5", got)
	}
	if got := estimateTotalBooks(10); got != 145 {
		t.Fatalf("estimateTotalBooks(10) = %v, want 145", got)
	}
	if got := estimateTotalBooks(1.5); got != 26.5 {
		t.Fatalf("estimateTotalBooks(1.5) = %v, want 26.5", got)
	}

	// estimateBooksFromTriage
	if got := estimateBooksFromTriage(&ScanTriage{RecommendedTiles: 1, DensityScore: 1.0}); got != 18 {
		t.Fatalf("expected 18, got %d", got)
	}
	if got := estimateBooksFromTriage(&ScanTriage{RecommendedTiles: 1, DensityScore: 2.0}); got != 24 {
		t.Fatalf("expected 24, got %d", got)
	}
	if got := estimateBooksFromTriage(&ScanTriage{RecommendedTiles: 3, DensityScore: 4.0}); got < 52 {
		t.Fatalf("expected >=52, got %d", got)
	}
	if got := estimateBooksFromTriage(&ScanTriage{RecommendedTiles: 2, DensityScore: 2.0}); got < 30 {
		t.Fatalf("expected >=30, got %d", got)
	}

	// planSingleItemFromTriage
	route, mdl, res, _, _ := planSingleItemFromTriage(nil, config.ModelGemini4Hydrogen)
	if route != "single_fast_fallback" || mdl != config.ModelGemini4Hydrogen || res != interactions.MediaResolutionHigh {
		t.Fatalf("unexpected nil triage plan: %s %s %s", route, mdl, res)
	}
	route, mdl, res, _, _ = planSingleItemFromTriage(&SingleItemTriage{ContainsBookProb: 0.1}, "")
	if route != "not_books" || mdl != "" || res != interactions.MediaResolutionLow {
		t.Fatalf("unexpected not_books plan: %s %s %s", route, mdl, res)
	}
	route, mdl, res, _, _ = planSingleItemFromTriage(&SingleItemTriage{
		ContainsBookProb: 0.9,
		ShotSubject:      "front_cover",
		TextLegibility:   "clear_large",
		HasVisibleISBN:   0.8,
	}, config.ModelGemini4Hydrogen)
	if route != "decision_single_fast" || mdl != config.ModelGemini4Hydrogen || res != interactions.MediaResolutionHigh {
		t.Fatalf("unexpected fast single plan: %s %s %s", route, mdl, res)
	}
	route, mdl, _, _, _ = planSingleItemFromTriage(&SingleItemTriage{
		ContainsBookProb: 0.9,
		ShotSubject:      "single_spine",
		TextLegibility:   "degraded",
	}, config.ModelGemini35FlashLite)
	if route != "decision_single_escalate" || mdl != config.ModelGemini35FlashLite {
		t.Fatalf("unexpected escalate single plan: %s %s", route, mdl)
	}

	// buildSingleItemPrompt
	if p := buildSingleItemPrompt(nil); p != singleItemPrompt {
		t.Fatal("expected base prompt for nil triage")
	}
	pBarcode := buildSingleItemPrompt(&SingleItemTriage{ShotSubject: "back_cover_barcode", PrimaryMedia: "franco_belgian_bd", HasVisibleISBN: 0.8})
	if !strings.Contains(pBarcode, "ISBN-13") || !strings.Contains(pBarcode, "Franco-Belgian") || !strings.Contains(pBarcode, "printed ISBN digits") {
		t.Fatalf("missing expected barcode/BD instructions: %s", pBarcode)
	}
	pSpine := buildSingleItemPrompt(&SingleItemTriage{ShotSubject: "single_spine", PrimaryMedia: "manga"})
	if !strings.Contains(pSpine, "vertical spine") || !strings.Contains(pSpine, "manga") {
		t.Fatalf("missing expected spine/manga instructions: %s", pSpine)
	}
	pCover := buildSingleItemPrompt(&SingleItemTriage{ShotSubject: "front_cover"})
	if !strings.Contains(pCover, "front cover") {
		t.Fatalf("missing expected front cover instructions: %s", pCover)
	}

	// planFromTriage
	if _, r, _, _, _ := planFromTriage(nil, 1000, ScanModeSingleShelf, ""); r != "layout_fallback" {
		t.Fatalf("expected layout_fallback for nil triage, got %s", r)
	}
	bands, r, mdl, skip, single := planFromTriage(&ScanTriage{
		ContainsBooksProb: 0.95,
		ShotType:          "single_item",
		ShotConfidence:    0.9,
		DensityScore:      0.5,
		HasGlare:          0.6,
	}, 1000, ScanModeSingleShelf, "")
	if bands != nil || r != "single_item" || mdl != config.DefaultVisionModel || !skip || !single {
		t.Fatalf("unexpected single_item glare plan: %v %s %s %v %v", bands, r, mdl, skip, single)
	}
	bands, r, mdl, _, _ = planFromTriage(&ScanTriage{
		ContainsBooksProb:  0.95,
		ShotType:           "dense_single_shelf",
		MainShelfTop:       "y250",
		MainShelfTopConf:   0.8,
		MainShelfBottom:    "y700",
		MainShelfBotConf:   0.8,
		UpperShelfReadable: 0.9,
		LowerShelfReadable: 0.8,
		DensityScore:       1.2,
		RecommendedTiles:   1,
	}, 1200, ScanModeSingleShelf, "")
	if len(bands) != 3 || r != "decision_fast_shelf" || mdl != config.DefaultVisionModel {
		t.Fatalf("unexpected fast shelf with secondary bands: len=%d route=%s mdl=%s", len(bands), r, mdl)
	}

	// buildAdaptiveTilePrompt
	if p := buildAdaptiveTilePrompt(nil); p != tileShelfPrompt {
		t.Fatal("expected default tileShelfPrompt for nil triage")
	}
	pAdapt := buildAdaptiveTilePrompt(&ScanTriage{
		PrimaryMedia: "novels_nonfiction",
		HasFoliage:   0.7,
		HasGlare:     0.5,
		HasClutter:   0.7,
	})
	for _, want := range []string{"Collection focus (Books)", "Foliage occlusion", "Light glare", "Non-book clutter"} {
		if !strings.Contains(pAdapt, want) {
			t.Fatalf("expected adaptive prompt to contain %q", want)
		}
	}
}

func TestGeminiHelpersAndSingleBook(t *testing.T) {
	// mapImageMime
	mimeCases := map[string]interactions.ImageContentMimeType{
		"image/png":  interactions.ImageContentMimeTypeImagePng,
		"image/webp": interactions.ImageContentMimeTypeImageWebp,
		"image/heic": interactions.ImageContentMimeTypeImageHeic,
		"image/heif": interactions.ImageContentMimeTypeImageHeif,
		"image/gif":  interactions.ImageContentMimeTypeImageGif,
		"image/jpeg": interactions.ImageContentMimeTypeImageJpeg,
		"":           interactions.ImageContentMimeTypeImageJpeg,
	}
	for in, want := range mimeCases {
		if got := mapImageMime(in); got != want {
			t.Fatalf("mapImageMime(%q) = %v, want %v", in, got, want)
		}
	}

	// usableSingleBook
	if usableSingleBook(nil) {
		t.Fatal("expected nil book not usable")
	}
	if !usableSingleBook(&DetectedBook{ISBN: "9782012101333"}) {
		t.Fatal("expected book with ISBN usable")
	}
	if usableSingleBook(&DetectedBook{Title: "   "}) {
		t.Fatal("expected blank title not usable")
	}
	if !usableSingleBook(&DetectedBook{Title: "Astérix le Gaulois"}) {
		t.Fatal("expected real title usable")
	}

	// ParseMediaResolution
	if ParseMediaResolution("low", interactions.MediaResolutionHigh) != interactions.MediaResolutionLow ||
		ParseMediaResolution("medium", interactions.MediaResolutionHigh) != interactions.MediaResolutionMedium ||
		ParseMediaResolution("high", interactions.MediaResolutionLow) != interactions.MediaResolutionHigh ||
		ParseMediaResolution("ultra_high", interactions.MediaResolutionHigh) != interactions.MediaResolutionUltraHigh ||
		ParseMediaResolution("unknown", interactions.MediaResolutionLow) != interactions.MediaResolutionLow ||
		ParseMediaResolution("unknown", "") != interactions.MediaResolutionHigh {
		t.Fatal("unexpected ParseMediaResolution result")
	}

	// resolveModel & resolveTarget
	g := &GeminiAnalyzer{}
	if got := g.resolveModel(""); got != config.DefaultVisionModel {
		t.Fatalf("expected default vision model, got %q", got)
	}
	if _, err := g.resolveTarget(""); !errors.Is(err, ErrMissingAPIKey) {
		t.Fatalf("expected ErrMissingAPIKey, got %v", err)
	}
	g.DefaultAPIKey = "AIzaSyTestFakeKey00000000000000000000"
	tgt, err := g.resolveTarget("")
	if err != nil || !tgt.IsAIStudio() {
		t.Fatalf("expected AI Studio target, got tgt=%+v err=%v", tgt, err)
	}

	// TriageImage missing API key error path
	gNoKey := &GeminiAnalyzer{}
	if _, err := gNoKey.TriageImage(context.Background(), []byte("x"), "image/jpeg", ""); !errors.Is(err, ErrMissingAPIKey) {
		t.Fatalf("expected ErrMissingAPIKey from TriageImage, got %v", err)
	}
	if _, err := gNoKey.TriageSingleItem(context.Background(), []byte("x"), "image/jpeg", ""); !errors.Is(err, ErrMissingAPIKey) {
		t.Fatalf("expected ErrMissingAPIKey from TriageSingleItem, got %v", err)
	}
	if _, err := gNoKey.runVisionInteraction(context.Background(), "p", shelfSchema, []byte("x"), "image/jpeg", "", "", interactions.MediaResolutionLow, 64); !errors.Is(err, ErrMissingAPIKey) {
		t.Fatalf("expected ErrMissingAPIKey from runVisionInteraction, got %v", err)
	}
}

func TestDedupFoldLatinAndMatchKeys(t *testing.T) {
	in := "àáâãäå æ ç èéêë ìíîï ñ òóôõöø œ ùúûü ýÿ ß"
	got := FoldLatin(in)
	want := "aaaaaa ae c eeee iiii n oooooo oe uuuu yy ss"
	if got != want {
		t.Fatalf("FoldLatin = %q, want %q", got, want)
	}

	// BookMatchKeys branches
	if keys := BookMatchKeys("Astérix", "1", "Astérix le Gaulois", "Goscinny", "9782012101333"); len(keys) != 2 || keys[0] != "isbn:9782012101333" || !strings.HasPrefix(keys[1], "sv:") {
		t.Fatalf("unexpected isbn+sv keys: %v", keys)
	}
	if keys := BookMatchKeys("Blacksad", "", "Quelque part entre les ombres", "", ""); len(keys) != 1 || !strings.HasPrefix(keys[0], "st:") {
		t.Fatalf("unexpected st keys: %v", keys)
	}
	if keys := BookMatchKeys("Blacksad", "", "le la de", "", ""); len(keys) != 1 || keys[0] != "st:blacksad|le la de" {
		t.Fatalf("unexpected stopword st fallback keys: %v", keys)
	}
	if keys := BookMatchKeys("", "", "Dune", "Frank Herbert", ""); len(keys) != 2 || !strings.HasPrefix(keys[0], "ta:") || !strings.HasPrefix(keys[1], "title:") {
		t.Fatalf("unexpected single-token title keys: %v", keys)
	}
	if keys := BookMatchKeys("", "", "The Lord of the Rings", "J.R.R. Tolkien", ""); len(keys) != 2 || !strings.HasPrefix(keys[1], "tok:") {
		t.Fatalf("unexpected multi-token title keys: %v", keys)
	}
	if keys := BookMatchKeys("", "", "le la", "", ""); len(keys) != 1 || keys[0] != "title:le la|" {
		t.Fatalf("unexpected stopword-only title keys: %v", keys)
	}
}

func TestTileHelpersAndConfigAccessors(t *testing.T) {
	// Zero analyzer defaults
	var nilG *GeminiAnalyzer
	if nilG.booksPerTile() != defaultBooksPerTile ||
		nilG.maxPlannedTiles() != maxPlannedTiles ||
		nilG.triageTimeout() != time.Duration(config.DefaultVisionTriageTimeoutSec)*time.Second ||
		nilG.singleTriageTimeout() != time.Duration(config.DefaultVisionSingleTriageTimeoutSec)*time.Second ||
		nilG.tileRetryBaseDelay() != defaultTileRetryBase ||
		nilG.tileWorkers() != maxTileWorkers ||
		nilG.tileMaxRetries() != defaultTileMaxRetries {
		t.Fatal("unexpected default tile config accessors")
	}

	custom := &GeminiAnalyzer{
		BooksPerTile:        15,
		MaxPlannedTiles:     8,
		TriageTimeout:       5 * time.Second,
		SingleTriageTimeout: 4 * time.Second,
		TileRetryBaseDelay:  100 * time.Millisecond,
		TileWorkers:         2,
		TileMaxRetries:      -1,
	}
	if custom.booksPerTile() != 15 ||
		custom.maxPlannedTiles() != 8 ||
		custom.triageTimeout() != 5*time.Second ||
		custom.singleTriageTimeout() != 4*time.Second ||
		custom.tileRetryBaseDelay() != 100*time.Millisecond ||
		custom.tileWorkers() != 2 ||
		custom.tileMaxRetries() != 0 {
		t.Fatal("unexpected custom tile config accessors")
	}

	// isRetryableTileError
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if isRetryableTileError(canceledCtx, context.DeadlineExceeded) {
		t.Fatal("expected false when parent ctx canceled")
	}
	if isRetryableTileError(context.Background(), nil) || isRetryableTileError(context.Background(), ErrMissingAPIKey) {
		t.Fatal("expected non-retryable for nil/missing key")
	}
	if !isRetryableTileError(context.Background(), context.DeadlineExceeded) {
		t.Fatal("expected retryable for DeadlineExceeded")
	}
	if !isRetryableTileError(context.Background(), apierrors.NewAPIError("rate", http.StatusTooManyRequests, "", nil)) {
		t.Fatal("expected retryable for interactions 429")
	}
	if isRetryableTileError(context.Background(), apierrors.NewAPIError("bad", http.StatusBadRequest, "", nil)) {
		t.Fatal("expected non-retryable for interactions 400")
	}
	if !isRetryableTileError(context.Background(), genai.APIError{Code: http.StatusServiceUnavailable}) {
		t.Fatal("expected retryable for genai.APIError 503")
	}
	if !isRetryableTileError(context.Background(), &genai.APIError{Code: http.StatusInternalServerError}) {
		t.Fatal("expected retryable for *genai.APIError 500")
	}
	if !isRetryableTileError(context.Background(), errors.New("backend overloaded")) {
		t.Fatal("expected retryable for overloaded message")
	}

	// computeRetryDelay
	rawResp := &http.Response{Header: http.Header{"Retry-After": []string{"2"}}}
	if d := computeRetryDelay(apierrors.NewAPIError("rl", 429, "", rawResp), 0, 0); d != 2*time.Second {
		t.Fatalf("expected Retry-After 2s, got %v", d)
	}
	rawRespHigh := &http.Response{Header: http.Header{"Retry-After": []string{"99"}}}
	if d := computeRetryDelay(apierrors.NewAPIError("rl", 429, "", rawRespHigh), 0, 100*time.Millisecond); d != maxTileRetryDelay {
		t.Fatalf("expected clamped maxTileRetryDelay, got %v", d)
	}
	if d := computeRetryDelay(errors.New("transient"), 10, 500*time.Millisecond); d != maxTileRetryDelay {
		t.Fatalf("expected clamped exponential delay, got %v", d)
	}

	// isNonRetryableVisionAuthErr
	if isNonRetryableVisionAuthErr(nil) {
		t.Fatal("expected false for nil")
	}
	if !isNonRetryableVisionAuthErr(ErrMissingAPIKey) ||
		!isNonRetryableVisionAuthErr(errors.New("API_KEY_INVALID")) ||
		!isNonRetryableVisionAuthErr(errors.New("status 401 unauthorized")) {
		t.Fatal("expected auth errors to be classified non-retryable")
	}
	if isNonRetryableVisionAuthErr(errors.New("temporary timeout")) {
		t.Fatal("expected timeout not to be auth error")
	}

	// detectShelfBands via runVisionFunc
	gBands := &GeminiAnalyzer{
		DefaultAPIKey: "AIzaSyTestFakeKey00000000000000000000",
		runVisionFunc: func(_ context.Context, _ string, _ map[string]any, _ []byte, _, _, _ string, _ interactions.MediaResolution, _ interactions.ThinkingLevel, _ int) (string, error) {
			return "```json\n{\"shelves\":[{\"box_2d\":[0,0,500,1000],\"estimated_books\":0,\"visibility\":\"full\"},{\"box_2d\":[500,0,550,1000],\"estimated_books\":5,\"visibility\":\"full\"},{\"box_2d\":[600,0,720,1000],\"estimated_books\":4,\"visibility\":\"partial\"}]}\n```", nil
		},
	}
	bands, err := gBands.detectShelfBands(context.Background(), []byte("img"), "image/jpeg", "", config.ModelGemini4Neon)
	if err != nil || len(bands) != 1 || bands[0].EstimatedBooks != 15 {
		t.Fatalf("unexpected detectShelfBands result: bands=%+v err=%v", bands, err)
	}

	// planTilesWithLimits edge cases
	if tiles := planTilesWithLimits(nil, 1000, 20, 10); tiles != nil {
		t.Fatalf("expected nil tiles for empty bands, got %+v", tiles)
	}
	tiny := []shelfBand{{Box2D: [4]int{100, 100, 105, 105}, EstimatedBooks: 5}}
	if tiles := planTilesWithLimits(tiny, 1000, 0, 0); len(tiles) != 0 {
		t.Fatalf("expected tiny band skipped, got %+v", tiles)
	}
	many := []shelfBand{
		{Box2D: [4]int{0, 0, 250, 1000}, EstimatedBooks: 80},
		{Box2D: [4]int{250, 0, 500, 1000}, EstimatedBooks: 80},
		{Box2D: [4]int{500, 0, 750, 1000}, EstimatedBooks: 80},
		{Box2D: [4]int{750, 0, 1000, 1000}, EstimatedBooks: 80},
	}
	if tiles := planTilesWithLimits(many, 2400, 15, 6); len(tiles) == 0 {
		t.Fatal("expected non-empty tiles when scaling booksPerTile for maxTiles")
	}
}

func buildMinimalJPEGWithEXIF(t *testing.T, bo binary.ByteOrder, orient uint16) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 6, 4))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var jpg bytes.Buffer
	if err := jpeg.Encode(&jpg, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	raw := jpg.Bytes()

	// Build minimal TIFF header + 1 IFD0 entry for Orientation (0x0112).
	tiff := make([]byte, 8+2+12+4)
	if bo == binary.LittleEndian {
		copy(tiff[0:2], "II")
	} else {
		copy(tiff[0:2], "MM")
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
	var out bytes.Buffer
	out.Write(raw[:2]) // SOI
	out.Write([]byte{0xFF, 0xE1})
	_ = binary.Write(&out, binary.BigEndian, segLen)
	out.Write(payload)
	out.Write(raw[2:])
	return out.Bytes()
}

func TestImageHelpersEXIFAndBounds(t *testing.T) {
	// Invalid image header
	if _, _, err := ValidateImageBounds([]byte("not-an-image"), 0, 0); err == nil {
		t.Fatal("expected error for invalid image header")
	}

	// Valid small PNG
	var pngBuf bytes.Buffer
	small := image.NewNRGBA(image.Rect(0, 0, 12, 8))
	small.SetNRGBA(0, 0, color.NRGBA{R: 200, G: 100, B: 50, A: 255})
	if err := png.Encode(&pngBuf, small); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	if _, _, err := ValidateImageBounds(pngBuf.Bytes(), 0, 0); err != nil {
		t.Fatalf("ValidateImageBounds valid PNG failed: %v", err)
	}
	if _, _, err := ValidateImageBounds(pngBuf.Bytes(), 5, 1000); !errors.Is(err, ErrImageTooLarge) {
		t.Fatalf("expected ErrImageTooLarge for maxDim, got %v", err)
	}
	if _, _, err := ValidateImageBounds(pngBuf.Bytes(), 100, 10); !errors.Is(err, ErrImageTooLarge) {
		t.Fatalf("expected ErrImageTooLarge for maxPixels, got %v", err)
	}

	// downscaleForPass01
	if b, m := downscaleForPass01(nil, []byte("fb"), "image/png", 10); string(b) != "fb" || m != "image/png" {
		t.Fatal("expected fallback for nil image")
	}
	if b, m := downscaleForPass01(small, []byte("fb"), "image/png", 100); string(b) != "fb" || m != "image/png" {
		t.Fatal("expected fallback when already small")
	}
	if b, m := downscaleForPass01(small, []byte("fb"), "image/png", 6); m != "image/jpeg" || len(b) == 0 {
		t.Fatalf("expected downscaled JPEG, got mime=%q len=%d", m, len(b))
	}

	// orientedCoords all orientations
	for orient := 1; orient <= 8; orient++ {
		_, _ = orientedCoords(1, 2, 10, 8, orient)
	}

	// applyEXIFOrientation on RGBA, YCbCr, and generic NRGBA
	rgba := image.NewRGBA(image.Rect(0, 0, 4, 3))
	ycbcr := image.NewYCbCr(image.Rect(0, 0, 4, 3), image.YCbCrSubsampleRatio444)
	if applyEXIFOrientation(rgba, 1) != rgba {
		t.Fatal("expected orient=1 to return src")
	}
	if applyEXIFOrientation(image.NewRGBA(image.Rect(0, 0, 0, 0)), 6).Bounds().Empty() != true {
		t.Fatal("expected empty image passthrough")
	}
	for _, orient := range []int{2, 3, 4, 5, 6, 7, 8} {
		outRGBA := applyEXIFOrientation(rgba, orient)
		outYCbCr := applyEXIFOrientation(ycbcr, orient)
		outNRGBA := applyEXIFOrientation(small, orient)
		if orient >= 5 {
			if outRGBA.Bounds().Dx() != 3 || outYCbCr.Bounds().Dx() != 3 || outNRGBA.Bounds().Dx() != 8 {
				t.Fatalf("expected swapped dims for orient %d", orient)
			}
		} else {
			if outRGBA.Bounds().Dx() != 4 || outYCbCr.Bounds().Dx() != 4 || outNRGBA.Bounds().Dx() != 12 {
				t.Fatalf("expected preserved dims for orient %d", orient)
			}
		}
	}

	// ycbcrToRGB clamp branches (low & high)
	if r, g, b := ycbcrToRGB(0, 255, 0); r != 0 || g != 47 || b != 225 {
		t.Fatalf("expected (0,47,225), got (%d,%d,%d)", r, g, b)
	}
	if r, g, b := ycbcrToRGB(0, 255, 255); r != 178 || g != 0 || b != 225 {
		t.Fatalf("expected (178,0,225), got (%d,%d,%d)", r, g, b)
	}
	if r, g, b := ycbcrToRGB(255, 0, 255); r != 255 || g != 209 || b != 29 {
		t.Fatalf("expected (255,209,29), got (%d,%d,%d)", r, g, b)
	}
	if r, g, b := ycbcrToRGB(255, 255, 0); r != 76 || g != 255 || b != 255 {
		t.Fatalf("expected (76,255,255), got (%d,%d,%d)", r, g, b)
	}
	if r, g, b := ycbcrToRGB(0, 0, 0); r != 0 || g != 135 || b != 0 {
		t.Fatalf("expected (0,135,0), got (%d,%d,%d)", r, g, b)
	}

	// readJPEGEXIFOrientation & parseTIFFOrientation
	if got := readJPEGEXIFOrientation([]byte("not-jpeg")); got != 1 {
		t.Fatalf("expected 1 for non-JPEG, got %d", got)
	}
	if got := parseTIFFOrientation([]byte("short")); got != 1 {
		t.Fatalf("expected 1 for short TIFF, got %d", got)
	}
	if got := parseTIFFOrientation([]byte("XX\x00\x2a\x00\x00\x00\x08")); got != 1 {
		t.Fatalf("expected 1 for bad byte order, got %d", got)
	}
	if got := parseTIFFOrientation([]byte("II\x00\x00\x08\x00\x00\x00")); got != 1 {
		t.Fatalf("expected 1 for bad TIFF magic, got %d", got)
	}
	if got := parseTIFFOrientation([]byte("II\x2a\x00\x04\x00\x00\x00")); got != 1 {
		t.Fatalf("expected 1 for bad IFD offset, got %d", got)
	}

	// Little-endian & big-endian EXIF JPEG normalize
	jpgLE := buildMinimalJPEGWithEXIF(t, binary.LittleEndian, 6)
	if got := readJPEGEXIFOrientation(jpgLE); got != 6 {
		t.Fatalf("expected LE orient 6, got %d", got)
	}
	jpgBE := buildMinimalJPEGWithEXIF(t, binary.BigEndian, 8)
	if got := readJPEGEXIFOrientation(jpgBE); got != 8 {
		t.Fatalf("expected BE orient 8, got %d", got)
	}
	jpgBadOrient := buildMinimalJPEGWithEXIF(t, binary.BigEndian, 99)
	if got := readJPEGEXIFOrientation(jpgBadOrient); got != 1 {
		t.Fatalf("expected invalid orient 99 -> 1, got %d", got)
	}

	imgOut, normBytes, normMime, err := normalizeImageForVision(jpgLE, "image/jpeg")
	if err != nil || normMime != "image/jpeg" || len(normBytes) == 0 || imgOut.Bounds().Dx() != 4 || imgOut.Bounds().Dy() != 6 {
		t.Fatalf("unexpected normalizeImageForVision oriented result: bounds=%v mime=%q err=%v", imgOut.Bounds(), normMime, err)
	}
	if _, _, _, err := normalizeImageForVision([]byte("bad"), "image/jpeg"); err == nil {
		t.Fatal("expected error for invalid bytes in normalizeImageForVision")
	}
	if _, normBytes2, normMime2, err := normalizeImageForVision(pngBuf.Bytes(), "image/png"); err != nil || normMime2 != "image/png" || len(normBytes2) != pngBuf.Len() {
		t.Fatalf("expected unoriented small PNG passthrough, mime=%q err=%v", normMime2, err)
	}
}

package vision

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/jpaquay/shelfbox/internal/aiclient"
	"github.com/jpaquay/shelfbox/internal/config"
	"google.golang.org/genai/interactions/models/decisions"
	"google.golang.org/genai/interactions/models/interactions"
	"google.golang.org/genai/interactions/models/operations"
)

const DefaultDecisionModel = config.DefaultDecisionModel

var ErrNoBooksDetected = errors.New("no books or comics detected in image")

// ScanTriage holds zero-token Pass 0 calibrated classification and routing telemetry
// produced by Gemini Decision 2.
type ScanTriage struct {
	Model              string  `json:"model"`
	LatencyMs          int64   `json:"latency_ms"`
	InputTokens        int     `json:"input_tokens"`
	OutputTokens       int     `json:"output_tokens"`
	ContainsBooksProb  float64 `json:"contains_books_prob"`
	ShotType           string  `json:"shot_type"`
	ShotConfidence     float64 `json:"shot_confidence"`
	ShelfTiers         int     `json:"shelf_tiers"`
	TiersConfidence    float64 `json:"tiers_confidence"`
	DensityScore       float64 `json:"density_score"`
	PrimaryMedia       string  `json:"primary_media"`
	MediaConfidence    float64 `json:"media_confidence"`
	HasFoliage         float64 `json:"has_foliage"`
	HasGlare           float64 `json:"has_glare"`
	HasNarrowSpines    float64 `json:"has_narrow_spines"`
	HasClutter         float64 `json:"has_clutter"`
	MainShelfTop       string  `json:"main_shelf_top,omitempty"`
	MainShelfTopConf   float64 `json:"main_shelf_top_conf,omitempty"`
	MainShelfBottom    string  `json:"main_shelf_bottom,omitempty"`
	MainShelfBotConf   float64 `json:"main_shelf_bottom_conf,omitempty"`
	UpperShelfReadable float64 `json:"upper_shelf_readable,omitempty"`
	LowerShelfReadable float64 `json:"lower_shelf_readable,omitempty"`
	RecommendedTiles   int     `json:"recommended_tiles"`
	Route              string  `json:"route"`
	SkippedPass1       bool    `json:"skipped_pass1"`
	ReaderModel        string  `json:"reader_model"`
	TileCount          int     `json:"tile_count"`
	FailedTiles        int     `json:"failed_tiles,omitempty"`
	TileRetries        int     `json:"tile_retries,omitempty"`
	PartialFailure     bool    `json:"partial_failure,omitempty"`
}

// ScanResult pairs detected books with optional Pass 0 Decision and tiling telemetry.
type ScanResult struct {
	Books          []DetectedBook `json:"books"`
	Triage         *ScanTriage    `json:"triage,omitempty"`
	TileCount      int            `json:"tile_count,omitempty"`
	FailedTiles    int            `json:"failed_tiles,omitempty"`
	TileRetries    int            `json:"tile_retries,omitempty"`
	PartialFailure bool           `json:"partial_failure,omitempty"`
}

// ScanProgress reports factual, real-time stage and tile progress during an active bookshelf scan.
type ScanProgress struct {
	Stage          string `json:"stage"`
	ScanMode       string `json:"scan_mode,omitempty"`
	Resolution     string `json:"resolution,omitempty"`
	Route          string `json:"route,omitempty"`
	ReaderModel    string `json:"reader_model,omitempty"`
	TotalTiles     int    `json:"total_tiles,omitempty"`
	CompletedTiles int    `json:"completed_tiles,omitempty"`
	FailedTiles    int    `json:"failed_tiles,omitempty"`
	RetriedTiles   int    `json:"retried_tiles,omitempty"`
	DetectedSoFar  int    `json:"detected_so_far,omitempty"`
	UpdatedAt      string `json:"updated_at,omitempty"`
}

// ProgressFunc receives live ScanProgress snapshots during bookshelf analysis.
type ProgressFunc func(ScanProgress)

// DetailedAnalyzer is an optional extension of Analyzer that also returns Pass 0 triage telemetry.
type DetailedAnalyzer interface {
	Analyzer
	AnalyzeBookshelfDetailed(ctx context.Context, imageBytes []byte, mimeType, apiKey, model, scanMode string) (*ScanResult, error)
}

// ProgressAnalyzer is an optional extension of DetailedAnalyzer that emits real-time ScanProgress updates.
type ProgressAnalyzer interface {
	DetailedAnalyzer
	AnalyzeBookshelfWithProgress(ctx context.Context, imageBytes []byte, mimeType, apiKey, model, scanMode string, onProgress ProgressFunc) (*ScanResult, error)
}

// SingleItemTriage holds zero-token Pass 0 calibrated classification and routing telemetry
// for single-book cover / barcode / spine identification via Gemini Decision 2.
type SingleItemTriage struct {
	Model            string  `json:"model"`
	LatencyMs        int64   `json:"latency_ms"`
	InputTokens      int     `json:"input_tokens"`
	OutputTokens     int     `json:"output_tokens"`
	ContainsBookProb float64 `json:"contains_book_prob"`
	ShotSubject      string  `json:"shot_subject"`
	SubjectConf      float64 `json:"subject_confidence"`
	TextLegibility   string  `json:"text_legibility"`
	LegibilityConf   float64 `json:"legibility_confidence"`
	PrimaryMedia     string  `json:"primary_media"`
	HasVisibleISBN   float64 `json:"has_visible_isbn"`
	Route            string  `json:"route"`
	ReaderModel      string  `json:"reader_model"`
	Escalated        bool    `json:"escalated,omitempty"`
}

// SingleItemResult pairs a single detected book/comic with optional Decision 2 triage telemetry.
type SingleItemResult struct {
	Book   *DetectedBook     `json:"book"`
	Triage *SingleItemTriage `json:"triage,omitempty"`
}

// SingleItemDetailedAnalyzer is an optional extension of Analyzer returning SingleItemTriage telemetry.
type SingleItemDetailedAnalyzer interface {
	Analyzer
	IdentifySingleItemDetailed(ctx context.Context, imageBytes []byte, mimeType, apiKey, model string) (*SingleItemResult, error)
}

func decisionAPIVersion(target aiclient.Target) string {
	if target.IsVertex() {
		return ""
	}
	return "v1beta"
}

// TriageSingleItem runs Pass 0 on a single-book photo using Gemini Decision 2
// (low-res image, zero output tokens) to route clear covers/barcodes to Gemini 3.5 Flash-Lite
// and reserve Gemini 4 Helium/Hydrogen for degraded, stylized, or single-spine shots.
func (g *GeminiAnalyzer) TriageSingleItem(ctx context.Context, imageBytes []byte, mimeType, apiKey string) (*SingleItemTriage, error) {
	if g == nil {
		return nil, ErrMissingAPIKey
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if g.runSingleTriageFunc != nil {
		return g.runSingleTriageFunc(ctx, imageBytes, mimeType, apiKey)
	}
	target, err := g.resolveTarget(apiKey)
	if err != nil {
		return nil, err
	}

	triageCtx, cancel := context.WithTimeout(ctx, g.singleTriageTimeout())
	defer cancel()

	client, err := g.getClient(target, decisionAPIVersion(target))
	if err != nil {
		return nil, fmt.Errorf("create genai client for single-item decision triage: %w", err)
	}
	if client == nil || client.Decisions == nil {
		return nil, fmt.Errorf("create genai client for single-item decision triage: nil decisions client")
	}

	encoded := base64.StdEncoding.EncodeToString(imageBytes)
	imgMime := mapImageMime(mimeType)
	lowRes := interactions.MediaResolutionLow

	input := decisions.NewInput([]decisions.DecisionInputContent{
		decisions.NewDecisionInputContent(interactions.ImageContent{
			Data:       &encoded,
			MimeType:   imgMime.ToPointer(),
			Resolution: &lowRes,
		}),
	})

	questions := map[string]decisions.Question{
		"contains_book": decisions.NewQuestion(decisions.NoulQuestion{
			Instructions: decisions.NewNoulQuestionInstructions("Does this photo show a book, comic album, manga, magazine, or book ISBN barcode?"),
		}),
		"shot_subject": decisions.NewQuestion(decisions.ChoiceQuestion{
			Instructions: decisions.NewChoiceQuestionInstructions("What is the main subject in this photo?"),
			Criteria: map[string]string{
				"front_cover":        "A front cover of a single book, comic album, or manga.",
				"back_cover_barcode": "A back cover or close-up showing an ISBN barcode or blurb.",
				"single_spine":       "A close-up of a single vertical book/comic spine (or 2-3 narrow spines).",
				"multi_book_shelf":   "A wider shelf view with many books.",
			},
		}),
		"text_legibility": decisions.NewQuestion(decisions.ChoiceQuestion{
			Instructions: decisions.NewChoiceQuestionInstructions("How easy is it to read the title, series, and author text in this photo?"),
			Criteria: map[string]string{
				"clear_large":       "Large, sharp, high-contrast printed title or clear ISBN digits.",
				"small_or_stylized": "Small print, ornate comic lettering, or dense back-cover text.",
				"degraded":          "Heavy glare, motion blur, low light, or partial occlusion.",
			},
		}),
		"primary_media": decisions.NewQuestion(decisions.ChoiceQuestion{
			Instructions: decisions.NewChoiceQuestionInstructions("Which publication category best fits this item?"),
			Criteria: map[string]string{
				"franco_belgian_bd": "European / Franco-Belgian comic album (bande dessinée).",
				"manga":             "Japanese manga volume.",
				"book":              "Standard novel, non-fiction book, or graphic novel.",
				"magazine":          "Periodical or magazine issue.",
			},
		}),
		"has_visible_isbn": decisions.NewQuestion(decisions.NoulQuestion{
			Instructions: decisions.NewNoulQuestionInstructions("Is a 10- or 13-digit ISBN number or ISBN barcode clearly printed and readable in the image?"),
		}),
	}

	t0 := time.Now()
	resp, err := client.Decisions.Create(triageCtx, operations.CreateDecisionRequest{
		Body: decisions.CreateDecisionRequest{
			Model:     DefaultDecisionModel,
			Input:     input,
			Questions: questions,
		},
	})
	latencyMs := time.Since(t0).Milliseconds()
	if err != nil {
		return nil, fmt.Errorf("single-item decision triage failed: %w", err)
	}
	if resp == nil || resp.CreateDecisionResponse == nil {
		return nil, fmt.Errorf("single-item decision triage returned empty response")
	}

	return parseSingleItemDecisionResponse(resp.CreateDecisionResponse, latencyMs), nil
}

func sanitizeDecisionFloat(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return v
}

func parseSingleItemDecisionResponse(res *decisions.CreateDecisionResponse, latencyMs int64) *SingleItemTriage {
	if res == nil {
		return &SingleItemTriage{
			Model:     DefaultDecisionModel,
			LatencyMs: latencyMs,
		}
	}
	ans := res.GetAnswers()
	inTok := 0
	outTok := 0
	if u := res.GetUsage(); u != nil {
		if u.TotalInputTokens != nil {
			inTok = *u.TotalInputTokens
		}
		if u.TotalOutputTokens != nil {
			outTok = *u.TotalOutputTokens
		}
	}
	noulVal := func(k string) float64 {
		if a, ok := ans[k]; ok && a.NoulAnswer != nil {
			return sanitizeDecisionFloat(a.NoulAnswer.Noul)
		}
		return 0
	}
	choiceVal := func(k string) (string, float64) {
		if a, ok := ans[k]; ok && a.ChoiceAnswer != nil {
			return a.ChoiceAnswer.Choice, sanitizeDecisionFloat(a.ChoiceAnswer.Confidence)
		}
		return "", 0
	}

	subject, subjectConf := choiceVal("shot_subject")
	legibility, legibilityConf := choiceVal("text_legibility")
	media, _ := choiceVal("primary_media")

	return &SingleItemTriage{
		Model:            DefaultDecisionModel,
		LatencyMs:        latencyMs,
		InputTokens:      inTok,
		OutputTokens:     outTok,
		ContainsBookProb: noulVal("contains_book"),
		ShotSubject:      subject,
		SubjectConf:      subjectConf,
		TextLegibility:   legibility,
		LegibilityConf:   legibilityConf,
		PrimaryMedia:     media,
		HasVisibleISBN:   noulVal("has_visible_isbn"),
	}
}

func planSingleItemFromTriage(triage *SingleItemTriage, requestedModel string) (route, readerModel string, res interactions.MediaResolution, maxSide, maxOut int) {
	req := strings.TrimSpace(requestedModel)
	if triage == nil {
		mdl := config.ModelGemini35FlashLite
		if req == config.ModelGemini4Hydrogen || req == config.ModelGemini35FlashLite {
			mdl = req
		}
		return "single_fast_fallback", mdl, interactions.MediaResolutionHigh, 1024, 512
	}
	if triage.ContainsBookProb < 0.25 {
		return "not_books", "", interactions.MediaResolutionLow, 0, 0
	}

	fastCoverOrBarcode := (triage.ShotSubject == "front_cover" || triage.ShotSubject == "back_cover_barcode") &&
		triage.TextLegibility != "degraded"
	if triage.TextLegibility == "clear_large" || fastCoverOrBarcode {
		res = interactions.MediaResolutionMedium
		if triage.HasVisibleISBN >= 0.45 {
			res = interactions.MediaResolutionHigh
		}
		mdl := config.ModelGemini35FlashLite
		if req == config.ModelGemini4Hydrogen {
			mdl = config.ModelGemini4Hydrogen
		}
		return "decision_single_fast", mdl, res, 1024, 512
	}

	// Degraded, stylized, or single-spine close-up: escalate to Helium (never Neon).
	mdl := config.ModelGemini4Helium
	if req == config.ModelGemini35FlashLite || req == config.ModelGemini4Hydrogen {
		mdl = req
	}
	return "decision_single_escalate", mdl, interactions.MediaResolutionHigh, 1280, 768
}

func buildSingleItemPrompt(triage *SingleItemTriage) string {
	if triage == nil {
		return singleItemPrompt
	}
	var b strings.Builder
	b.WriteString(singleItemPrompt)
	switch triage.ShotSubject {
	case "back_cover_barcode":
		b.WriteString("\nFocus carefully on reading every printed ISBN-13 / ISBN-10 digit near the barcode and the back-cover title/publisher.")
	case "single_spine":
		b.WriteString("\nThis is a vertical spine shot: read top-to-bottom/bottom-to-top lettering carefully, separating series_name, volume_number, title, and publisher.")
	case "front_cover":
		b.WriteString("\nThis is a front cover shot: distinguish the series banner, volume number, album/book title, authors, illustrators, and publisher logo.")
	}
	if triage.PrimaryMedia == "franco_belgian_bd" {
		b.WriteString("\nItem looks like a Franco-Belgian BD album: set item_type=\"comic\" and separate series_name, volume_number, and album title.")
	} else if triage.PrimaryMedia == "manga" {
		b.WriteString("\nItem looks like a manga volume: set item_type=\"manga\" and extract series_name and volume_number.")
	}
	if triage.HasVisibleISBN >= 0.45 {
		b.WriteString("\nRead the printed ISBN digits verbatim; leave isbn empty if any digit is unreadable.")
	}
	return b.String()
}

// TriageImage runs Pass 0 using Gemini Decision 2 (low-res image, zero output tokens)
// to measure scene framing, density, visual hazards, and coarse shelf boundaries.
func (g *GeminiAnalyzer) TriageImage(ctx context.Context, imageBytes []byte, mimeType, apiKey string) (*ScanTriage, error) {
	if g == nil {
		return nil, ErrMissingAPIKey
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	target, err := g.resolveTarget(apiKey)
	if err != nil {
		return nil, err
	}

	triageCtx, cancel := context.WithTimeout(ctx, g.triageTimeout())
	defer cancel()

	client, err := g.getClient(target, decisionAPIVersion(target))
	if err != nil {
		return nil, fmt.Errorf("create genai client for decision triage: %w", err)
	}
	if client == nil || client.Decisions == nil {
		return nil, fmt.Errorf("create genai client for decision triage: nil decisions client")
	}

	encoded := base64.StdEncoding.EncodeToString(imageBytes)
	imgMime := mapImageMime(mimeType)
	lowRes := interactions.MediaResolutionLow

	input := decisions.NewInput([]decisions.DecisionInputContent{
		decisions.NewDecisionInputContent(interactions.ImageContent{
			Data:       &encoded,
			MimeType:   imgMime.ToPointer(),
			Resolution: &lowRes,
		}),
	})

	questions := map[string]decisions.Question{
		"contains_books": decisions.NewQuestion(decisions.NoulQuestion{
			Instructions: decisions.NewNoulQuestionInstructions("Does this photo show at least one book, comic album, manga, or magazine?"),
		}),
		"shot_type": decisions.NewQuestion(decisions.ChoiceQuestion{
			Instructions: decisions.NewChoiceQuestionInstructions("Which framing best describes this bookshelf photo?"),
			Criteria: map[string]string{
				"single_item":          "A close-up of 1 to 3 individual books, covers, or barcodes.",
				"sparse_single_shelf":  "One main shelf containing roughly 4 to 24 books or comics.",
				"dense_single_shelf":   "One main full-height shelf tightly packed with 25 or more book/comic spines (possibly with cropped edges of shelves above/below).",
				"multi_shelf_bookcase": "Two or more full-height horizontal shelf tiers stacked vertically in the same photo.",
			},
		}),
		"full_shelf_tiers": decisions.NewQuestion(decisions.ChoiceQuestion{
			Instructions: decisions.NewChoiceQuestionInstructions("How many COMPLETE (full-height, readable) horizontal shelf tiers of books are visible in this photo? Do not count narrowly cropped edge slivers at the very top or bottom."),
			Criteria: map[string]string{
				"1":      "One complete shelf tier.",
				"2":      "Two complete shelf tiers.",
				"3":      "Three complete shelf tiers.",
				"4":      "Four complete shelf tiers.",
				"5_plus": "Five or more complete shelf tiers.",
			},
		}),
		"spine_density": decisions.NewQuestion(decisions.ScoreQuestion{
			Instructions: decisions.NewScoreQuestionInstructions("Estimate the total number of readable book/comic spines visible in the main shelf area(s) of this image."),
			Criteria: []string{
				"1 to 10 books",
				"11 to 25 books",
				"26 to 45 books",
				"46 to 75 books",
				"76 to 120 books",
				"More than 120 books",
			},
		}),
		"primary_media": decisions.NewQuestion(decisions.ChoiceQuestion{
			Instructions: decisions.NewChoiceQuestionInstructions("What is the primary type of printed collection shown on the shelves?"),
			Criteria: map[string]string{
				"franco_belgian_bd": "European / Franco-Belgian comic albums (bandes dessinées) with tall thin spines.",
				"manga":             "Japanese manga volumes or pocket comics.",
				"novels_nonfiction": "Standard paperback or hardcover novels and non-fiction books.",
				"mixed":             "A substantial mix of comics/graphic novels and standard books.",
			},
		}),
		"recommended_horizontal_tiles": decisions.NewQuestion(decisions.ChoiceQuestion{
			Instructions: decisions.NewChoiceQuestionInstructions("To read every spine accurately at ~18-24 spines per tile, how many horizontal overlapping strips should each shelf row be split into?"),
			Criteria: map[string]string{
				"1": "No horizontal split needed (<= 24 spines per shelf).",
				"2": "Split each shelf into 2 overlapping horizontal halves (25-48 spines or narrow portrait image).",
				"3": "Split each shelf into 3 overlapping horizontal thirds (49+ spines across a wide landscape shelf).",
			},
		}),
		"main_shelf_top": decisions.NewQuestion(decisions.ChoiceQuestion{
			Instructions: decisions.NewChoiceQuestionInstructions("For the PRIMARY (most complete, central) shelf of books in this photo, roughly how far from the top edge of the image do its book spines START?"),
			Criteria: map[string]string{
				"y000":  "Near the very top (0% to 10% from top).",
				"y150":  "Around 10% to 20% from top (below a thin top shelf edge or plank).",
				"y250":  "Around 20% to 35% from top.",
				"multi": "Not applicable because multiple equal full-height shelves fill the entire photo vertically.",
			},
		}),
		"main_shelf_bottom": decisions.NewQuestion(decisions.ChoiceQuestion{
			Instructions: decisions.NewChoiceQuestionInstructions("For the PRIMARY (most complete, central) shelf of books in this photo, roughly how far from the top edge of the image do its book spines END (resting on the wooden shelf plank)?"),
			Criteria: map[string]string{
				"y700":  "Around 65% to 75% from top (with another readable shelf visible below).",
				"y800":  "Around 75% to 86% from top.",
				"y950":  "Near the very bottom (86% to 100% from top).",
				"multi": "Not applicable because multiple equal full-height shelves fill the entire photo vertically.",
			},
		}),
		"upper_shelf_readable": decisions.NewQuestion(decisions.NoulQuestion{
			Instructions: decisions.NewNoulQuestionInstructions("Above the main shelf plank near the top of this photo, is there a secondary shelf with at least 40% of its book spine heights visible and readable (ignoring tiny cropped slivers)?"),
		}),
		"lower_shelf_readable": decisions.NewQuestion(decisions.NoulQuestion{
			Instructions: decisions.NewNoulQuestionInstructions("Below the main shelf plank near the bottom of this photo, is there a secondary shelf with at least 40% of its book spine heights visible and readable (ignoring board games or tiny slivers)?"),
		}),
		"has_foliage": decisions.NewQuestion(decisions.NoulQuestion{
			Instructions: decisions.NewNoulQuestionInstructions("Are hanging plants, vines, or leaves partially covering some of the book spines?"),
		}),
		"has_glare": decisions.NewQuestion(decisions.NoulQuestion{
			Instructions: decisions.NewNoulQuestionInstructions("Is strong light glare or dark reflection obscuring titles on any spines?"),
		}),
		"has_narrow_spines": decisions.NewQuestion(decisions.NoulQuestion{
			Instructions: decisions.NewNoulQuestionInstructions("Are many spines very thin/narrow and tightly packed (requiring frontier high-resolution reading)?"),
		}),
		"has_non_book_clutter": decisions.NewQuestion(decisions.NoulQuestion{
			Instructions: decisions.NewNoulQuestionInstructions("Are non-book objects (board games, toy cars, speakers, plants, figurines) visible on or near the shelves?"),
		}),
	}

	t0 := time.Now()
	resp, err := client.Decisions.Create(triageCtx, operations.CreateDecisionRequest{
		Body: decisions.CreateDecisionRequest{
			Model:     DefaultDecisionModel,
			Input:     input,
			Questions: questions,
		},
	})
	latencyMs := time.Since(t0).Milliseconds()
	if err != nil {
		return nil, fmt.Errorf("decision triage failed: %w", err)
	}
	if resp == nil || resp.CreateDecisionResponse == nil {
		return nil, fmt.Errorf("decision triage returned empty response")
	}

	triage := parseDecisionResponse(resp.CreateDecisionResponse, latencyMs)
	return triage, nil
}

func parseDecisionResponse(res *decisions.CreateDecisionResponse, latencyMs int64) *ScanTriage {
	if res == nil {
		return &ScanTriage{
			Model:            DefaultDecisionModel,
			LatencyMs:        latencyMs,
			ShelfTiers:       1,
			RecommendedTiles: 2,
		}
	}
	ans := res.GetAnswers()
	inTok := 0
	outTok := 0
	if u := res.GetUsage(); u != nil {
		if u.TotalInputTokens != nil {
			inTok = *u.TotalInputTokens
		}
		if u.TotalOutputTokens != nil {
			outTok = *u.TotalOutputTokens
		}
	}

	noulVal := func(k string) float64 {
		if a, ok := ans[k]; ok && a.NoulAnswer != nil {
			return sanitizeDecisionFloat(a.NoulAnswer.Noul)
		}
		return 0
	}
	choiceVal := func(k string) (string, float64) {
		if a, ok := ans[k]; ok && a.ChoiceAnswer != nil {
			return a.ChoiceAnswer.Choice, sanitizeDecisionFloat(a.ChoiceAnswer.Confidence)
		}
		return "", 0
	}
	scoreVal := func(k string) float64 {
		if a, ok := ans[k]; ok && a.ScoreAnswer != nil {
			return sanitizeDecisionFloat(a.ScoreAnswer.Score)
		}
		return 0
	}

	shot, shotConf := choiceVal("shot_type")
	tiersStr, tiersConf := choiceVal("full_shelf_tiers")
	tiers := 1
	switch tiersStr {
	case "2":
		tiers = 2
	case "3":
		tiers = 3
	case "4":
		tiers = 4
	case "5_plus":
		tiers = 5
	}
	media, mediaConf := choiceVal("primary_media")
	topBand, topConf := choiceVal("main_shelf_top")
	botBand, botConf := choiceVal("main_shelf_bottom")
	tilesStr, _ := choiceVal("recommended_horizontal_tiles")
	recTiles := 2
	switch tilesStr {
	case "1":
		recTiles = 1
	case "3":
		recTiles = 3
	}

	return &ScanTriage{
		Model:              DefaultDecisionModel,
		LatencyMs:          latencyMs,
		InputTokens:        inTok,
		OutputTokens:       outTok,
		ContainsBooksProb:  noulVal("contains_books"),
		ShotType:           shot,
		ShotConfidence:     shotConf,
		ShelfTiers:         tiers,
		TiersConfidence:    tiersConf,
		DensityScore:       scoreVal("spine_density"),
		PrimaryMedia:       media,
		MediaConfidence:    mediaConf,
		HasFoliage:         noulVal("has_foliage"),
		HasGlare:           noulVal("has_glare"),
		HasNarrowSpines:    noulVal("has_narrow_spines"),
		HasClutter:         noulVal("has_non_book_clutter"),
		MainShelfTop:       topBand,
		MainShelfTopConf:   topConf,
		MainShelfBottom:    botBand,
		MainShelfBotConf:   botConf,
		UpperShelfReadable: noulVal("upper_shelf_readable"),
		LowerShelfReadable: noulVal("lower_shelf_readable"),
		RecommendedTiles:   recTiles,
	}
}

func planFromTriage(triage *ScanTriage, _ int, scanMode, requestedModel string) (bands []shelfBand, route string, readerModel string, skipPass1 bool, directSingle bool) {
	readerModel = strings.TrimSpace(requestedModel)
	if readerModel == "" {
		readerModel = config.DefaultVisionModel
	}
	if triage == nil {
		return nil, "layout_fallback", readerModel, false, false
	}

	if triage.ContainsBooksProb < 0.20 {
		return nil, "not_books", readerModel, true, false
	}

	if triage.ShotType == "single_item" && triage.ShotConfidence >= 0.75 && triage.DensityScore < 0.8 {
		singleModel := config.ModelGemini35FlashLite
		if triage.HasGlare >= 0.45 || triage.HasNarrowSpines >= 0.55 {
			singleModel = config.DefaultVisionModel
		}
		return nil, "single_item", singleModel, true, true
	}

	if triage.ShotType != "multi_shelf_bookcase" &&
		triage.MainShelfTop != "" && triage.MainShelfTop != "multi" &&
		triage.MainShelfBottom != "" && triage.MainShelfBottom != "multi" &&
		triage.MainShelfTopConf >= 0.55 && triage.MainShelfBotConf >= 0.55 {
		y0 := mapTopCoord(triage.MainShelfTop)
		y1 := mapBottomCoord(triage.MainShelfBottom)
		if y1-y0 >= 300 {
			estMain := estimateBooksFromTriage(triage)
			if triage.RecommendedTiles == 1 && triage.DensityScore < 1.8 {
				estMain = 18
			}
			bands = append(bands, shelfBand{
				Box2D:          [4]int{y0, 0, y1, 1000},
				EstimatedBooks: estMain,
				Visibility:     "full",
			})

			// Add readable secondary shelves directly above/below without calling Pass 1.
			if triage.UpperShelfReadable >= 0.85 && y0 >= 110 {
				bands = append([]shelfBand{{
					Box2D:          [4]int{0, 0, clampCoord(y0 + 25), 1000},
					EstimatedBooks: max(20, estMain-8),
					Visibility:     "partial",
				}}, bands...)
			}
			if triage.LowerShelfReadable >= 0.72 && (1000-y1) >= 180 {
				bands = append(bands, shelfBand{
					Box2D:          [4]int{clampCoord(y1 - 25), 0, 1000, 1000},
					EstimatedBooks: max(20, estMain-6),
					Visibility:     "partial",
				})
			}

			// Wide clear shelves with low density & no glare/tiny-spine hazards route to fast Helium.
			if (strings.TrimSpace(requestedModel) == "" || readerModel == config.DefaultPaidVisionModel) &&
				triage.DensityScore < 2.0 && triage.HasNarrowSpines < 0.55 && triage.HasGlare < 0.45 {
				readerModel = config.DefaultVisionModel
				return bands, "decision_fast_shelf", readerModel, true, false
			}
			return bands, "decision_single_shelf", readerModel, true, false
		}
	}

	if triage.ShotType == "multi_shelf_bookcase" &&
		triage.ShelfTiers >= 2 && triage.ShelfTiers <= 4 &&
		triage.TiersConfidence >= 0.80 &&
		triage.MainShelfTop == "multi" && triage.MainShelfBottom == "multi" {
		k := triage.ShelfTiers
		bandH := 1000.0 / float64(k)
		estPerTier := max(24, int(math.Round(estimateTotalBooks(triage.DensityScore)/float64(k))))
		for i := 0; i < k; i++ {
			ymin := clampCoord(int(math.Round(float64(i)*bandH)) - 25)
			ymax := clampCoord(int(math.Round(float64(i+1)*bandH)) + 25)
			if i == 0 {
				ymin = 0
			}
			if i == k-1 {
				ymax = 1000
			}
			bands = append(bands, shelfBand{
				Box2D:          [4]int{ymin, 0, ymax, 1000},
				EstimatedBooks: estPerTier,
				Visibility:     "full",
			})
		}
		return bands, "decision_multi_tier", readerModel, true, false
	}

	return nil, "layout_fallback", readerModel, false, false
}

func mapTopCoord(tag string) int {
	switch tag {
	case "y000":
		return 0
	case "y150":
		return 125
	case "y250":
		return 195
	default:
		return 120
	}
}

func mapBottomCoord(tag string) int {
	switch tag {
	case "y700":
		return 755
	case "y800":
		return 870
	case "y950":
		return 1000
	default:
		return 870
	}
}

func estimateBooksFromTriage(t *ScanTriage) int {
	switch t.RecommendedTiles {
	case 1:
		if t.DensityScore < 1.5 {
			return 18
		}
		return 24
	case 3:
		return max(52, int(math.Round(estimateTotalBooks(t.DensityScore)*0.7)))
	default:
		return max(30, int(math.Round(estimateTotalBooks(t.DensityScore)*0.65)))
	}
}

func estimateTotalBooks(densityScore float64) float64 {
	// Score criteria midpoints: [5, 18, 35, 60, 98, 145]
	anchors := []float64{5, 18, 35, 60, 98, 145}
	if math.IsNaN(densityScore) || densityScore <= 0 {
		return anchors[0]
	}
	if densityScore >= float64(len(anchors)-1) {
		return anchors[len(anchors)-1]
	}
	lo := int(math.Floor(densityScore))
	hi := min(lo+1, len(anchors)-1)
	frac := densityScore - float64(lo)
	return anchors[lo]*(1-frac) + anchors[hi]*frac
}

func buildAdaptiveTilePrompt(triage *ScanTriage) string {
	if triage == nil {
		return tileShelfPrompt
	}

	var b strings.Builder
	b.WriteString(`Perform an exhaustive, spine-by-spine inventory of EVERY identifiable book, comic album, manga, graphic novel, or magazine visible in this cropped shelf section.

Core Instructions:
1. Sweep strictly LEFT TO RIGHT across EVERY readable physical spine in this crop (plus any book lying horizontally on top). Assign one "box_2d" ([ymin, xmin, ymax, xmax] normalized 0..1000) per physical spine.
2. NEVER merge consecutive volumes into one entry, and NEVER extrapolate/invent missing volumes from neighbor order — read the ACTUAL printed number/title on each spine independently (real shelves often skip numbers, e.g. Intégrale 1-2 then Tome 1, 3, 4, 5, 7, 8). If two identical physical copies sit side-by-side, emit BOTH with separate box_2d.
3. Read vertical text (top-to-bottom or bottom-to-top) carefully. Use adjacent matching spines in a series run to keep "series_name", "authors", "illustrators", "publisher", and "language" consistent while reading each book's own printed volume and title.
4. Set "item_type" ("comic", "manga", "graphic_novel", "magazine", "book") and ISO 639-1 "language" ("fr", "en", "nl", "de", "jp", etc.).
5. Set "isbn" to "" unless an actual 10- or 13-digit ISBN is physically printed and legible in the image — NEVER fabricate an ISBN.
6. Anti-noise rule: ONLY emit books where you can identify the title OR series+volume (or clear readable title words in raw_spine_text). Do NOT emit placeholder items like "Unknown", "Illegible", "Untitled", "Album BD", or "White spine" for completely unreadable spines or cut slivers.`)

	switch triage.PrimaryMedia {
	case "manga":
		b.WriteString("\n- Collection focus (Manga): separate manga \"series_name\", \"volume_number\", publisher (Glénat, Kana, Pika, Ki-oon, Kazé, VIZ, Kodansha, etc.), and set \"item_type\" = \"manga\".")
	case "novels_nonfiction":
		b.WriteString("\n- Collection focus (Books): extract full book title, subtitle if printed, author(s), publisher, and set \"item_type\" = \"book\" (or \"graphic_novel\" when appropriate).")
	default:
		b.WriteString("\n- Collection focus (Franco-Belgian BD & Graphic Novels): never skip thin BD spines; separate \"series_name\" (e.g. \"Astérix\", \"Tintin\", \"Spirou et Fantasio\", \"Johan et Pirlouit\", \"Yoko Tsuno\", \"Thorgal\", \"Blacksad\", \"Lanfeust de Troy\"), \"volume_number\" (\"1\", \"13\", \"X\", \"Intégrale 1-2\", \"HS1\"), album \"title\", and publisher (Dargaud, Dupuis, Casterman, Glénat, Delcourt, Soleil, Le Lombard, Paquet, Aire Libre, Allary, Robert Laffont, Fluide Glacial, etc.).")
	}

	if triage.HasFoliage >= 0.60 {
		b.WriteString("\n- Foliage occlusion present: read visible letters around hanging vines/leaves and combine with publisher/author/series cues; mark partially obscured items \"medium\".")
	}
	if triage.HasGlare >= 0.45 {
		b.WriteString("\n- Light glare present: look carefully along un-glared edges and series typography without guessing unread digits.")
	}
	if triage.HasClutter >= 0.60 {
		b.WriteString("\n- Non-book clutter present: strictly ignore board games, toy cars, speakers, potted plants, figurines, and wooden dividers.")
	}

	return b.String()
}

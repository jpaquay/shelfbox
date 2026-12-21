package vision

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/jpaquay/shelfbox/internal/config"
	"google.golang.org/genai"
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

// DetailedAnalyzer is an optional extension of Analyzer that also returns Pass 0 triage telemetry.
type DetailedAnalyzer interface {
	Analyzer
	AnalyzeBookshelfDetailed(ctx context.Context, imageBytes []byte, mimeType, apiKey, model, scanMode string) (*ScanResult, error)
}

// TriageImage runs Pass 0 using Gemini Decision 2 (low-res image, zero output tokens)
// to measure scene framing, density, visual hazards, and coarse shelf boundaries.
func (g *GeminiAnalyzer) TriageImage(ctx context.Context, imageBytes []byte, mimeType, apiKey string) (*ScanTriage, error) {
	target, err := g.resolveTarget(apiKey)
	if err != nil {
		return nil, err
	}

	triageCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()

	client, err := g.getClient(target, "v1beta")
	if err != nil {
		return nil, fmt.Errorf("create genai client for decision triage: %w", err)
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
		APIVersion: genai.Ptr("v1beta"),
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
			return a.NoulAnswer.Noul
		}
		return 0
	}
	choiceVal := func(k string) (string, float64) {
		if a, ok := ans[k]; ok && a.ChoiceAnswer != nil {
			return a.ChoiceAnswer.Choice, a.ChoiceAnswer.Confidence
		}
		return "", 0
	}
	scoreVal := func(k string) float64 {
		if a, ok := ans[k]; ok && a.ScoreAnswer != nil {
			return a.ScoreAnswer.Score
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
		return nil, "single_item", readerModel, true, true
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
	if densityScore <= 0 {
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

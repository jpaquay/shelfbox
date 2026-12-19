package vision

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"google.golang.org/genai"
	"google.golang.org/genai/interactions/models/interactions"
	"google.golang.org/genai/interactions/models/operations"
)

var ErrMissingAPIKey = errors.New("GEMINI_API_KEY is not configured")

const (
	ScanModeFullShelf   = "full_shelf"
	ScanModeSingleShelf = "single_shelf"
)

// DetectedBook represents a single book or comic spine/cover detected in a photo.
type DetectedBook struct {
	Box2D        [4]int `json:"box_2d"` // [ymin, xmin, ymax, xmax] normalized 0..1000
	RawSpineText string `json:"raw_spine_text"`
	Title        string `json:"title"`
	Subtitle     string `json:"subtitle"`
	SeriesName   string `json:"series_name"`
	VolumeNumber string `json:"volume_number"`
	Authors      string `json:"authors"`
	Illustrators string `json:"illustrators"`
	Publisher    string `json:"publisher"`
	ItemType     string `json:"item_type"` // book, comic, manga, graphic_novel, magazine
	Language     string `json:"language"`  // fr, en, nl, de, jp, etc.
	ISBN         string `json:"isbn"`
	Confidence   string `json:"confidence"` // high, medium, low
}

// Analyzer abstracts bookshelf and single-item vision detection for testability.
type Analyzer interface {
	AnalyzeBookshelf(ctx context.Context, imageBytes []byte, mimeType, apiKey, model, scanMode string) ([]DetectedBook, error)
	IdentifySingleItem(ctx context.Context, imageBytes []byte, mimeType, apiKey, model string) (*DetectedBook, error)
}

// GeminiAnalyzer calls the Gemini Interactions API using google.golang.org/genai.
type GeminiAnalyzer struct {
	DefaultAPIKey string
	DefaultModel  string
}

func NewGeminiAnalyzer(defaultAPIKey, defaultModel string) *GeminiAnalyzer {
	if strings.TrimSpace(defaultModel) == "" {
		defaultModel = "gemini-4-neon"
	}
	return &GeminiAnalyzer{
		DefaultAPIKey: strings.TrimSpace(defaultAPIKey),
		DefaultModel:  strings.TrimSpace(defaultModel),
	}
}

const shelfPrompt = `Analyze this bookshelf photograph and detect every identifiable book, comic strip (bande dessinée / BD), manga, graphic novel, or magazine spine visible.

Instructions:
1. Return a bounding box "box_2d" as [ymin, xmin, ymax, xmax] normalized to 0..1000 for EVERY identifiable physical spine or front-facing book, strictly LEFT TO RIGHT.
2. Read vertical (top-to-bottom or bottom-to-top), rotated, or partially obscured spines (e.g. behind hanging plants/vines or light glare) carefully using visible characters and adjacent spine style. Ignore non-book objects (board games, toy cars, potted plants, speakers, wooden shelves).
3. NEVER collapse consecutive volumes into one entry and NEVER extrapolate/invent missing volume numbers: read the ACTUAL printed volume number on each physical spine independently (real shelves often have gaps, e.g. Intégrale 1-2 followed by Tome 1, 3, 4, 5, 7, 8 with 2 and 6 absent). Keep identical physical duplicate copies sitting side-by-side as separate items with distinct box_2d.
4. Pay special attention to Franco-Belgian / European comics (BD): separate "series_name", album "title", and "volume_number" ("1", "12", "X", "HS1", "Intégrale 1-2", etc.), and recognize publishers (Dupuis, Dargaud, Casterman, Le Lombard, Glénat, Delcourt, Soleil, Paquet, Aire Libre, Allary, Robert Laffont, Fluide Glacial, Bamboo, Standaard Uitgeverij, etc.).
5. Use "item_type" = "comic" for Franco-Belgian/European BD or comics, "manga" for manga, "graphic_novel" for standalone graphic novels, "magazine" for periodicals, and "book" for standard books. Set "language" to an ISO 639-1 code ("fr", "en", "nl", "de", etc.).
6. Set "isbn" to "" unless a 10- or 13-digit ISBN is literally printed and clearly legible in the photo — NEVER guess an ISBN from memory.
7. Anti-noise & confidence rule: ONLY emit books where you can read at least the title OR series+volume (or clear identifying words in raw_spine_text). Skip completely illegible spines or clipped sliver edges rather than emitting generic placeholders like "Unknown", "Illegible", or "White spine". Set "confidence" to "high" when clearly legible, or "medium"/"low" when partially obscured or inferred from clear markings.`

const fullBookcasePrompt = `Analyze this FULL BOOKCASE photograph containing multiple shelf tiers and dozens of books and comic albums. Perform an exhaustive, systematic batch inventory across EVERY shelf in the frame.

Instructions:
1. Sweep systematically TOP SHELF TO BOTTOM SHELF, and strictly LEFT TO RIGHT within each shelf tier.
2. Detect EVERY identifiable physical book, comic album (bande dessinée / BD), manga, graphic novel, or magazine — including thin Franco-Belgian BD spines, horizontally stacked books, leaning/front-facing books, and readable edge spines. Ignore non-book objects (board games, toy cars, plants, wooden dividers).
3. NEVER collapse a multi-volume series run into a single item, and NEVER extrapolate/invent missing volume numbers: read the ACTUAL printed volume number on each physical spine independently (real shelves often skip volumes, e.g. 1, 3, 4, 5, 7, 8). Emit identical physical duplicate copies sitting side-by-side as separate items with distinct box_2d.
4. Use neighbor context across matching adjacent spines in a series run to keep "series_name", "authors", "illustrators", "publisher", and "language" consistent when individual spines omit the author or series header.
5. Pay special attention to Franco-Belgian / European comics (Dupuis, Dargaud, Casterman, Le Lombard, Glénat, Delcourt, Soleil, Paquet, Aire Libre, Allary, Robert Laffont, Fluide Glacial, Bamboo, Standaard Uitgeverij, etc.): separate "series_name", album "title", and "volume_number" ("1", "12", "X", "HS1", "Intégrale 1-2", etc.), and set "item_type" = "comic" (or "manga", "graphic_novel", "magazine", "book").
6. Set "language" to an ISO 639-1 code ("fr", "en", "nl", "de", etc.) when identifiable.
7. Set "isbn" to "" unless a 10- or 13-digit ISBN is literally printed and legible in the image — NEVER guess an ISBN from memory.
8. Anti-noise & confidence rule:
   - ONLY emit items where at least the title OR series+volume (or clear identifying text in raw_spine_text) is readable; skip completely unreadable spines rather than emitting "Unknown", "Illegible", "Untitled", or "White spine" placeholders.
   - "high": title and/or series + volume clearly legible.
   - "medium": partially obscured (e.g. by hanging vines/plants or glare) or inferred from clear spine markings + series context.
   - "low": partially readable text in raw_spine_text with low certainty.`

const tileShelfPrompt = `Perform an exhaustive, spine-by-spine inventory of EVERY identifiable book, comic album (bande dessinée / BD), manga, graphic novel, or magazine visible in this cropped shelf section.

Instructions:
1. Sweep strictly LEFT TO RIGHT across EVERY readable physical spine in this crop (plus any book lying horizontally on top). Assign one "box_2d" ([ymin, xmin, ymax, xmax] normalized 0..1000) per physical spine.
2. NEVER skip readable thin Franco-Belgian BD spines and NEVER merge consecutive volumes into one entry. NEVER extrapolate/invent missing volumes from neighbor order — read the ACTUAL printed number/title on each spine independently (real shelves often skip numbers, e.g. Intégrale 1-2 then Tome 1, 3, 4, 5, 7, 8). If two identical copies sit side-by-side, emit BOTH with separate box_2d.
3. Read vertical text (top-to-bottom or bottom-to-top) carefully. Use adjacent matching spines in a series run to fill consistent "series_name", "authors", "illustrators", "publisher", and "language", while reading each album's own printed "volume_number" and "title".
4. Handle hanging plants/vines and light glare carefully: read all visible letters around leaves/glare and combine with publisher/author/series visual cues; mark uncertain readings "medium". Ignore non-book items (plants, wooden planks/dividers, board games, toys).
5. Recognize Franco-Belgian BD metadata accurately: separate "series_name" (e.g. "Astérix", "Tintin", "Spirou et Fantasio", "Johan et Pirlouit", "Boule et Bill", "Yoko Tsuno", "Thorgal", "Largo Winch", "Blacksad", "Lanfeust de Troy"), "volume_number" ("1", "13", "X", "Intégrale 1-2", "HS1"), album "title", and publisher (Dargaud, Dupuis, Casterman, Glénat, Delcourt, Soleil, Le Lombard, Paquet, Aire Libre, Allary, Robert Laffont, Fluide Glacial, etc.).
6. Set "item_type" ("comic", "manga", "graphic_novel", "magazine", "book") and ISO 639-1 "language" ("fr", "en", "nl", etc.).
7. Set "isbn" to "" unless an actual 10- or 13-digit ISBN is physically printed and legible in the image — NEVER fabricate an ISBN.
8. Anti-noise rule: ONLY emit books where you can identify the title OR series+volume (or clear readable title words in raw_spine_text). Do NOT emit placeholder items like "Unknown", "Illegible", "Untitled", "Album BD", or "White spine" for completely unreadable spines or cut slivers.`

const singleItemPrompt = `Identify this single book or comic album from its cover, spine, or back-cover ISBN barcode.
Extract the ISBN-13 or ISBN-10 only if literally visible in the image, plus title, subtitle, series_name, volume_number, authors, illustrators, publisher, item_type ("book", "comic", "manga", "graphic_novel", "magazine"), and language (ISO 639-1). Return a bounding box [0, 0, 1000, 1000] if the whole image is the item.`

var shelfSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"items": map[string]any{
			"type": "array",
			"items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"box_2d": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "integer"},
						"description": "2D bounding box [ymin, xmin, ymax, xmax] normalized 0..1000.",
					},
					"raw_spine_text": map[string]any{"type": "string"},
					"title":          map[string]any{"type": "string"},
					"subtitle":       map[string]any{"type": "string"},
					"series_name":    map[string]any{"type": "string"},
					"volume_number":  map[string]any{"type": "string"},
					"authors":        map[string]any{"type": "string"},
					"illustrators":   map[string]any{"type": "string"},
					"publisher":      map[string]any{"type": "string"},
					"item_type":      map[string]any{"type": "string"},
					"language":       map[string]any{"type": "string"},
					"isbn":           map[string]any{"type": "string"},
					"confidence":     map[string]any{"type": "string"},
				},
				"required": []string{"box_2d", "title", "item_type", "confidence"},
			},
		},
	},
	"required": []string{"items"},
}

type shelfResponse struct {
	Items []DetectedBook `json:"items"`
}

func resolutionForMode(scanMode string) interactions.MediaResolution {
	if strings.TrimSpace(scanMode) == ScanModeSingleShelf {
		return interactions.MediaResolutionHigh
	}
	return interactions.MediaResolutionUltraHigh
}

func (g *GeminiAnalyzer) AnalyzeBookshelf(ctx context.Context, imageBytes []byte, mimeType, apiKey, model, scanMode string) ([]DetectedBook, error) {
	res, err := g.AnalyzeBookshelfDetailed(ctx, imageBytes, mimeType, apiKey, model, scanMode)
	if err != nil {
		return nil, err
	}
	return res.Books, nil
}

func (g *GeminiAnalyzer) AnalyzeBookshelfDetailed(ctx context.Context, imageBytes []byte, mimeType, apiKey, model, scanMode string) (*ScanResult, error) {
	return g.analyzeDetailed(ctx, imageBytes, mimeType, apiKey, model, scanMode)
}

func (g *GeminiAnalyzer) analyzeSinglePass(ctx context.Context, imageBytes []byte, mimeType, apiKey, model, scanMode string) ([]DetectedBook, error) {
	prompt := fullBookcasePrompt
	maxTokens := 32768
	if strings.TrimSpace(scanMode) == ScanModeSingleShelf {
		prompt = shelfPrompt
		maxTokens = 16384
	}
	outText, err := g.runVisionInteractionWithConfig(
		ctx,
		prompt,
		shelfSchema,
		imageBytes,
		mimeType,
		apiKey,
		model,
		resolutionForMode(scanMode),
		interactions.ThinkingLevelLow,
		maxTokens,
	)
	if err != nil {
		return nil, err
	}
	return ParseAndSortShelfResponse(outText)
}

func (g *GeminiAnalyzer) IdentifySingleItem(ctx context.Context, imageBytes []byte, mimeType, apiKey, model string) (*DetectedBook, error) {
	outText, err := g.runVisionInteraction(ctx, singleItemPrompt, shelfSchema, imageBytes, mimeType, apiKey, model, interactions.MediaResolutionHigh, 4096)
	if err != nil {
		return nil, err
	}
	items, err := ParseAndSortShelfResponse(outText)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("no book or barcode detected in image")
	}
	return &items[0], nil
}

func (g *GeminiAnalyzer) runVisionInteraction(ctx context.Context, prompt string, schema map[string]any, imageBytes []byte, mimeType, apiKey, model string, res interactions.MediaResolution, maxOutputTokens int) (string, error) {
	return g.runVisionInteractionWithConfig(ctx, prompt, schema, imageBytes, mimeType, apiKey, model, res, "", maxOutputTokens)
}

func (g *GeminiAnalyzer) runVisionInteractionWithConfig(
	ctx context.Context,
	prompt string,
	schema map[string]any,
	imageBytes []byte,
	mimeType, apiKey, model string,
	res interactions.MediaResolution,
	thinking interactions.ThinkingLevel,
	maxOutputTokens int,
) (string, error) {
	key := strings.TrimSpace(apiKey)
	if key == "" {
		key = g.DefaultAPIKey
	}
	if key == "" {
		return "", ErrMissingAPIKey
	}

	mdl := strings.TrimSpace(model)
	if mdl == "" {
		mdl = g.DefaultModel
	}
	if mdl == "" {
		mdl = "gemini-4-neon"
	}

	client, err := genai.NewClient(ctx, &genai.ClientConfig{
		APIKey: key,
	})
	if err != nil {
		return "", fmt.Errorf("create genai client: %w", err)
	}

	encoded := base64.StdEncoding.EncodeToString(imageBytes)
	imgMime := mapImageMime(mimeType)

	contents := []interactions.Content{
		interactions.NewContent(interactions.TextContent{
			Text: prompt,
		}),
		interactions.NewContent(interactions.ImageContent{
			Data:       &encoded,
			MimeType:   imgMime.ToPointer(),
			Resolution: &res,
		}),
	}

	format := interactions.NewCreateModelInteractionResponseFormat(
		interactions.NewResponseFormat(interactions.TextResponseFormat{
			MimeType: interactions.TextResponseFormatMimeTypeApplicationJSON.ToPointer(),
			Schema:   schema,
		}),
	)

	storeFalse := false
	input := interactions.NewInteractionsInput(contents)
	reqBody := interactions.CreateModelInteraction{
		Model:          interactions.Model(mdl),
		Input:          &input,
		ResponseFormat: &format,
		Store:          &storeFalse,
	}

	var genCfg *interactions.GenerationConfig
	if maxOutputTokens > 0 || thinking != "" {
		genCfg = &interactions.GenerationConfig{}
		if maxOutputTokens > 0 {
			genCfg.MaxOutputTokens = genai.Ptr(maxOutputTokens)
		}
		if thinking != "" {
			t := thinking
			genCfg.ThinkingLevel = &t
		}
		reqBody.GenerationConfig = genCfg
	}

	resp, err := client.Interactions.Create(ctx, operations.CreateInteractionRequest{
		Body: operations.NewCreateInteractionRequestBody(reqBody),
	})
	if err != nil {
		return "", fmt.Errorf("gemini vision request failed: %w", err)
	}
	if resp == nil || resp.Interaction == nil {
		return "", fmt.Errorf("gemini vision returned empty response")
	}
	resp.Interaction.PopulateOutputProperties()
	if resp.Interaction.OutputText == nil || strings.TrimSpace(*resp.Interaction.OutputText) == "" {
		return "", fmt.Errorf("gemini vision returned empty response (status=%s)", resp.Interaction.Status)
	}
	return *resp.Interaction.OutputText, nil
}

func cleanJSONFence(raw string) string {
	cleaned := strings.TrimSpace(raw)
	cleaned = strings.TrimPrefix(cleaned, "```json")
	cleaned = strings.TrimPrefix(cleaned, "```")
	cleaned = strings.TrimSuffix(cleaned, "```")
	return strings.TrimSpace(cleaned)
}

// recoverTruncatedItems salvages complete JSON item objects from a truncated {"items": [...]} payload.
func recoverTruncatedItems(raw string) ([]DetectedBook, bool) {
	arrIdx := strings.Index(raw, `"items"`)
	if arrIdx < 0 {
		arrIdx = 0
	}
	bracketIdx := strings.IndexByte(raw[arrIdx:], '[')
	if bracketIdx < 0 {
		return nil, false
	}
	start := arrIdx + bracketIdx + 1

	var items []DetectedBook
	depth := 0
	objStart := -1
	inStr := false
	escaped := false

	for i := start; i < len(raw); i++ {
		ch := raw[i]
		if inStr {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inStr = false
			}
			continue
		}
		switch ch {
		case '"':
			inStr = true
		case '{':
			if depth == 0 {
				objStart = i
			}
			depth++
		case '}':
			if depth > 0 {
				depth--
				if depth == 0 && objStart >= 0 {
					var b DetectedBook
					if err := json.Unmarshal([]byte(raw[objStart:i+1]), &b); err == nil {
						items = append(items, b)
					}
					objStart = -1
				}
			}
		}
	}
	return items, len(items) > 0
}

// ParseAndSortShelfResponse parses structured JSON output, clamps coordinates, validates ISBNs, deduplicates overlapping boxes, and orders spines shelf-by-shelf left-to-right.
func ParseAndSortShelfResponse(rawJSON string) ([]DetectedBook, error) {
	cleaned := cleanJSONFence(rawJSON)

	var parsed shelfResponse
	if err := json.Unmarshal([]byte(cleaned), &parsed); err != nil {
		if recovered, ok := recoverTruncatedItems(cleaned); ok {
			parsed.Items = recovered
		} else {
			return nil, fmt.Errorf("parse vision json: %w", err)
		}
	}

	var valid []DetectedBook
	for _, b := range parsed.Items {
		b.Box2D[0] = clampCoord(b.Box2D[0])
		b.Box2D[1] = clampCoord(b.Box2D[1])
		b.Box2D[2] = clampCoord(b.Box2D[2])
		b.Box2D[3] = clampCoord(b.Box2D[3])
		b.ISBN = SanitizeISBN(b.ISBN)

		if b.Box2D[2] <= b.Box2D[0] || b.Box2D[3] <= b.Box2D[1] {
			continue
		}
		if strings.TrimSpace(b.Title) == "" && strings.TrimSpace(b.SeriesName) == "" && strings.TrimSpace(b.RawSpineText) == "" {
			continue
		}
		if strings.TrimSpace(b.Title) == "" {
			if strings.TrimSpace(b.SeriesName) != "" {
				b.Title = strings.TrimSpace(b.SeriesName)
				if strings.TrimSpace(b.VolumeNumber) != "" {
					b.Title += " #" + strings.TrimSpace(b.VolumeNumber)
				}
			} else {
				b.Title = strings.TrimSpace(b.RawSpineText)
			}
		}
		if isPlaceholderTitle(b) {
			if strings.TrimSpace(b.SeriesName) != "" && strings.TrimSpace(b.VolumeNumber) != "" {
				b.Title = strings.TrimSpace(b.SeriesName) + " #" + strings.TrimSpace(b.VolumeNumber)
			} else {
				continue
			}
		}
		if isDuplicateDetection(valid, b) {
			continue
		}
		valid = append(valid, b)
	}

	SortBooksByShelf(valid)
	return valid, nil
}

func isPlaceholderTitle(b DetectedBook) bool {
	raw := strings.TrimSpace(b.Title)
	if raw == "" {
		return true
	}
	if strings.HasPrefix(raw, "[") && strings.HasSuffix(raw, "]") {
		return true
	}
	lower := strings.ToLower(raw)
	if strings.Contains(lower, "unreadable") ||
		strings.Contains(lower, "illegible") ||
		strings.Contains(lower, "illisible") ||
		strings.Contains(lower, "tranche ") ||
		strings.Contains(lower, "title cut off") ||
		strings.Contains(lower, "partially cut off") {
		return true
	}
	norm := NormalizeText(raw)
	if norm == "" || norm == "none" || norm == "na" || norm == "n a" || norm == "untitled" {
		return true
	}
	placeholderPrefixes := []string{
		"unknown",
		"unidentified",
		"illegible",
		"unreadable",
		"album bd",
		"comic album",
		"bd album",
		"spine",
		"volume ",
	}
	for _, p := range placeholderPrefixes {
		if norm == strings.TrimSpace(p) || strings.HasPrefix(norm, p) {
			return true
		}
	}
	return false
}

func isDuplicateDetection(existing []DetectedBook, cand DetectedBook) bool {
	candKey := normalizedBookKey(cand)
	for _, prev := range existing {
		if boxIoU(prev.Box2D, cand.Box2D) > 0.75 && normalizedBookKey(prev) == candKey {
			return true
		}
	}
	return false
}

func normalizedBookKey(b DetectedBook) string {
	return strings.ToLower(strings.TrimSpace(b.SeriesName)) + "|" +
		strings.ToLower(strings.TrimSpace(b.VolumeNumber)) + "|" +
		strings.ToLower(strings.TrimSpace(b.Title))
}

func boxIoU(a, b [4]int) float64 {
	y0 := max(a[0], b[0])
	x0 := max(a[1], b[1])
	y1 := min(a[2], b[2])
	x1 := min(a[3], b[3])
	if y1 <= y0 || x1 <= x0 {
		return 0
	}
	inter := float64((y1 - y0) * (x1 - x0))
	areaA := float64((a[2] - a[0]) * (a[3] - a[1]))
	areaB := float64((b[2] - b[0]) * (b[3] - b[1]))
	union := areaA + areaB - inter
	if union <= 0 {
		return 0
	}
	return inter / union
}

// SortBooksByShelf groups books into horizontal shelf rows (vertical overlap > 35% against row mean) top-to-bottom, then left-to-right.
func SortBooksByShelf(books []DetectedBook) {
	if len(books) <= 1 {
		return
	}

	sort.SliceStable(books, func(i, j int) bool {
		midI := (books[i].Box2D[0] + books[i].Box2D[2]) / 2
		midJ := (books[j].Box2D[0] + books[j].Box2D[2]) / 2
		if midI != midJ {
			return midI < midJ
		}
		return books[i].Box2D[1] < books[j].Box2D[1]
	})

	type shelfRow struct {
		sumYMin int
		sumYMax int
		items   []DetectedBook
	}
	var rows []shelfRow

	for _, b := range books {
		placed := false
		for r := range rows {
			n := len(rows[r].items)
			avgYMin := rows[r].sumYMin / n
			avgYMax := rows[r].sumYMax / n
			if verticalOverlapRatio(avgYMin, avgYMax, b.Box2D[0], b.Box2D[2]) > 0.35 {
				rows[r].items = append(rows[r].items, b)
				rows[r].sumYMin += b.Box2D[0]
				rows[r].sumYMax += b.Box2D[2]
				placed = true
				break
			}
		}
		if !placed {
			rows = append(rows, shelfRow{
				sumYMin: b.Box2D[0],
				sumYMax: b.Box2D[2],
				items:   []DetectedBook{b},
			})
		}
	}

	sort.SliceStable(rows, func(i, j int) bool {
		ni := len(rows[i].items)
		nj := len(rows[j].items)
		avgI := (rows[i].sumYMin + rows[i].sumYMax) / (2 * ni)
		avgJ := (rows[j].sumYMin + rows[j].sumYMax) / (2 * nj)
		return avgI < avgJ
	})

	idx := 0
	for _, r := range rows {
		sort.SliceStable(r.items, func(i, j int) bool {
			if r.items[i].Box2D[1] != r.items[j].Box2D[1] {
				return r.items[i].Box2D[1] < r.items[j].Box2D[1]
			}
			return r.items[i].Box2D[0] < r.items[j].Box2D[0]
		})
		for _, item := range r.items {
			books[idx] = item
			idx++
		}
	}
}

func verticalOverlapRatio(aMin, aMax, bMin, bMax int) float64 {
	overlapStart := max(aMin, bMin)
	overlapEnd := min(aMax, bMax)
	if overlapEnd <= overlapStart {
		return 0
	}
	overlap := float64(overlapEnd - overlapStart)
	minHeight := float64(min(aMax-aMin, bMax-bMin))
	if minHeight <= 0 {
		return 0
	}
	return overlap / minHeight
}

func clampCoord(v int) int {
	if v < 0 {
		return 0
	}
	if v > 1000 {
		return 1000
	}
	return v
}

func mapImageMime(m string) interactions.ImageContentMimeType {
	switch strings.ToLower(strings.TrimSpace(m)) {
	case "image/png":
		return interactions.ImageContentMimeTypeImagePng
	case "image/webp":
		return interactions.ImageContentMimeTypeImageWebp
	case "image/heic":
		return interactions.ImageContentMimeTypeImageHeic
	case "image/heif":
		return interactions.ImageContentMimeTypeImageHeif
	case "image/gif":
		return interactions.ImageContentMimeTypeImageGif
	default:
		return interactions.ImageContentMimeTypeImageJpeg
	}
}

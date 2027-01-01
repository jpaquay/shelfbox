package vision

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jpaquay/shelfbox/internal/aiclient"
	"github.com/jpaquay/shelfbox/internal/config"
	"google.golang.org/genai"
	"google.golang.org/genai/interactions/models/interactions"
	"google.golang.org/genai/interactions/models/operations"
)

var ErrMissingAPIKey = errors.New("GEMINI_API_KEY is not configured")

const (
	ScanModeFullShelf   = config.ScanModeFullShelf
	ScanModeSingleShelf = config.ScanModeSingleShelf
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

const maxCachedVisionClients = 64

type visionClientCacheKey struct {
	backend    genai.Backend
	credHash   string
	project    string
	location   string
	apiVersion string
}

// GeminiAnalyzer calls the Gemini Interactions API using google.golang.org/genai.
type GeminiAnalyzer struct {
	DefaultAPIKey string
	DefaultModel  string
	ServerTarget  aiclient.Target

	// Scan mode & pipeline tuning (zero values use config.Default* defaults).
	DefaultScanMode       string
	SingleShelfResolution interactions.MediaResolution
	FullShelfResolution   interactions.MediaResolution
	TileTimeout           time.Duration
	TileMaxRetries        int
	TileRetryBaseDelay    time.Duration
	TileWorkers           int
	BooksPerTile          int
	MaxPlannedTiles       int
	TriageTimeout         time.Duration
	SingleTriageTimeout   time.Duration

	clientMu      sync.Mutex
	clients       map[visionClientCacheKey]*genai.Client
	clientFactory func(ctx context.Context, target aiclient.Target, opts ...genai.HTTPOptions) (*genai.Client, error)

	// Optional test hooks for deterministic offline unit tests.
	SleepFunc           func(ctx context.Context, d time.Duration) error
	runTileFunc         func(ctx context.Context, prompt string, cropBytes []byte, apiKey, model string) (string, error)
	runTileWithResFunc  func(ctx context.Context, prompt string, cropBytes []byte, apiKey, model string, res interactions.MediaResolution) (string, error)
	runSingleTriageFunc func(ctx context.Context, imageBytes []byte, mimeType, apiKey string) (*SingleItemTriage, error)
	runVisionFunc       func(ctx context.Context, prompt string, schema map[string]any, imageBytes []byte, mimeType, apiKey, model string, res interactions.MediaResolution, thinking interactions.ThinkingLevel, maxOutputTokens int) (string, error)
}

func NewGeminiAnalyzer(defaultAPIKey, defaultModel string) *GeminiAnalyzer {
	key := strings.TrimSpace(defaultAPIKey)
	var serverTarget aiclient.Target
	if key != "" {
		serverTarget = aiclient.ForAPIKey(key)
	}
	return NewGeminiAnalyzerWithTarget(serverTarget, defaultModel)
}

// NewGeminiAnalyzerWithTarget constructs a GeminiAnalyzer backed by an explicit aiclient.Target
// (AI Studio API key or Vertex AI ADC).
func NewGeminiAnalyzerWithTarget(serverTarget aiclient.Target, defaultModel string) *GeminiAnalyzer {
	mdl := strings.TrimSpace(defaultModel)
	if mdl == "" {
		mdl = config.DefaultVisionModel
	}
	defaultKey := ""
	if serverTarget.IsAIStudio() {
		defaultKey = strings.TrimSpace(serverTarget.APIKey)
	}
	return &GeminiAnalyzer{
		DefaultAPIKey: defaultKey,
		DefaultModel:  mdl,
		ServerTarget:  serverTarget,
	}
}

func (g *GeminiAnalyzer) resolveTarget(apiKey string) (aiclient.Target, error) {
	if g == nil {
		return aiclient.Target{}, ErrMissingAPIKey
	}
	server := g.ServerTarget
	if !server.IsConfigured() && strings.TrimSpace(g.DefaultAPIKey) != "" {
		server = aiclient.ForAPIKey(g.DefaultAPIKey)
	}
	target, err := aiclient.Resolve(apiKey, server)
	if err != nil {
		if errors.Is(err, aiclient.ErrNoBackendConfigured) {
			return aiclient.Target{}, ErrMissingAPIKey
		}
		return aiclient.Target{}, err
	}
	return target, nil
}

func (g *GeminiAnalyzer) resolveModel(model string) string {
	mdl := strings.TrimSpace(model)
	if mdl == "" {
		mdl = strings.TrimSpace(g.DefaultModel)
	}
	if mdl == "" {
		mdl = config.DefaultVisionModel
	}
	return mdl
}

func (g *GeminiAnalyzer) getClient(target aiclient.Target, apiVersion string) (*genai.Client, error) {
	if g == nil {
		return nil, ErrMissingAPIKey
	}
	credHash := ""
	if target.IsAIStudio() {
		sum := sha256.Sum256([]byte(strings.TrimSpace(target.APIKey)))
		credHash = hex.EncodeToString(sum[:])
	}
	cacheKey := visionClientCacheKey{
		backend:    target.Backend,
		credHash:   credHash,
		project:    strings.TrimSpace(target.Project),
		location:   target.EffectiveLocation(),
		apiVersion: strings.TrimSpace(apiVersion),
	}

	g.clientMu.Lock()
	if g.clients != nil {
		if c, ok := g.clients[cacheKey]; ok && c != nil {
			g.clientMu.Unlock()
			return c, nil
		}
	}
	factory := g.clientFactory
	g.clientMu.Unlock()

	var opts []genai.HTTPOptions
	if cacheKey.apiVersion != "" {
		opts = append(opts, genai.HTTPOptions{APIVersion: cacheKey.apiVersion})
	}
	var (
		client *genai.Client
		err    error
	)
	if factory != nil {
		client, err = factory(context.Background(), target, opts...)
	} else {
		client, err = target.NewClient(context.Background(), opts...)
	}
	if err != nil {
		return nil, err
	}

	g.clientMu.Lock()
	if g.clients == nil {
		g.clients = make(map[visionClientCacheKey]*genai.Client)
	}
	if existing, ok := g.clients[cacheKey]; ok && existing != nil {
		g.clientMu.Unlock()
		return existing, nil
	}
	if len(g.clients) >= maxCachedVisionClients {
		g.clients = make(map[visionClientCacheKey]*genai.Client)
	}
	g.clients[cacheKey] = client
	g.clientMu.Unlock()
	return client, nil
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

// ApplyConfig binds runtime configuration values onto the analyzer so no defaults are hardcoded at call sites.
func (g *GeminiAnalyzer) ApplyConfig(cfg config.Config) {
	if g == nil {
		return
	}
	g.DefaultScanMode = cfg.EffectiveDefaultScanMode()
	g.SingleShelfResolution = ParseMediaResolution(cfg.EffectiveVisionResolution(ScanModeSingleShelf), interactions.MediaResolutionHigh)
	g.FullShelfResolution = ParseMediaResolution(cfg.EffectiveVisionResolution(ScanModeFullShelf), interactions.MediaResolutionUltraHigh)
	g.TileTimeout = time.Duration(cfg.EffectiveVisionTileTimeoutSec()) * time.Second
	g.TileMaxRetries = cfg.VisionTileMaxRetries
	if cfg.VisionTileMaxRetries == 0 {
		g.TileMaxRetries = -1
	}
	g.TileRetryBaseDelay = time.Duration(cfg.EffectiveVisionTileRetryBaseMs()) * time.Millisecond
	g.TileWorkers = cfg.EffectiveVisionTileWorkers()
	g.BooksPerTile = cfg.EffectiveVisionBooksPerTile()
	g.MaxPlannedTiles = cfg.EffectiveVisionMaxTiles()
	g.TriageTimeout = time.Duration(cfg.EffectiveVisionTriageTimeoutSec()) * time.Second
	g.SingleTriageTimeout = time.Duration(cfg.EffectiveVisionSingleTriageTimeoutSec()) * time.Second
}

// ParseMediaResolution converts a string resolution config into interactions.MediaResolution.
func ParseMediaResolution(raw string, fallback interactions.MediaResolution) interactions.MediaResolution {
	switch config.NormalizeMediaResolution(raw, string(fallback)) {
	case config.MediaResolutionLow:
		return interactions.MediaResolutionLow
	case config.MediaResolutionMedium:
		return interactions.MediaResolutionMedium
	case config.MediaResolutionUltraHigh:
		return interactions.MediaResolutionUltraHigh
	default:
		return interactions.MediaResolutionHigh
	}
}

func (g *GeminiAnalyzer) defaultScanMode() string {
	if g != nil && strings.TrimSpace(g.DefaultScanMode) != "" {
		return config.NormalizeScanMode(g.DefaultScanMode)
	}
	return config.DefaultScanMode
}

func (g *GeminiAnalyzer) normalizeScanMode(scanMode string) string {
	if strings.TrimSpace(scanMode) == "" {
		return g.defaultScanMode()
	}
	return config.NormalizeScanMode(scanMode)
}

func (g *GeminiAnalyzer) resolutionForMode(scanMode string) interactions.MediaResolution {
	mode := g.normalizeScanMode(scanMode)
	if mode == ScanModeFullShelf {
		if g != nil && g.FullShelfResolution != "" {
			return g.FullShelfResolution
		}
		return ParseMediaResolution(config.DefaultVisionFullShelfResolution, interactions.MediaResolutionUltraHigh)
	}
	if g != nil && g.SingleShelfResolution != "" {
		return g.SingleShelfResolution
	}
	return ParseMediaResolution(config.DefaultVisionSingleShelfResolution, interactions.MediaResolutionHigh)
}

func resolutionForMode(scanMode string) interactions.MediaResolution {
	return (&GeminiAnalyzer{}).resolutionForMode(scanMode)
}

func (g *GeminiAnalyzer) AnalyzeBookshelf(ctx context.Context, imageBytes []byte, mimeType, apiKey, model, scanMode string) ([]DetectedBook, error) {
	if g == nil {
		return nil, ErrMissingAPIKey
	}
	if ctx == nil {
		ctx = context.Background()
	}
	res, err := g.AnalyzeBookshelfDetailed(ctx, imageBytes, mimeType, apiKey, model, scanMode)
	if err != nil {
		return nil, err
	}
	return res.Books, nil
}

func (g *GeminiAnalyzer) AnalyzeBookshelfDetailed(ctx context.Context, imageBytes []byte, mimeType, apiKey, model, scanMode string) (*ScanResult, error) {
	return g.AnalyzeBookshelfWithProgress(ctx, imageBytes, mimeType, apiKey, model, scanMode, nil)
}

func (g *GeminiAnalyzer) AnalyzeBookshelfWithProgress(ctx context.Context, imageBytes []byte, mimeType, apiKey, model, scanMode string, onProgress ProgressFunc) (*ScanResult, error) {
	if g == nil {
		return nil, ErrMissingAPIKey
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return g.analyzeDetailed(ctx, imageBytes, mimeType, apiKey, model, scanMode, onProgress)
}

func (g *GeminiAnalyzer) analyzeSinglePass(ctx context.Context, imageBytes []byte, mimeType, apiKey, model, scanMode string) ([]DetectedBook, error) {
	mode := g.normalizeScanMode(scanMode)
	prompt := shelfPrompt
	maxTokens := 16384
	if mode == ScanModeFullShelf {
		prompt = fullBookcasePrompt
		maxTokens = 32768
	}
	callCtx, cancel := context.WithTimeout(ctx, g.tileTimeout())
	defer cancel()
	outText, err := g.runVisionInteractionWithConfig(
		callCtx,
		prompt,
		shelfSchema,
		imageBytes,
		mimeType,
		apiKey,
		model,
		g.resolutionForMode(mode),
		interactions.ThinkingLevelLow,
		maxTokens,
	)
	if err != nil {
		return nil, err
	}
	return ParseAndSortShelfResponse(outText)
}

func (g *GeminiAnalyzer) IdentifySingleItem(ctx context.Context, imageBytes []byte, mimeType, apiKey, model string) (*DetectedBook, error) {
	res, err := g.IdentifySingleItemDetailed(ctx, imageBytes, mimeType, apiKey, model)
	if err != nil {
		return nil, err
	}
	if res == nil || res.Book == nil {
		return nil, fmt.Errorf("no book or barcode detected in image")
	}
	return res.Book, nil
}

// IdentifySingleItemDetailed routes a single-book photo through Gemini Decision 2
// to pick Gemini 3.5 Flash-Lite (fast path) or Gemini 4 Helium, with automatic
// quality-gated escalation to Helium if the fast-path output is empty or fails.
func (g *GeminiAnalyzer) IdentifySingleItemDetailed(ctx context.Context, imageBytes []byte, mimeType, apiKey, model string) (*SingleItemResult, error) {
	if g == nil {
		return nil, ErrMissingAPIKey
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	img, normBytes, normMime, decErr := normalizeImageForVision(imageBytes, mimeType)
	if errors.Is(decErr, ErrImageTooLarge) {
		return nil, decErr
	}

	triageBytes, triageMime := downscaleForPass01(img, normBytes, normMime, 1024)
	triage, triageErr := g.TriageSingleItem(ctx, triageBytes, triageMime, apiKey)
	if triageErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if isNonRetryableVisionAuthErr(triageErr) {
			return nil, triageErr
		}
		triage = nil
	}

	route, readerModel, res, maxSide, maxOut := planSingleItemFromTriage(triage, model)
	escalationModel := config.ModelGemini4Helium
	if target, tErr := g.resolveTarget(apiKey); tErr == nil && target.IsVertex() {
		escalationModel = config.ModelGemini4Hydrogen
		if readerModel == config.ModelGemini4Helium {
			readerModel = config.ModelGemini4Hydrogen
		}
	}
	if triage != nil {
		triage.Route = route
		triage.ReaderModel = readerModel
	}
	if route == "not_books" {
		return &SingleItemResult{Triage: triage}, ErrNoBooksDetected
	}

	payloadBytes, payloadMime := downscaleForPass01(img, normBytes, normMime, maxSide)
	prompt := buildSingleItemPrompt(triage)
	book, err := g.runSingleItemPass(ctx, prompt, payloadBytes, payloadMime, apiKey, readerModel, res, maxOut)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return &SingleItemResult{Triage: triage}, ctxErr
	}
	if err != nil && isNonRetryableVisionAuthErr(err) {
		return &SingleItemResult{Triage: triage}, err
	}

	if (err != nil || !usableSingleBook(book)) && readerModel != escalationModel {
		escBytes, escMime := downscaleForPass01(img, normBytes, normMime, 1280)
		escBook, escErr := g.runSingleItemPass(ctx, prompt, escBytes, escMime, apiKey, escalationModel, interactions.MediaResolutionHigh, 768)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return &SingleItemResult{Triage: triage}, ctxErr
		}
		if escErr == nil && usableSingleBook(escBook) {
			if triage != nil {
				triage.Escalated = true
				triage.Route = "decision_single_escalated_retry"
				triage.ReaderModel = escalationModel
			}
			return &SingleItemResult{Book: escBook, Triage: triage}, nil
		}
		if escErr != nil && isNonRetryableVisionAuthErr(escErr) {
			return &SingleItemResult{Triage: triage}, escErr
		}
	}

	if err != nil {
		return &SingleItemResult{Triage: triage}, err
	}
	if !usableSingleBook(book) {
		return &SingleItemResult{Triage: triage}, ErrNoBooksDetected
	}
	return &SingleItemResult{Book: book, Triage: triage}, nil
}

func (g *GeminiAnalyzer) runSingleItemPass(
	ctx context.Context,
	prompt string,
	imageBytes []byte,
	mimeType, apiKey, model string,
	res interactions.MediaResolution,
	maxOutputTokens int,
) (*DetectedBook, error) {
	callCtx, cancel := context.WithTimeout(ctx, g.tileTimeout())
	defer cancel()
	outText, err := g.runVisionInteractionWithConfig(
		callCtx,
		prompt,
		shelfSchema,
		imageBytes,
		mimeType,
		apiKey,
		model,
		res,
		interactions.ThinkingLevelMinimal,
		maxOutputTokens,
	)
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
	b := items[0]
	b.ISBN = SanitizeISBN(b.ISBN)
	return &b, nil
}

func usableSingleBook(b *DetectedBook) bool {
	if b == nil {
		return false
	}
	if b.ISBN != "" {
		return true
	}
	title := strings.TrimSpace(b.Title)
	return title != "" && !isPlaceholderTitle(*b)
}

func (g *GeminiAnalyzer) runVisionInteraction(ctx context.Context, prompt string, schema map[string]any, imageBytes []byte, mimeType, apiKey, model string, res interactions.MediaResolution, maxOutputTokens int) (string, error) {
	return g.runVisionInteractionWithConfig(ctx, prompt, schema, imageBytes, mimeType, apiKey, model, res, "", maxOutputTokens)
}

func (g *GeminiAnalyzer) resolveModelForTarget(model string, target aiclient.Target) string {
	mdl := g.resolveModel(model)
	if target.IsVertex() && mdl == config.ModelGemini4Helium {
		return config.ModelGemini4Hydrogen
	}
	return mdl
}

func normalizeThinkingForModel(model string, thinking interactions.ThinkingLevel) interactions.ThinkingLevel {
	if strings.EqualFold(strings.TrimSpace(model), config.ModelGemini4Neon) && thinking == interactions.ThinkingLevelMinimal {
		return interactions.ThinkingLevelLow
	}
	return thinking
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
	if g == nil {
		return "", ErrMissingAPIKey
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if g.runVisionFunc != nil {
		return g.runVisionFunc(ctx, prompt, schema, imageBytes, mimeType, apiKey, model, res, thinking, maxOutputTokens)
	}
	target, err := g.resolveTarget(apiKey)
	if err != nil {
		return "", err
	}

	mdl := g.resolveModelForTarget(model, target)
	thinking = normalizeThinkingForModel(mdl, thinking)

	client, err := g.getClient(target, "")
	if err != nil {
		return "", fmt.Errorf("create genai client: %w", err)
	}
	if client == nil || client.Interactions == nil {
		return "", fmt.Errorf("create genai client: nil interactions client")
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

	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, max(g.tileTimeout(), 90*time.Second))
		defer cancel()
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
	cleaned := strings.TrimSpace(strings.TrimPrefix(raw, "\ufeff"))
	if cleaned == "" {
		return ""
	}
	if strings.HasPrefix(cleaned, "```") {
		rest := cleaned[3:]
		if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
			header := strings.TrimSpace(strings.TrimSuffix(rest[:nl], "\r"))
			// Only treat the first line as a fence header when it is empty or a simple language tag.
			if isSimpleFenceLang(header) {
				rest = rest[nl+1:]
			}
		} else {
			trimmed := strings.TrimSpace(rest)
			if trimmed == "" || strings.EqualFold(trimmed, "json") {
				return ""
			}
			// Handle inline ```json{...} or ```{...} without panic.
			if len(trimmed) >= 4 && strings.EqualFold(trimmed[:4], "json") {
				after := strings.TrimSpace(trimmed[4:])
				if after == "" || strings.HasPrefix(after, "{") || strings.HasPrefix(after, "[") {
					rest = after
				}
			}
		}
		cleaned = strings.TrimSpace(rest)
		if strings.HasSuffix(cleaned, "```") {
			cleaned = strings.TrimSuffix(cleaned, "```")
		}
		return strings.TrimSpace(cleaned)
	}
	return cleaned
}

func isSimpleFenceLang(s string) bool {
	if s == "" {
		return true
	}
	if len(s) > 16 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// recoverTruncatedItems salvages complete JSON item objects from a truncated {"items": [...]} payload.
func recoverTruncatedItems(raw string) ([]DetectedBook, bool) {
	start := -1
	const itemsKey = `"items"`
	for searchFrom := 0; searchFrom < len(raw); {
		rel := strings.Index(raw[searchFrom:], itemsKey)
		if rel < 0 {
			break
		}
		arrIdx := searchFrom + rel
		pos := arrIdx + len(itemsKey)
		for pos < len(raw) && isJSONSpace(raw[pos]) {
			pos++
		}
		if pos < len(raw) && raw[pos] == ':' {
			pos++
			for pos < len(raw) && isJSONSpace(raw[pos]) {
				pos++
			}
			if pos < len(raw) && raw[pos] == '[' {
				start = pos + 1
				break
			}
		}
		searchFrom = arrIdx + len(itemsKey)
	}
	if start < 0 {
		trimmed := strings.TrimSpace(raw)
		if !strings.HasPrefix(trimmed, "[") {
			return nil, false
		}
		bracketIdx := strings.IndexByte(raw, '[')
		if bracketIdx < 0 {
			return nil, false
		}
		start = bracketIdx + 1
	}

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
		case ']':
			if depth == 0 {
				return items, len(items) > 0
			}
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
						if len(items) >= maxVisionItems {
							return items, true
						}
					}
					objStart = -1
				}
			}
		}
	}
	return items, len(items) > 0
}

func isJSONSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n'
}

// ParseAndSortShelfResponse parses structured JSON output, clamps coordinates, validates ISBNs, deduplicates overlapping boxes, and orders spines shelf-by-shelf left-to-right.
func ParseAndSortShelfResponse(rawJSON string) ([]DetectedBook, error) {
	if len(rawJSON) > maxVisionResponseBytes {
		return nil, fmt.Errorf("parse vision json: response exceeds %d byte limit", maxVisionResponseBytes)
	}
	cleaned := cleanJSONFence(rawJSON)

	var parsed shelfResponse
	if err := json.Unmarshal([]byte(cleaned), &parsed); err != nil {
		if recovered, ok := recoverTruncatedItems(cleaned); ok {
			parsed.Items = recovered
		} else {
			return nil, fmt.Errorf("parse vision json: %w", err)
		}
	}
	if len(parsed.Items) > maxVisionItems {
		return nil, fmt.Errorf("parse vision json: items exceeds maximum of %d entries", maxVisionItems)
	}

	var valid []DetectedBook
	for _, b := range parsed.Items {
		b.Box2D[0] = clampCoord(b.Box2D[0])
		b.Box2D[1] = clampCoord(b.Box2D[1])
		b.Box2D[2] = clampCoord(b.Box2D[2])
		b.Box2D[3] = clampCoord(b.Box2D[3])
		b.RawSpineText = truncateVisionField(b.RawSpineText, maxVisionFieldRunes)
		b.Title = truncateVisionField(b.Title, maxVisionFieldRunes)
		b.Subtitle = truncateVisionField(b.Subtitle, maxVisionFieldRunes)
		b.SeriesName = truncateVisionField(b.SeriesName, maxVisionFieldRunes)
		b.VolumeNumber = truncateVisionField(b.VolumeNumber, 64)
		b.Authors = truncateVisionField(b.Authors, maxVisionFieldRunes)
		b.Illustrators = truncateVisionField(b.Illustrators, maxVisionFieldRunes)
		b.Publisher = truncateVisionField(b.Publisher, maxVisionFieldRunes)
		b.ItemType = truncateVisionField(b.ItemType, 64)
		b.Language = truncateVisionField(b.Language, 16)
		b.ISBN = SanitizeISBN(truncateVisionField(b.ISBN, 64))
		b.Confidence = truncateVisionField(b.Confidence, 32)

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
		if idx := findDuplicateDetectionIndex(valid, b); idx >= 0 {
			if bookCompletenessScore(b) > bookCompletenessScore(valid[idx]) {
				valid[idx] = mergeDetectedBookFields(b, valid[idx])
			} else {
				valid[idx] = mergeDetectedBookFields(valid[idx], b)
			}
			continue
		}
		valid = append(valid, b)
	}

	SortBooksByShelf(valid)
	return valid, nil
}

var (
	placeholderExact = map[string]bool{
		"none":           true,
		"null":           true,
		"na":             true,
		"n a":            true,
		"tbd":            true,
		"untitled":       true,
		"unknown":        true,
		"unidentified":   true,
		"unnamed":        true,
		"illegible":      true,
		"unreadable":     true,
		"illisible":      true,
		"inconnu":        true,
		"inconnue":       true,
		"sans titre":     true,
		"no title":       true,
		"non identifie":  true,
		"non identifiee": true,
		"aucun titre":    true,
		"blank":          true,
		"empty":          true,
		"obscured":       true,
		"blurred":        true,
		"blurry":         true,
		"clipped":        true,
		"cropped":        true,
		"cut off":        true,
		"sliver":         true,
		"placeholder":    true,
		"spine":          true,
		"tranche":        true,
		"dos":            true,
	}

	placeholderSubstrings = []string{
		"unreadable",
		"illegible",
		"illisible",
		"not readable",
		"not legible",
		"not visible",
		"cannot read",
		"can t read",
		"title cut off",
		"partially cut off",
		"partially obscured",
		"partially visible",
		"titre coupe",
		"partiellement coupe",
		"sans titre",
		"no title",
		"non identifie",
		"tranche ",
	}

	placeholderPrefixes = []string{
		"unknown",
		"unidentified",
		"unnamed",
		"illegible",
		"unreadable",
		"illisible",
		"inconnu",
		"inconnue",
		"untitled",
		"album bd",
		"comic album",
		"bd album",
		"spine",
		"tranche",
		"volume ",
	}

	// Token sets for descriptive spine/book placeholders (e.g. "White spine", "Thin blue book spine", "Dos blanc", "Livre inconnu").
	placeholderDescriptors = map[string]bool{
		// Colors (EN + FR)
		"white": true, "black": true, "red": true, "blue": true, "green": true, "yellow": true,
		"brown": true, "grey": true, "gray": true, "orange": true, "pink": true, "purple": true,
		"beige": true, "cream": true, "gold": true, "silver": true, "dark": true, "light": true,
		"colored": true, "coloured": true, "multicolor": true,
		"blanc": true, "blanche": true, "noir": true, "noire": true, "rouge": true, "bleu": true,
		"bleue": true, "vert": true, "verte": true, "jaune": true, "gris": true, "grise": true,
		"marron": true, "rose": true, "violet": true, "violette": true, "clair": true, "claire": true,
		"fonce": true, "foncee": true,
		// Physical/visibility adjectives
		"thin": true, "thick": true, "small": true, "large": true, "tall": true, "short": true,
		"narrow": true, "wide": true, "slim": true, "plain": true, "blank": true, "empty": true,
		"generic": true, "misc": true, "obscured": true, "blurred": true, "blurry": true,
		"partial": true, "partially": true, "cut": true, "off": true, "clipped": true,
		"cropped": true, "hidden": true, "covered": true, "faded": true, "damaged": true,
		"worn": true, "old": true, "vintage": true, "hardcover": true, "paperback": true,
		"unknown": true, "unidentified": true, "unnamed": true, "untitled": true,
		"illegible": true, "unreadable": true, "illisible": true, "inconnu": true, "inconnue": true,
		"coupe": true, "coupee": true, "masque": true, "masquee": true, "flou": true, "floue": true,
		"partiel": true, "partielle": true, "vide": true, "fin": true, "fine": true, "epais": true,
		"epaisse": true, "non": true, "identifie": true, "identifiee": true, "sans": true,
		"placeholder": true,
		// Generic nouns & connectors
		"spine": true, "edge": true, "sliver": true, "tranche": true, "dos": true,
		"book": true, "books": true, "comic": true, "comics": true, "bd": true, "manga": true,
		"album": true, "volume": true, "tome": true, "magazine": true, "title": true, "titre": true,
		"cover": true, "text": true, "livre": true, "ouvrage": true, "bande": true, "dessinee": true,
		"item": true, "copy": true,
		"a": true, "an": true, "the": true, "of": true, "with": true, "no": true, "not": true,
		"readable": true, "legible": true, "visible": true,
		"le": true, "la": true, "les": true, "un": true, "une": true, "de": true, "du": true, "des": true, "d": true,
	}

	// Core uncertainty/spine indicators required for a descriptive token-only title to be treated
	// as a placeholder (so real book titles like "The Red Book" are never falsely rejected).
	placeholderCoreTokens = map[string]bool{
		"spine": true, "tranche": true, "dos": true, "sliver": true, "edge": true,
		"unknown": true, "unidentified": true, "unnamed": true, "untitled": true,
		"illegible": true, "unreadable": true, "illisible": true, "inconnu": true, "inconnue": true,
		"obscured": true, "blurred": true, "blurry": true, "clipped": true, "cropped": true,
		"cut": true, "blank": true, "empty": true, "vide": true, "generic": true,
		"placeholder": true, "sans": true, "no": true, "non": true, "flou": true, "floue": true,
		"masque": true, "masquee": true, "coupe": true, "coupee": true, "hidden": true,
	}
)

func isPlaceholderTitle(b DetectedBook) bool {
	raw := strings.TrimSpace(b.Title)
	if raw == "" {
		return true
	}
	if strings.HasPrefix(raw, "[") && strings.HasSuffix(raw, "]") {
		return true
	}
	norm := NormalizeText(raw)
	if norm == "" || placeholderExact[norm] {
		return true
	}
	for _, sub := range placeholderSubstrings {
		if strings.Contains(norm, sub) {
			return true
		}
	}
	for _, p := range placeholderPrefixes {
		trimmed := strings.TrimSpace(p)
		if norm == trimmed || strings.HasPrefix(norm, p) {
			if strings.HasSuffix(p, " ") || len(norm) == len(trimmed) || norm[len(trimmed)] == ' ' {
				return true
			}
		}
	}
	tokens := strings.Fields(norm)
	if len(tokens) > 0 && len(tokens) <= 6 {
		allDesc := true
		hasCore := false
		for _, tok := range tokens {
			if !placeholderDescriptors[tok] {
				allDesc = false
				break
			}
			if placeholderCoreTokens[tok] {
				hasCore = true
			}
		}
		if allDesc && hasCore {
			return true
		}
	}
	return false
}

func findDuplicateDetectionIndex(existing []DetectedBook, cand DetectedBook) int {
	candKey := normalizedBookKey(cand)
	for i, prev := range existing {
		if boxIoU(prev.Box2D, cand.Box2D) > 0.75 && (normalizedBookKey(prev) == candKey || SameBookMetadata(prev, cand)) {
			return i
		}
	}
	return -1
}

func normalizedBookKey(b DetectedBook) string {
	return strings.ToLower(strings.TrimSpace(b.SeriesName)) + "|" +
		strings.ToLower(strings.TrimSpace(b.VolumeNumber)) + "|" +
		strings.ToLower(strings.TrimSpace(b.Title))
}

func boxIoU(a, b [4]int) float64 {
	if a[2] <= a[0] || a[3] <= a[1] || b[2] <= b[0] || b[3] <= b[1] {
		return 0
	}
	y0 := max(a[0], b[0])
	x0 := max(a[1], b[1])
	y1 := min(a[2], b[2])
	x1 := min(a[3], b[3])
	if y1 <= y0 || x1 <= x0 {
		return 0
	}
	inter := float64(y1-y0) * float64(x1-x0)
	areaA := float64(a[2]-a[0]) * float64(a[3]-a[1])
	areaB := float64(b[2]-b[0]) * float64(b[3]-b[1])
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

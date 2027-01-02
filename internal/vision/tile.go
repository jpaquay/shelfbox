package vision

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/draw"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"log"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jpaquay/shelfbox/internal/config"
	xdraw "golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
	"google.golang.org/genai"
	"google.golang.org/genai/interactions/models/apierrors"
	"google.golang.org/genai/interactions/models/interactions"
)

const (
	defaultBooksPerTile   = config.DefaultVisionBooksPerTile
	maxPlannedTiles       = config.DefaultVisionMaxTiles
	tileOverlapFrac       = 0.24
	maxTileWorkers        = config.DefaultVisionTileWorkers
	minUpscaleWidthPx     = 900
	defaultTileTimeout    = time.Duration(config.DefaultVisionTileTimeoutSec) * time.Second
	defaultTileMaxRetries = config.DefaultVisionTileMaxRetries
	defaultTileRetryBase  = time.Duration(config.DefaultVisionTileRetryBaseMs) * time.Millisecond
	maxTileRetryDelay     = 10 * time.Second

	MaxVisionImageDim    = 10000
	MaxVisionImagePixels = 16_000_000
	maxVisionWorkSidePx  = 3400
	pass01MaxSidePx      = 1280
)

// ErrImageTooLarge is returned when an uploaded image exceeds safe pixel or dimension limits.
var ErrImageTooLarge = errors.New("image dimensions exceed allowed limit")

// ValidateImageBounds inspects the image header via image.DecodeConfig without decoding pixels
// and rejects images exceeding maxDim or maxPixels.
func ValidateImageBounds(data []byte, maxDim int, maxPixels int64) (image.Config, string, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return cfg, format, fmt.Errorf("invalid image header: %w", err)
	}
	if maxDim <= 0 {
		maxDim = MaxVisionImageDim
	}
	if maxPixels <= 0 {
		maxPixels = MaxVisionImagePixels
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > maxDim || cfg.Height > maxDim || int64(cfg.Width)*int64(cfg.Height) > maxPixels {
		return cfg, format, fmt.Errorf("%w (%dx%d)", ErrImageTooLarge, cfg.Width, cfg.Height)
	}
	return cfg, format, nil
}

type shelfBand struct {
	Box2D          [4]int `json:"box_2d"` // [ymin, xmin, ymax, xmax] normalized 0..1000
	EstimatedBooks int    `json:"estimated_books"`
	Visibility     string `json:"visibility"` // "full" or "partial"
}

type layoutResponse struct {
	Shelves []shelfBand `json:"shelves"`
}

type tilePlan struct {
	Box2D     [4]int // [ymin, xmin, ymax, xmax] normalized 0..1000
	CutTop    bool
	CutLeft   bool
	CutBottom bool
	CutRight  bool
	Index     int
}

type tileDetection struct {
	Book        DetectedBook
	Tile        tilePlan
	LocalBox    [4]int
	TouchesCut  bool
	InteriorMin int // minimum normalized distance to any internal cut edge (0..500; 500 if none)
}

var layoutSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"shelves": map[string]any{
			"type": "array",
			"items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"box_2d": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "integer"},
						"description": "Bounding box [ymin, xmin, ymax, xmax] normalized 0..1000 enclosing one horizontal shelf row of books.",
					},
					"estimated_books": map[string]any{"type": "integer"},
					"visibility":      map[string]any{"type": "string"},
				},
				"required": []string{"box_2d", "estimated_books", "visibility"},
			},
		},
	},
	"required": []string{"shelves"},
}

const layoutPrompt = `Inspect this bookshelf photograph and locate EVERY horizontal shelf row or bookcase tier containing books or comic albums.

Instructions:
1. Return one tight bounding box "box_2d" ([ymin, xmin, ymax, xmax], normalized 0..1000) for EACH horizontal shelf row of books, ordered top-to-bottom.
2. Include both:
   - "full": main shelves where full spine heights are clearly visible.
   - "partial": shelves at the top/bottom/side edges where at least 40% of the spine height or width is visible.
   Ignore narrow slivers (< 8% of image height) where no titles can be read, empty wooden dividers, board games, toy cars, or potted plants.
3. If multiple adjacent bookcase bays sit side-by-side on the same horizontal level, keep that horizontal row in one box (spanning the readable books across that shelf tier) OR separate boxes if at clearly different heights.
4. Set "estimated_books" to your best count of distinct spines inside that box.`

func (g *GeminiAnalyzer) detectShelfBands(ctx context.Context, imageBytes []byte, mimeType, apiKey, model string) ([]shelfBand, error) {
	layoutModel := g.resolveModel(model)
	// Pass 1 only localizes shelf rectangles; Helium/Hydrogen handle layout geometry fast and cheaply.
	if layoutModel != config.ModelGemini4Helium && layoutModel != config.ModelGemini4Hydrogen {
		layoutModel = config.DefaultLayoutVisionModel
	}
	layoutCtx, cancel := context.WithTimeout(ctx, g.tileTimeout())
	defer cancel()
	outText, err := g.runVisionInteractionWithConfig(
		layoutCtx,
		layoutPrompt,
		layoutSchema,
		imageBytes,
		mimeType,
		apiKey,
		layoutModel,
		interactions.MediaResolutionMedium,
		interactions.ThinkingLevelLow,
		4096,
	)
	if err != nil {
		return nil, err
	}
	var parsed layoutResponse
	if err := decodeStrictObject(outText, &parsed); err != nil {
		return nil, fmt.Errorf("parse layout json: %w", err)
	}
	var out []shelfBand
	for _, s := range parsed.Shelves {
		s.Box2D = clampBox(s.Box2D)
		h := s.Box2D[2] - s.Box2D[0]
		w := s.Box2D[3] - s.Box2D[1]
		if h < 110 || w < 45 {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(s.Visibility), "partial") && h < 150 {
			continue
		}
		if s.EstimatedBooks <= 0 {
			s.EstimatedBooks = 15
		}
		out = append(out, s)
	}
	return out, nil
}

// planTiles decides whether tiling is warranted and partitions dense or multi-row shelves
// into overlapping crop tiles (up to maxPlannedTiles). Returns nil when single-pass full image suffices.
func planTiles(bands []shelfBand, imgWidth int) []tilePlan {
	return planTilesWithLimits(bands, imgWidth, defaultBooksPerTile, maxPlannedTiles)
}

func planTilesWithLimits(bands []shelfBand, imgWidth, booksPerTile, maxTiles int) []tilePlan {
	if len(bands) == 0 {
		return nil
	}
	if booksPerTile <= 0 {
		booksPerTile = defaultBooksPerTile
	}
	if maxTiles <= 0 {
		maxTiles = maxPlannedTiles
	}
	totalEst := 0
	for _, b := range bands {
		totalEst += b.EstimatedBooks
	}
	// Single sparse shelf occupying nearly the whole frame needs no tiling.
	if len(bands) == 1 && totalEst <= booksPerTile {
		b := bands[0].Box2D
		if (b[2]-b[0]) > 750 && (b[3]-b[1]) > 820 {
			return nil
		}
	}

	build := func(perTile int) []tilePlan {
		var tiles []tilePlan
		idx := 0
		for _, b := range bands {
			ymin := clampCoord(b.Box2D[0] - 20)
			ymax := clampCoord(b.Box2D[2] + 20)
			xmin := clampCoord(b.Box2D[1] - 12)
			xmax := clampCoord(b.Box2D[3] + 12)
			if ymax-ymin < 60 || xmax-xmin < 40 {
				continue
			}

			n := int(math.Ceil(float64(b.EstimatedBooks) / float64(perTile)))
			bandW := xmax - xmin
			bandPixelW := (bandW * imgWidth) / 1000
			if bandW >= 700 && b.EstimatedBooks >= 22 && n < 2 {
				n = 2
			}
			// Only split narrow shelves into 3+ tiles when source resolution has enough horizontal pixels.
			if imgWidth > 0 && bandPixelW < 700 {
				if n > 2 {
					n = 2
				}
			} else if bandW >= 760 && b.EstimatedBooks >= 36 && n < 3 {
				n = 3
			}
			if n < 1 {
				n = 1
			}
			if n > 4 {
				n = 4
			}

			cutTop := ymin > 5
			cutBottom := ymax < 995

			if n == 1 {
				tiles = append(tiles, tilePlan{
					Box2D:     [4]int{ymin, xmin, ymax, xmax},
					CutTop:    cutTop,
					CutBottom: cutBottom,
					CutLeft:   xmin > 5,
					CutRight:  xmax < 995,
					Index:     idx,
				})
				idx++
				continue
			}

			// Solve tileWidth w so that n tiles with step s = w*(1-overlap) cover bandW:
			// bandW = w + (n-1)*w*(1-overlap) = w * (1 + (n-1)*(1-overlap))
			denom := 1.0 + float64(n-1)*(1.0-tileOverlapFrac)
			tileW := float64(bandW) / denom
			step := tileW * (1.0 - tileOverlapFrac)

			for k := 0; k < n; k++ {
				tx0 := int(math.Round(float64(xmin) + float64(k)*step))
				tx1 := int(math.Round(float64(xmin) + float64(k)*step + tileW))
				if k == 0 {
					tx0 = xmin
				}
				if k == n-1 {
					tx1 = xmax
					if tx1-tx0 < int(tileW) && tx1-int(tileW) >= xmin {
						tx0 = tx1 - int(tileW)
					}
				}
				tx0 = clampCoord(tx0)
				tx1 = clampCoord(tx1)
				if tx1 <= tx0 {
					continue
				}
				tiles = append(tiles, tilePlan{
					Box2D:     [4]int{ymin, tx0, ymax, tx1},
					CutTop:    cutTop,
					CutBottom: cutBottom,
					CutLeft:   k > 0 || tx0 > 5,
					CutRight:  k < n-1 || tx1 < 995,
					Index:     idx,
				})
				idx++
			}
		}
		return tiles
	}

	tiles := build(booksPerTile)
	for len(tiles) > maxTiles && booksPerTile < 45 {
		booksPerTile += 6
		tiles = build(booksPerTile)
	}
	return tiles
}

func (g *GeminiAnalyzer) tileTimeout() time.Duration {
	if g != nil && g.TileTimeout > 0 {
		return g.TileTimeout
	}
	return defaultTileTimeout
}

func (g *GeminiAnalyzer) tileMaxRetries() int {
	if g != nil && g.TileMaxRetries > 0 {
		return g.TileMaxRetries
	}
	if g != nil && g.TileMaxRetries < 0 {
		return 0
	}
	return defaultTileMaxRetries
}

func (g *GeminiAnalyzer) tileRetryBaseDelay() time.Duration {
	if g != nil && g.TileRetryBaseDelay > 0 {
		return g.TileRetryBaseDelay
	}
	return defaultTileRetryBase
}

func (g *GeminiAnalyzer) tileWorkers() int {
	if g != nil && g.TileWorkers > 0 {
		return g.TileWorkers
	}
	return maxTileWorkers
}

func (g *GeminiAnalyzer) booksPerTile() int {
	if g != nil && g.BooksPerTile > 0 {
		return g.BooksPerTile
	}
	return defaultBooksPerTile
}

func (g *GeminiAnalyzer) maxPlannedTiles() int {
	if g != nil && g.MaxPlannedTiles > 0 {
		return g.MaxPlannedTiles
	}
	return maxPlannedTiles
}

func (g *GeminiAnalyzer) triageTimeout() time.Duration {
	if g != nil && g.TriageTimeout > 0 {
		return g.TriageTimeout
	}
	return time.Duration(config.DefaultVisionTriageTimeoutSec) * time.Second
}

func (g *GeminiAnalyzer) singleTriageTimeout() time.Duration {
	if g != nil && g.SingleTriageTimeout > 0 {
		return g.SingleTriageTimeout
	}
	return time.Duration(config.DefaultVisionSingleTriageTimeoutSec) * time.Second
}

func (g *GeminiAnalyzer) executeTile(ctx context.Context, prompt string, cropBytes []byte, apiKey, model string, res interactions.MediaResolution) (string, error) {
	if res == "" {
		res = g.resolutionForMode(ScanModeSingleShelf)
	}
	if g.runTileWithResFunc != nil {
		return g.runTileWithResFunc(ctx, prompt, cropBytes, apiKey, model, res)
	}
	if g.runTileFunc != nil {
		return g.runTileFunc(ctx, prompt, cropBytes, apiKey, model)
	}
	return g.runVisionInteractionWithConfig(
		ctx,
		prompt,
		shelfSchema,
		cropBytes,
		"image/jpeg",
		apiKey,
		model,
		res,
		interactions.ThinkingLevelLow,
		16384,
	)
}

func (g *GeminiAnalyzer) executeTileWithRetry(parentCtx context.Context, prompt string, cropBytes []byte, apiKey, model string, res interactions.MediaResolution, onRetry func()) (outText string, retries int, err error) {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	timeout := g.tileTimeout()
	maxRetries := g.tileMaxRetries()
	baseDelay := g.tileRetryBaseDelay()

	for attempt := 0; attempt <= maxRetries; attempt++ {
		if parentCtx.Err() != nil {
			return "", retries, parentCtx.Err()
		}
		tileCtx, cancel := context.WithTimeout(parentCtx, timeout)
		outText, err = g.executeTile(tileCtx, prompt, cropBytes, apiKey, model, res)
		cancel()
		if err == nil {
			return outText, retries, nil
		}
		if ctxErr := parentCtx.Err(); ctxErr != nil {
			return "", retries, ctxErr
		}
		if attempt >= maxRetries || !isRetryableTileError(parentCtx, err) {
			return "", retries, err
		}
		retries++
		if onRetry != nil {
			onRetry()
		}
		delay := computeRetryDelay(err, attempt, baseDelay)
		if sleepErr := sleepWithContext(parentCtx, delay, g.SleepFunc); sleepErr != nil {
			if ctxErr := parentCtx.Err(); ctxErr != nil {
				return "", retries, ctxErr
			}
			return "", retries, sleepErr
		}
	}
	return "", retries, err
}

func sleepWithContext(ctx context.Context, delay time.Duration, sleepFn func(context.Context, time.Duration) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if delay <= 0 {
		return nil
	}
	if sleepFn != nil {
		return sleepFn(ctx, delay)
	}
	timer := time.NewTimer(delay)
	select {
	case <-ctx.Done():
		timer.Stop()
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func isRetryableTileError(parentCtx context.Context, err error) bool {
	if err == nil || (parentCtx != nil && parentCtx.Err() != nil) {
		return false
	}
	if errors.Is(err, ErrMissingAPIKey) || errors.Is(err, context.Canceled) || isNonRetryableVisionAuthErr(err) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var interactionsErr *apierrors.APIError
	if errors.As(err, &interactionsErr) && interactionsErr != nil {
		return isRetryableHTTPStatus(interactionsErr.StatusCode)
	}
	var genaiErr genai.APIError
	if errors.As(err, &genaiErr) {
		return isRetryableHTTPStatus(genaiErr.Code)
	}
	var genaiErrPtr *genai.APIError
	if errors.As(err, &genaiErrPtr) && genaiErrPtr != nil {
		return isRetryableHTTPStatus(genaiErrPtr.Code)
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "status 408") ||
		strings.Contains(lower, "http 408") ||
		strings.Contains(lower, "request timeout") ||
		strings.Contains(lower, "status 429") ||
		strings.Contains(lower, "http 429") ||
		strings.Contains(lower, "status 503") ||
		strings.Contains(lower, "http 503") ||
		strings.Contains(lower, "status 502") ||
		strings.Contains(lower, "http 502") ||
		strings.Contains(lower, "status 504") ||
		strings.Contains(lower, "http 504") ||
		strings.Contains(lower, "status 500") ||
		strings.Contains(lower, "http 500") ||
		strings.Contains(lower, "too many requests") ||
		strings.Contains(lower, "resource_exhausted") ||
		strings.Contains(lower, "service unavailable") ||
		strings.Contains(lower, "unavailable") ||
		strings.Contains(lower, "overloaded")
}

func isRetryableHTTPStatus(code int) bool {
	switch code {
	case http.StatusRequestTimeout,
		http.StatusTooManyRequests,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func computeRetryDelay(err error, attempt int, baseDelay time.Duration) time.Duration {
	if baseDelay <= 0 {
		baseDelay = defaultTileRetryBase
	}
	var interactionsErr *apierrors.APIError
	if errors.As(err, &interactionsErr) && interactionsErr != nil && interactionsErr.RawResponse != nil {
		if ra := strings.TrimSpace(interactionsErr.RawResponse.Header.Get("Retry-After")); ra != "" {
			if secs, convErr := strconv.ParseInt(ra, 10, 64); convErr == nil && secs > 0 {
				maxSecs := int64(maxTileRetryDelay / time.Second)
				if secs >= maxSecs {
					return maxTileRetryDelay
				}
				return time.Duration(secs) * time.Second
			} else if errors.Is(convErr, strconv.ErrRange) && !strings.HasPrefix(ra, "-") {
				return maxTileRetryDelay
			}
		}
	}
	delay := min(baseDelay, maxTileRetryDelay)
	for i := 0; i < attempt; i++ {
		if delay >= maxTileRetryDelay/2 {
			delay = maxTileRetryDelay
			break
		}
		delay *= 2
	}
	// Deterministic small jitter based on current nanosecond low bits without math/rand lock contention.
	quarter := int64(baseDelay / 4)
	if quarter <= 0 {
		quarter = 1
	}
	jitter := time.Duration(time.Now().UnixNano() % quarter)
	if jitter < 0 {
		jitter = -jitter
	}
	if delay > maxTileRetryDelay-jitter {
		return maxTileRetryDelay
	}
	return delay + jitter
}

func isNonRetryableVisionAuthErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrMissingAPIKey) {
		return true
	}
	var interactionsErr *apierrors.APIError
	if errors.As(err, &interactionsErr) && interactionsErr != nil && (interactionsErr.StatusCode == http.StatusUnauthorized || interactionsErr.StatusCode == http.StatusForbidden) {
		return true
	}
	var interactionClientErr *apierrors.CreateInteractionClientError
	if errors.As(err, &interactionClientErr) && interactionClientErr != nil && interactionClientErr.HTTPMeta.Response != nil {
		code := interactionClientErr.HTTPMeta.Response.StatusCode
		if code == http.StatusUnauthorized || code == http.StatusForbidden {
			return true
		}
	}
	var genaiErr genai.APIError
	if errors.As(err, &genaiErr) && (genaiErr.Code == http.StatusUnauthorized || genaiErr.Code == http.StatusForbidden) {
		return true
	}
	var genaiErrPtr *genai.APIError
	if errors.As(err, &genaiErrPtr) && genaiErrPtr != nil && (genaiErrPtr.Code == http.StatusUnauthorized || genaiErrPtr.Code == http.StatusForbidden) {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "api_key_invalid") ||
		strings.Contains(lower, "api key not valid") ||
		strings.Contains(lower, "permission_denied") ||
		strings.Contains(lower, "unauthenticated") ||
		strings.Contains(lower, "status 401") ||
		strings.Contains(lower, "status 403") ||
		strings.Contains(lower, "http 401") ||
		strings.Contains(lower, "http 403")
}

func downscaleForPass01(img image.Image, fallbackBytes []byte, fallbackMime string, maxSide int) ([]byte, string) {
	if img == nil || maxSide <= 0 {
		return fallbackBytes, fallbackMime
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= maxSide && h <= maxSide {
		return fallbackBytes, fallbackMime
	}
	scale := float64(maxSide) / float64(max(w, h))
	nw := max(1, int(math.Round(float64(w)*scale)))
	nh := max(1, int(math.Round(float64(h)*scale)))
	dst := image.NewRGBA(image.Rect(0, 0, nw, nh))
	xdraw.ApproxBiLinear.Scale(dst, dst.Bounds(), img, b, xdraw.Src, nil)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 85}); err != nil {
		return fallbackBytes, fallbackMime
	}
	return buf.Bytes(), "image/jpeg"
}

func emitScanProgress(onProgress ProgressFunc, p ScanProgress) {
	if onProgress == nil {
		return
	}
	if p.UpdatedAt == "" {
		p.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	onProgress(p)
}

func (g *GeminiAnalyzer) analyzeDetailed(ctx context.Context, imageBytes []byte, mimeType, apiKey, model, scanMode string, onProgress ProgressFunc) (*ScanResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	mode := g.normalizeScanMode(scanMode)
	res := g.resolutionForMode(mode)
	effectiveModel := g.resolveModel(model)

	emitScanProgress(onProgress, ScanProgress{
		Stage:      "preparing",
		ScanMode:   mode,
		Resolution: string(res),
	})

	// Decode & auto-orient JPEG EXIF upfront so Pass 0, Pass 1, and tile crops share identical upright coordinates.
	img, workBytes, workMime, decErr := normalizeImageForVision(imageBytes, mimeType)
	if errors.Is(decErr, ErrImageTooLarge) {
		return nil, decErr
	}
	// Free caller reference inside this function once normalized if we re-encoded.
	imageBytes = nil

	passBytes, passMime := downscaleForPass01(img, workBytes, workMime, pass01MaxSidePx)

	emitScanProgress(onProgress, ScanProgress{
		Stage:      "triage",
		ScanMode:   mode,
		Resolution: string(res),
	})

	// Pass 0: ultra-fast, zero-output-token Gemini Decision 2 triage & boundary planning.
	triage, triageErr := g.TriageImage(ctx, passBytes, passMime, apiKey)
	if triageErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if isNonRetryableVisionAuthErr(triageErr) {
			return nil, triageErr
		}
		triage = nil
	}

	bands, route, readerModel, skipPass1, directSingle := planFromTriage(triage, 0, mode, effectiveModel)
	escalationModel := config.ModelGemini4Helium
	if target, tErr := g.resolveTarget(apiKey); tErr == nil && target.IsVertex() {
		escalationModel = config.ModelGemini4Hydrogen
		if readerModel == config.ModelGemini4Helium {
			readerModel = config.ModelGemini4Hydrogen
		}
	}
	if triage != nil {
		triage.Route = route
		triage.SkippedPass1 = skipPass1
		triage.ReaderModel = readerModel
	}

	if route == "not_books" {
		return &ScanResult{Triage: triage}, ErrNoBooksDetected
	}

	if directSingle {
		emitScanProgress(onProgress, ScanProgress{
			Stage:       "reading",
			ScanMode:    mode,
			Resolution:  string(interactions.MediaResolutionHigh),
			Route:       route,
			ReaderModel: readerModel,
			TotalTiles:  1,
		})
		fastBytes, fastMime := downscaleForPass01(img, workBytes, workMime, 1024)
		item, singleErr := g.runSingleItemPass(ctx, singleItemPrompt, fastBytes, fastMime, apiKey, readerModel, interactions.MediaResolutionHigh, 512)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return &ScanResult{Triage: triage}, ctxErr
		}
		if singleErr != nil && isNonRetryableVisionAuthErr(singleErr) {
			return &ScanResult{Triage: triage}, singleErr
		}
		if (singleErr != nil || !usableSingleBook(item)) && readerModel != escalationModel {
			escBytes, escMime := downscaleForPass01(img, workBytes, workMime, 1280)
			escItem, escErr := g.runSingleItemPass(ctx, singleItemPrompt, escBytes, escMime, apiKey, escalationModel, interactions.MediaResolutionHigh, 768)
			if ctxErr := ctx.Err(); ctxErr != nil {
				return &ScanResult{Triage: triage}, ctxErr
			}
			if escErr != nil && isNonRetryableVisionAuthErr(escErr) {
				return &ScanResult{Triage: triage}, escErr
			}
			if escErr == nil && usableSingleBook(escItem) {
				item = escItem
				singleErr = nil
				if triage != nil {
					triage.ReaderModel = escalationModel
					triage.Route = "single_item_escalated"
				}
			}
		}
		if singleErr == nil && usableSingleBook(item) {
			if triage != nil {
				triage.TileCount = 1
			}
			return &ScanResult{
				Books:     []DetectedBook{*item},
				Triage:    triage,
				TileCount: 1,
			}, nil
		}
		// Fall through to tiled/single-pass if single-item identification fails.
		skipPass1 = false
		if triage != nil {
			triage.SkippedPass1 = false
			triage.Route = "layout_fallback"
		}
	}

	if decErr != nil || img == nil {
		emitScanProgress(onProgress, ScanProgress{
			Stage:       "reading",
			ScanMode:    mode,
			Resolution:  string(res),
			Route:       route,
			ReaderModel: readerModel,
			TotalTiles:  1,
		})
		books, err := g.analyzeSinglePass(ctx, workBytes, workMime, apiKey, readerModel, mode)
		if err != nil {
			return &ScanResult{Triage: triage}, err
		}
		return &ScanResult{Books: books, Triage: triage}, nil
	}

	if !skipPass1 || len(bands) == 0 {
		emitScanProgress(onProgress, ScanProgress{
			Stage:       "layout",
			ScanMode:    mode,
			Resolution:  string(res),
			Route:       route,
			ReaderModel: readerModel,
		})
		detectedBands, layoutErr := g.detectShelfBands(ctx, passBytes, passMime, apiKey, readerModel)
		if layoutErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return &ScanResult{Triage: triage}, ctxErr
			}
			if isNonRetryableVisionAuthErr(layoutErr) {
				return &ScanResult{Triage: triage}, layoutErr
			}
		}
		if layoutErr != nil || len(detectedBands) == 0 {
			emitScanProgress(onProgress, ScanProgress{
				Stage:       "reading",
				ScanMode:    mode,
				Resolution:  string(res),
				Route:       route,
				ReaderModel: readerModel,
				TotalTiles:  1,
			})
			books, err := g.analyzeSinglePass(ctx, workBytes, workMime, apiKey, readerModel, mode)
			if err != nil {
				return &ScanResult{Triage: triage}, err
			}
			return &ScanResult{Books: books, Triage: triage}, nil
		}
		bands = detectedBands
	}

	tiles := planTilesWithLimits(bands, img.Bounds().Dx(), g.booksPerTile(), g.maxPlannedTiles())
	if len(tiles) == 0 {
		passBytes = nil
		emitScanProgress(onProgress, ScanProgress{
			Stage:       "reading",
			ScanMode:    mode,
			Resolution:  string(res),
			Route:       route,
			ReaderModel: readerModel,
			TotalTiles:  1,
		})
		books, err := g.analyzeSinglePass(ctx, workBytes, workMime, apiKey, readerModel, mode)
		if err != nil {
			return &ScanResult{Triage: triage}, err
		}
		return &ScanResult{Books: books, Triage: triage}, nil
	}
	passBytes = nil

	return g.runTiledAnalysis(ctx, img, tiles, triage, workBytes, workMime, apiKey, readerModel, mode, res, onProgress)
}

func (g *GeminiAnalyzer) runTiledAnalysis(
	ctx context.Context,
	img image.Image,
	tiles []tilePlan,
	triage *ScanTriage,
	workBytes []byte,
	workMime, apiKey, readerModel, scanMode string,
	res interactions.MediaResolution,
	onProgress ProgressFunc,
) (*ScanResult, error) {
	if triage != nil {
		triage.TileCount = len(tiles)
	}
	route := ""
	if triage != nil {
		route = triage.Route
	}
	tilePrompt := buildAdaptiveTilePrompt(triage)

	type tileRes struct {
		items   []DetectedBook
		retries int
		err     error
	}
	results := make([]tileRes, len(tiles))
	workers := g.tileWorkers()
	if workers > len(tiles) {
		workers = len(tiles)
	}
	if workers < 1 {
		workers = 1
	}
	tileCtx, cancelTiles := context.WithCancel(ctx)
	defer cancelTiles()

	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	var progMu sync.Mutex
	completedTiles := 0
	failedTiles := 0
	retriedTiles := 0
	detectedSoFar := 0

	// Dispatch onProgress callbacks outside progMu via a single FIFO goroutine so slow or
	// blocking callbacks never stall sibling tile workers yet remain strictly sequential.
	var (
		progQueue  []ScanProgress
		progCond   = sync.NewCond(&progMu)
		progClosed bool
		progDone   chan struct{}
	)
	if onProgress != nil {
		progDone = make(chan struct{})
		go func() {
			defer close(progDone)
			for {
				progMu.Lock()
				for len(progQueue) == 0 && !progClosed {
					progCond.Wait()
				}
				if len(progQueue) == 0 && progClosed {
					progMu.Unlock()
					return
				}
				batch := progQueue
				progQueue = nil
				progMu.Unlock()
				for _, p := range batch {
					emitScanProgress(onProgress, p)
				}
			}
		}()
	}
	drainProgress := func() {
		if progDone == nil {
			return
		}
		progMu.Lock()
		progClosed = true
		progCond.Broadcast()
		progMu.Unlock()
		<-progDone
	}
	enqueueReadingLocked := func() {
		if onProgress == nil {
			return
		}
		progQueue = append(progQueue, ScanProgress{
			Stage:          "reading",
			ScanMode:       scanMode,
			Resolution:     string(res),
			Route:          route,
			ReaderModel:    readerModel,
			TotalTiles:     len(tiles),
			CompletedTiles: completedTiles,
			FailedTiles:    failedTiles,
			RetriedTiles:   retriedTiles,
			DetectedSoFar:  detectedSoFar,
			UpdatedAt:      time.Now().UTC().Format(time.RFC3339),
		})
		progCond.Signal()
	}
	progMu.Lock()
	enqueueReadingLocked()
	progMu.Unlock()

	for i, tile := range tiles {
		wg.Add(1)
		go func(idx int, tp tilePlan) {
			defer wg.Done()
			if err := tileCtx.Err(); err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					err = ctxErr
				}
				results[idx] = tileRes{err: err}
				progMu.Lock()
				completedTiles++
				failedTiles++
				enqueueReadingLocked()
				progMu.Unlock()
				return
			}
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-tileCtx.Done():
				err := tileCtx.Err()
				if ctxErr := ctx.Err(); ctxErr != nil {
					err = ctxErr
				}
				results[idx] = tileRes{err: err}
				progMu.Lock()
				completedTiles++
				failedTiles++
				enqueueReadingLocked()
				progMu.Unlock()
				return
			}
			if err := tileCtx.Err(); err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					err = ctxErr
				}
				results[idx] = tileRes{err: err}
				progMu.Lock()
				completedTiles++
				failedTiles++
				enqueueReadingLocked()
				progMu.Unlock()
				return
			}

			cropBytes, cropErr := encodeJPEGNormalizedCrop(img, tp.Box2D, minUpscaleWidthPx)
			if cropErr != nil {
				results[idx] = tileRes{err: cropErr}
				progMu.Lock()
				completedTiles++
				failedTiles++
				enqueueReadingLocked()
				progMu.Unlock()
				return
			}
			outText, retries, err := g.executeTileWithRetry(tileCtx, tilePrompt, cropBytes, apiKey, readerModel, res, func() {
				progMu.Lock()
				retriedTiles++
				enqueueReadingLocked()
				progMu.Unlock()
			})
			if err != nil {
				if isNonRetryableVisionAuthErr(err) {
					cancelTiles()
				}
				results[idx] = tileRes{retries: retries, err: err}
				progMu.Lock()
				completedTiles++
				failedTiles++
				enqueueReadingLocked()
				progMu.Unlock()
				return
			}
			items, parseErr := ParseAndSortShelfResponse(outText)
			results[idx] = tileRes{items: items, retries: retries, err: parseErr}
			progMu.Lock()
			completedTiles++
			if parseErr != nil {
				failedTiles++
			} else {
				detectedSoFar += len(items)
			}
			enqueueReadingLocked()
			progMu.Unlock()
		}(i, tile)
	}
	wg.Wait()
	drainProgress()

	var allDets []tileDetection
	successCount := 0
	failedCount := 0
	totalRetries := 0
	var firstErr error
	var firstAuthErr error
	for i, r := range results {
		totalRetries += r.retries
		if r.err != nil {
			failedCount++
			if firstAuthErr == nil && isNonRetryableVisionAuthErr(r.err) {
				firstAuthErr = r.err
			}
			if firstErr == nil {
				firstErr = r.err
			}
			continue
		}
		successCount++
		tp := tiles[i]
		for _, item := range r.items {
			globalItem := item
			globalItem.Box2D = reprojectBox(item.Box2D, tp.Box2D)
			globalItem.ISBN = SanitizeISBN(globalItem.ISBN)
			touchesCut, interiorMin := evaluateCutProximity(item.Box2D, tp)
			allDets = append(allDets, tileDetection{
				Book:        globalItem,
				Tile:        tp,
				LocalBox:    item.Box2D,
				TouchesCut:  touchesCut,
				InteriorMin: interiorMin,
			})
		}
	}

	partialFailure := failedCount > 0 && successCount > 0
	if triage != nil {
		triage.TileCount = len(tiles)
		triage.FailedTiles = failedCount
		triage.TileRetries = totalRetries
		triage.PartialFailure = partialFailure
	}
	if failedCount > 0 {
		log.Printf("vision: tiled scan had %d/%d failed tiles (%d retries, partial_failure=%v): %v",
			failedCount, len(tiles), totalRetries, partialFailure, firstErr)
	}

	if successCount == 0 {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return &ScanResult{
				Triage:      triage,
				TileCount:   len(tiles),
				FailedTiles: failedCount,
				TileRetries: totalRetries,
			}, ctxErr
		}
		if firstAuthErr != nil {
			return &ScanResult{
				Triage:      triage,
				TileCount:   len(tiles),
				FailedTiles: failedCount,
				TileRetries: totalRetries,
			}, firstAuthErr
		}
		if firstErr != nil {
			return &ScanResult{
				Triage:      triage,
				TileCount:   len(tiles),
				FailedTiles: failedCount,
				TileRetries: totalRetries,
			}, firstErr
		}
		books, err := g.analyzeSinglePass(ctx, workBytes, workMime, apiKey, readerModel, scanMode)
		if err != nil {
			return &ScanResult{Triage: triage, TileCount: len(tiles)}, err
		}
		return &ScanResult{Books: books, Triage: triage, TileCount: len(tiles)}, nil
	}

	emitScanProgress(onProgress, ScanProgress{
		Stage:          "merging",
		ScanMode:       scanMode,
		Resolution:     string(res),
		Route:          route,
		ReaderModel:    readerModel,
		TotalTiles:     len(tiles),
		CompletedTiles: len(tiles),
		FailedTiles:    failedCount,
		RetriedTiles:   totalRetries,
		DetectedSoFar:  len(allDets),
	})

	return &ScanResult{
		Books:          mergeTileDetections(allDets),
		Triage:         triage,
		TileCount:      len(tiles),
		FailedTiles:    failedCount,
		TileRetries:    totalRetries,
		PartialFailure: partialFailure,
	}, nil
}

func reprojectBox(local, tile [4]int) [4]int {
	th := tile[2] - tile[0]
	tw := tile[3] - tile[1]
	ymin := tile[0] + int(math.Round(float64(local[0]*th)/1000.0))
	xmin := tile[1] + int(math.Round(float64(local[1]*tw)/1000.0))
	ymax := tile[0] + int(math.Round(float64(local[2]*th)/1000.0))
	xmax := tile[1] + int(math.Round(float64(local[3]*tw)/1000.0))
	return clampBox([4]int{ymin, xmin, ymax, xmax})
}

func evaluateCutProximity(local [4]int, tp tilePlan) (bool, int) {
	touches := false
	minDist := 500
	w := local[3] - local[1]
	h := local[2] - local[0]

	if tp.CutLeft {
		if local[1] < minDist {
			minDist = local[1]
		}
		if local[1] <= 10 && w < 52 {
			touches = true
		}
	}
	if tp.CutRight {
		d := 1000 - local[3]
		if d < minDist {
			minDist = d
		}
		if local[3] >= 990 && w < 52 {
			touches = true
		}
	}
	if tp.CutTop {
		if local[0] < minDist {
			minDist = local[0]
		}
		if local[0] <= 10 && h < 80 {
			touches = true
		}
	}
	if tp.CutBottom {
		d := 1000 - local[2]
		if d < minDist {
			minDist = d
		}
		if local[2] >= 990 && h < 80 {
			touches = true
		}
	}
	return touches, minDist
}

func mergeTileDetections(dets []tileDetection) []DetectedBook {
	// Drop clipped sliver fragments at internal cut boundaries when any other detection
	// from a different tile sits nearby away from a cut edge, OR if it's an extreme sliver.
	filtered := make([]tileDetection, 0, len(dets))
	for i, d := range dets {
		if d.TouchesCut {
			hasInteriorNeighbor := false
			for j, other := range dets {
				if i == j || other.Tile.Index == d.Tile.Index {
					continue
				}
				if boxesSamePhysicalBook(d, other) || horizOverlapRatio(d.Book.Box2D, other.Book.Box2D) >= 0.25 && verticalOverlapRatio(d.Book.Box2D[0], d.Book.Box2D[2], other.Book.Box2D[0], other.Book.Box2D[2]) >= 0.35 {
					if !other.TouchesCut {
						hasInteriorNeighbor = true
						break
					}
				}
			}
			if hasInteriorNeighbor {
				continue
			}
		}
		filtered = append(filtered, d)
	}

	// Merge cross-tile duplicates, keeping the highest-quality detection for each physical book.
	// Check ALL members of each cluster so we neither merge two detections from the same tile
	// (preserving side-by-side physical duplicate copies) nor miss transitive 3-tile overlaps.
	var clusters [][]tileDetection
	for _, d := range filtered {
		placed := false
		for ci := range clusters {
			sameTile := false
			matchesAny := false
			for _, member := range clusters[ci] {
				if member.Tile.Index == d.Tile.Index {
					sameTile = true
					break
				}
				if !matchesAny && boxesSamePhysicalBook(member, d) {
					matchesAny = true
				}
			}
			if sameTile {
				continue
			}
			if matchesAny {
				clusters[ci] = append(clusters[ci], d)
				placed = true
				break
			}
		}
		if !placed {
			clusters = append(clusters, []tileDetection{d})
		}
	}

	merged := make([]DetectedBook, 0, len(clusters))
	for _, cl := range clusters {
		best := cl[0]
		for _, cand := range cl[1:] {
			if detectionScore(cand) > detectionScore(best) {
				best = mergeFields(cand, best)
			} else {
				best = mergeFields(best, cand)
			}
		}
		merged = append(merged, best.Book)
	}

	SortBooksByShelf(merged)
	return merged
}

func boxesSamePhysicalBook(a, b tileDetection) bool {
	vOv := verticalOverlapRatio(a.Book.Box2D[0], a.Book.Box2D[2], b.Book.Box2D[0], b.Book.Box2D[2])
	if vOv < 0.35 {
		return false
	}
	hOv := horizOverlapRatio(a.Book.Box2D, b.Book.Box2D)
	if hOv >= 0.55 {
		return true
	}
	if hOv >= 0.25 && SameBookMetadata(a.Book, b.Book) {
		return true
	}
	// Handle minor bounding box shift across tiles when metadata clearly matches.
	if SameBookMetadata(a.Book, b.Book) {
		cA := float64(a.Book.Box2D[1]+a.Book.Box2D[3]) / 2.0
		cB := float64(b.Book.Box2D[1]+b.Book.Box2D[3]) / 2.0
		wA := float64(a.Book.Box2D[3] - a.Book.Box2D[1])
		wB := float64(b.Book.Box2D[3] - b.Book.Box2D[1])
		avgW := math.Max(10.0, (wA+wB)/2.0)
		if math.Abs(cA-cB) <= avgW*1.5 {
			return true
		}
	}
	return false
}

func horizOverlapRatio(a, b [4]int) float64 {
	start := max(a[1], b[1])
	end := min(a[3], b[3])
	if end <= start {
		return 0
	}
	minW := min(a[3]-a[1], b[3]-b[1])
	if minW <= 0 {
		return 0
	}
	return float64(end-start) / float64(minW)
}

func detectionScore(d tileDetection) int {
	score := 0
	if !d.TouchesCut {
		score += 1000
	}
	score += min(d.InteriorMin, 200)
	switch strings.ToLower(strings.TrimSpace(d.Book.Confidence)) {
	case "high":
		score += 300
	case "medium":
		score += 150
	default:
		score += 20
	}
	if strings.TrimSpace(d.Book.SeriesName) != "" {
		score += 40
	}
	if strings.TrimSpace(d.Book.VolumeNumber) != "" {
		score += 40
	}
	if strings.TrimSpace(d.Book.Authors) != "" {
		score += 20
	}
	if d.Book.ISBN != "" {
		score += 30
	}
	score += min(len(strings.TrimSpace(d.Book.Title)), 40)
	return score
}

func mergeFields(primary, secondary tileDetection) tileDetection {
	out := primary
	if strings.TrimSpace(out.Book.SeriesName) == "" {
		out.Book.SeriesName = secondary.Book.SeriesName
	}
	if strings.TrimSpace(out.Book.VolumeNumber) == "" {
		out.Book.VolumeNumber = secondary.Book.VolumeNumber
	}
	if strings.TrimSpace(out.Book.Authors) == "" {
		out.Book.Authors = secondary.Book.Authors
	}
	if strings.TrimSpace(out.Book.Illustrators) == "" {
		out.Book.Illustrators = secondary.Book.Illustrators
	}
	if strings.TrimSpace(out.Book.Publisher) == "" {
		out.Book.Publisher = secondary.Book.Publisher
	}
	if strings.TrimSpace(out.Book.Language) == "" {
		out.Book.Language = secondary.Book.Language
	}
	if out.Book.ISBN == "" {
		out.Book.ISBN = secondary.Book.ISBN
	}
	return out
}

func clampBox(b [4]int) [4]int {
	return [4]int{
		clampCoord(b[0]),
		clampCoord(b[1]),
		clampCoord(b[2]),
		clampCoord(b[3]),
	}
}

func encodeJPEGNormalizedCrop(src image.Image, box [4]int, minWidthPx int) ([]byte, error) {
	bounds := src.Bounds()
	w := bounds.Dx()
	h := bounds.Dy()
	if w <= 0 || h <= 0 {
		return nil, fmt.Errorf("empty source image")
	}

	box = clampBox(box)
	x0 := bounds.Min.X + int(math.Floor(float64(box[1])*float64(w)/1000.0))
	y0 := bounds.Min.Y + int(math.Floor(float64(box[0])*float64(h)/1000.0))
	x1 := bounds.Min.X + int(math.Ceil(float64(box[3])*float64(w)/1000.0))
	y1 := bounds.Min.Y + int(math.Ceil(float64(box[2])*float64(h)/1000.0))

	if x0 < bounds.Min.X {
		x0 = bounds.Min.X
	}
	if y0 < bounds.Min.Y {
		y0 = bounds.Min.Y
	}
	if x1 > bounds.Max.X {
		x1 = bounds.Max.X
	}
	if y1 > bounds.Max.Y {
		y1 = bounds.Max.Y
	}
	cropW := x1 - x0
	cropH := y1 - y0
	if cropW <= 2 || cropH <= 2 {
		return nil, fmt.Errorf("degenerate crop bounds (%dx%d)", cropW, cropH)
	}

	cropRect := image.Rect(0, 0, cropW, cropH)
	cropped := image.NewRGBA(cropRect)
	draw.Draw(cropped, cropRect, src, image.Point{X: x0, Y: y0}, draw.Src)

	var outImg image.Image = cropped
	const (
		maxCropUpscaleHeightPx = 4096
		maxCropUpscalePixels   = 4_000_000
	)
	if minWidthPx > 0 && cropW < minWidthPx {
		scale := float64(minWidthPx) / float64(cropW)
		if scale > 3.0 {
			scale = 3.0
		}
		if cropH > 0 {
			if hCap := float64(maxCropUpscaleHeightPx) / float64(cropH); hCap < scale {
				scale = hCap
			}
			if pCap := math.Sqrt(float64(maxCropUpscalePixels) / (float64(cropW) * float64(cropH))); pCap < scale {
				scale = pCap
			}
		}
		if scale > 1.05 {
			dstW := max(1, int(math.Round(float64(cropW)*scale)))
			dstH := max(1, int(math.Round(float64(cropH)*scale)))
			outImg = bilinearScale(cropped, dstW, dstH)
		}
	}

	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, outImg, &jpeg.Options{Quality: 94}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func bilinearScale(src *image.RGBA, dstW, dstH int) *image.RGBA {
	srcW := src.Bounds().Dx()
	srcH := src.Bounds().Dy()
	if srcW <= 0 || srcH <= 0 || dstW <= 0 || dstH <= 0 {
		return image.NewRGBA(image.Rect(0, 0, max(0, dstW), max(0, dstH)))
	}
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	xRatio := float64(srcW-1) / float64(max(1, dstW-1))
	yRatio := float64(srcH-1) / float64(max(1, dstH-1))

	// Precompute horizontal offsets and weights once for fast direct-Pix inner loop.
	x0Off := make([]int, dstW)
	x1Off := make([]int, dstW)
	wxArr := make([]float64, dstW)
	for x := 0; x < dstW; x++ {
		fx := float64(x) * xRatio
		x0 := int(fx)
		x1 := min(x0+1, srcW-1)
		x0Off[x] = x0 * 4
		x1Off[x] = x1 * 4
		wxArr[x] = fx - float64(x0)
	}

	srcPix := src.Pix
	srcStride := src.Stride
	dstPix := dst.Pix
	dstStride := dst.Stride

	for y := 0; y < dstH; y++ {
		fy := float64(y) * yRatio
		y0 := int(fy)
		y1 := min(y0+1, srcH-1)
		wy := fy - float64(y0)
		wyInv := 1.0 - wy

		row0 := y0 * srcStride
		row1 := y1 * srcStride
		dstRow := y * dstStride

		for x := 0; x < dstW; x++ {
			wx := wxArr[x]
			wxInv := 1.0 - wx

			w00 := wxInv * wyInv
			w10 := wx * wyInv
			w01 := wxInv * wy
			w11 := wx * wy

			i00 := row0 + x0Off[x]
			i10 := row0 + x1Off[x]
			i01 := row1 + x0Off[x]
			i11 := row1 + x1Off[x]

			di := dstRow + x*4
			dstPix[di] = uint8(w00*float64(srcPix[i00]) + w10*float64(srcPix[i10]) + w01*float64(srcPix[i01]) + w11*float64(srcPix[i11]) + 0.5)
			dstPix[di+1] = uint8(w00*float64(srcPix[i00+1]) + w10*float64(srcPix[i10+1]) + w01*float64(srcPix[i01+1]) + w11*float64(srcPix[i11+1]) + 0.5)
			dstPix[di+2] = uint8(w00*float64(srcPix[i00+2]) + w10*float64(srcPix[i10+2]) + w01*float64(srcPix[i01+2]) + w11*float64(srcPix[i11+2]) + 0.5)
			dstPix[di+3] = uint8(w00*float64(srcPix[i00+3]) + w10*float64(srcPix[i10+3]) + w01*float64(srcPix[i01+3]) + w11*float64(srcPix[i11+3]) + 0.5)
		}
	}
	return dst
}

// decodeAndOrientImage checks header dimensions before decoding JPEG, PNG, GIF, or WebP bytes
// and applies JPEG EXIF auto-orientation when an Orientation tag (2..8) is present.
func decodeAndOrientImage(data []byte) (img image.Image, format string, oriented bool, err error) {
	if _, _, bErr := ValidateImageBounds(data, MaxVisionImageDim, MaxVisionImagePixels); bErr != nil {
		return nil, "", false, bErr
	}
	img, format, err = image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, "", false, err
	}
	if format == "jpeg" {
		if orient := readJPEGEXIFOrientation(data); orient >= 2 && orient <= 8 {
			return applyEXIFOrientation(img, orient), format, true, nil
		}
	}
	return img, format, false, nil
}

// normalizeImageForVision decodes and auto-orients imageBytes. When JPEG EXIF orientation != 1
// or dimensions exceed maxVisionWorkSidePx, it downscales/re-encodes upright JPEG bytes so
// Pass 0, Pass 1, and tile crops stay bounded in memory and share identical coordinates.
func normalizeImageForVision(imageBytes []byte, mimeType string) (image.Image, []byte, string, error) {
	img, _, oriented, err := decodeAndOrientImage(imageBytes)
	if err != nil {
		return nil, imageBytes, mimeType, err
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	downscaled := false
	if max(w, h) > maxVisionWorkSidePx {
		scale := float64(maxVisionWorkSidePx) / float64(max(w, h))
		nw := max(1, int(math.Round(float64(w)*scale)))
		nh := max(1, int(math.Round(float64(h)*scale)))
		dst := image.NewRGBA(image.Rect(0, 0, nw, nh))
		xdraw.ApproxBiLinear.Scale(dst, dst.Bounds(), img, b, xdraw.Src, nil)
		img = dst
		downscaled = true
	}
	if oriented || downscaled {
		var buf bytes.Buffer
		if encErr := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 92}); encErr == nil {
			return img, buf.Bytes(), "image/jpeg", nil
		}
	}
	return img, imageBytes, mimeType, nil
}

// readJPEGEXIFOrientation parses the TIFF IFD0 Orientation tag (0x0112) from a JPEG APP1 Exif segment.
// Returns 1 (normal) if absent or malformed.
func readJPEGEXIFOrientation(data []byte) int {
	if len(data) < 4 || data[0] != 0xFF || data[1] != 0xD8 {
		return 1
	}
	pos := 2
	for pos+4 <= len(data) {
		if data[pos] != 0xFF {
			return 1
		}
		// Skip fill 0xFF bytes
		for pos < len(data) && data[pos] == 0xFF {
			pos++
		}
		if pos >= len(data) {
			return 1
		}
		marker := data[pos]
		pos++
		// SOS (0xDA) or EOI (0xD9) ends metadata headers.
		if marker == 0xDA || marker == 0xD9 {
			return 1
		}
		// Standalone markers without length
		if marker == 0x01 || (marker >= 0xD0 && marker <= 0xD7) {
			continue
		}
		if pos+2 > len(data) {
			return 1
		}
		segLen := int(binary.BigEndian.Uint16(data[pos : pos+2]))
		if segLen < 2 || pos+segLen > len(data) {
			return 1
		}
		seg := data[pos+2 : pos+segLen]
		pos += segLen

		if marker == 0xE1 && len(seg) >= 14 && bytes.Equal(seg[:6], []byte("Exif\x00\x00")) {
			return parseTIFFOrientation(seg[6:])
		}
	}
	return 1
}

func parseTIFFOrientation(tiff []byte) int {
	if len(tiff) < 8 {
		return 1
	}
	var bo binary.ByteOrder
	switch {
	case tiff[0] == 'I' && tiff[1] == 'I':
		bo = binary.LittleEndian
	case tiff[0] == 'M' && tiff[1] == 'M':
		bo = binary.BigEndian
	default:
		return 1
	}
	if bo.Uint16(tiff[2:4]) != 42 {
		return 1
	}
	ifdOff := int(bo.Uint32(tiff[4:8]))
	if ifdOff < 8 || ifdOff+2 > len(tiff) {
		return 1
	}
	numEntries := int(bo.Uint16(tiff[ifdOff : ifdOff+2]))
	entryPos := ifdOff + 2
	for i := 0; i < numEntries; i++ {
		if entryPos+12 > len(tiff) {
			return 1
		}
		tag := bo.Uint16(tiff[entryPos : entryPos+2])
		typ := bo.Uint16(tiff[entryPos+2 : entryPos+4])
		count := bo.Uint32(tiff[entryPos+4 : entryPos+8])
		if tag == 0x0112 && typ == 3 && count == 1 {
			val := int(bo.Uint16(tiff[entryPos+8 : entryPos+10]))
			if val >= 1 && val <= 8 {
				return val
			}
			return 1
		}
		entryPos += 12
	}
	return 1
}

func applyEXIFOrientation(src image.Image, orient int) image.Image {
	if orient <= 1 || orient > 8 {
		return src
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return src
	}

	dstW, dstH := w, h
	if orient >= 5 {
		dstW, dstH = h, w
	}
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	dstPix := dst.Pix
	dstStride := dst.Stride

	// Map destination coords directly from src without allocating an intermediate full-frame RGBA copy.
	switch s := src.(type) {
	case *image.RGBA:
		srcPix := s.Pix
		srcStride := s.Stride
		for sy := 0; sy < h; sy++ {
			sRow := (b.Min.Y-s.Rect.Min.Y+sy)*srcStride + (b.Min.X-s.Rect.Min.X)*4
			for sx := 0; sx < w; sx++ {
				dx, dy := orientedCoords(sx, sy, w, h, orient)
				si := sRow + sx*4
				di := dy*dstStride + dx*4
				copy(dstPix[di:di+4], srcPix[si:si+4])
			}
		}
	case *image.YCbCr:
		for sy := 0; sy < h; sy++ {
			py := b.Min.Y + sy
			for sx := 0; sx < w; sx++ {
				px := b.Min.X + sx
				yOff := s.YOffset(px, py)
				cOff := s.COffset(px, py)
				r, g, bl := ycbcrToRGB(s.Y[yOff], s.Cb[cOff], s.Cr[cOff])
				dx, dy := orientedCoords(sx, sy, w, h, orient)
				di := dy*dstStride + dx*4
				dstPix[di] = r
				dstPix[di+1] = g
				dstPix[di+2] = bl
				dstPix[di+3] = 255
			}
		}
	default:
		for sy := 0; sy < h; sy++ {
			py := b.Min.Y + sy
			for sx := 0; sx < w; sx++ {
				r, g, bl, a := src.At(b.Min.X+sx, py).RGBA()
				dx, dy := orientedCoords(sx, sy, w, h, orient)
				di := dy*dstStride + dx*4
				dstPix[di] = uint8(r >> 8)
				dstPix[di+1] = uint8(g >> 8)
				dstPix[di+2] = uint8(bl >> 8)
				dstPix[di+3] = uint8(a >> 8)
			}
		}
	}
	return dst
}

func orientedCoords(sx, sy, w, h, orient int) (int, int) {
	switch orient {
	case 2: // Flip horizontal
		return w - 1 - sx, sy
	case 3: // Rotate 180
		return w - 1 - sx, h - 1 - sy
	case 4: // Flip vertical
		return sx, h - 1 - sy
	case 5: // Transpose
		return sy, sx
	case 6: // Rotate 90 CW
		return h - 1 - sy, sx
	case 7: // Transverse
		return h - 1 - sy, w - 1 - sx
	case 8: // Rotate 270 CW (90 CCW)
		return sy, w - 1 - sx
	default:
		return sx, sy
	}
}

func ycbcrToRGB(y, cb, cr uint8) (uint8, uint8, uint8) {
	yy := int32(y) * 0x10101
	cb1 := int32(cb) - 128
	cr1 := int32(cr) - 128
	r := (yy + 91881*cr1) >> 16
	g := (yy - 22554*cb1 - 46802*cr1) >> 16
	b := (yy + 116130*cb1) >> 16
	if r < 0 {
		r = 0
	} else if r > 255 {
		r = 255
	}
	if g < 0 {
		g = 0
	} else if g > 255 {
		g = 255
	}
	if b < 0 {
		b = 0
	} else if b > 255 {
		b = 255
	}
	return uint8(r), uint8(g), uint8(b)
}

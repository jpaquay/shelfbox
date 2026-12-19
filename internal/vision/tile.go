package vision

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"math"
	"strings"
	"sync"

	"google.golang.org/genai/interactions/models/interactions"
)

const (
	defaultBooksPerTile = 20
	maxPlannedTiles     = 14
	tileOverlapFrac     = 0.24
	maxTileWorkers      = 6
	minUpscaleWidthPx   = 900
)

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
	layoutModel := strings.TrimSpace(model)
	if layoutModel == "" {
		layoutModel = g.DefaultModel
	}
	// Pass 1 only localizes shelf rectangles; Helium/Hydrogen handle layout geometry fast and cheaply.
	if layoutModel != "gemini-4-helium" && layoutModel != "gemini-4-hydrogen" {
		layoutModel = "gemini-4-helium"
	}
	outText, err := g.runVisionInteractionWithConfig(
		ctx,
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
	cleaned := cleanJSONFence(outText)
	var parsed layoutResponse
	if err := json.Unmarshal([]byte(cleaned), &parsed); err != nil {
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
	if len(bands) == 0 {
		return nil
	}
	totalEst := 0
	for _, b := range bands {
		totalEst += b.EstimatedBooks
	}
	// Single sparse shelf occupying nearly the whole frame needs no tiling.
	if len(bands) == 1 && totalEst <= defaultBooksPerTile {
		b := bands[0].Box2D
		if (b[2]-b[0]) > 750 && (b[3]-b[1]) > 820 {
			return nil
		}
	}

	booksPerTile := defaultBooksPerTile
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
	for len(tiles) > maxPlannedTiles && booksPerTile < 45 {
		booksPerTile += 6
		tiles = build(booksPerTile)
	}
	return tiles
}

func (g *GeminiAnalyzer) analyzeDetailed(ctx context.Context, imageBytes []byte, mimeType, apiKey, model, scanMode string) (*ScanResult, error) {
	effectiveModel := strings.TrimSpace(model)
	if effectiveModel == "" {
		effectiveModel = g.DefaultModel
	}
	if effectiveModel == "" {
		effectiveModel = "gemini-4-neon"
	}

	// Pass 0: ultra-fast, zero-output-token Gemini Decision 2 triage & boundary planning.
	triage, triageErr := g.TriageImage(ctx, imageBytes, mimeType, apiKey)
	if triageErr != nil {
		triage = nil
	}

	bands, route, readerModel, skipPass1, directSingle := planFromTriage(triage, 0, scanMode, effectiveModel)
	if triage != nil {
		triage.Route = route
		triage.SkippedPass1 = skipPass1
		triage.ReaderModel = readerModel
	}

	if route == "not_books" {
		return &ScanResult{Triage: triage}, ErrNoBooksDetected
	}

	if directSingle {
		if item, err := g.IdentifySingleItem(ctx, imageBytes, mimeType, apiKey, readerModel); err == nil && item != nil {
			if triage != nil {
				triage.TileCount = 1
			}
			return &ScanResult{
				Books:  []DetectedBook{*item},
				Triage: triage,
			}, nil
		}
		// Fall through to tiled/single-pass if single-item identification fails.
		skipPass1 = false
		if triage != nil {
			triage.SkippedPass1 = false
			triage.Route = "layout_fallback"
		}
	}

	img, _, decErr := image.Decode(bytes.NewReader(imageBytes))
	if decErr != nil {
		books, err := g.analyzeSinglePass(ctx, imageBytes, mimeType, apiKey, readerModel, scanMode)
		if err != nil {
			return &ScanResult{Triage: triage}, err
		}
		return &ScanResult{Books: books, Triage: triage}, nil
	}

	if !skipPass1 || len(bands) == 0 {
		detectedBands, layoutErr := g.detectShelfBands(ctx, imageBytes, mimeType, apiKey, readerModel)
		if layoutErr != nil || len(detectedBands) == 0 {
			books, err := g.analyzeSinglePass(ctx, imageBytes, mimeType, apiKey, readerModel, scanMode)
			if err != nil {
				return &ScanResult{Triage: triage}, err
			}
			return &ScanResult{Books: books, Triage: triage}, nil
		}
		bands = detectedBands
	}

	tiles := planTiles(bands, img.Bounds().Dx())
	if len(tiles) == 0 {
		books, err := g.analyzeSinglePass(ctx, imageBytes, mimeType, apiKey, readerModel, scanMode)
		if err != nil {
			return &ScanResult{Triage: triage}, err
		}
		return &ScanResult{Books: books, Triage: triage}, nil
	}

	if triage != nil {
		triage.TileCount = len(tiles)
	}
	tilePrompt := buildAdaptiveTilePrompt(triage)

	// Single cropped tight band uses tile analyzer directly (faster & cleaner than uncropped frame).
	type tileRes struct {
		items []DetectedBook
		err   error
	}
	results := make([]tileRes, len(tiles))
	sem := make(chan struct{}, maxTileWorkers)
	var wg sync.WaitGroup

	for i, tile := range tiles {
		wg.Add(1)
		go func(idx int, tp tilePlan) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			cropBytes, cropErr := encodeJPEGNormalizedCrop(img, tp.Box2D, minUpscaleWidthPx)
			if cropErr != nil {
				results[idx] = tileRes{err: cropErr}
				return
			}
			outText, err := g.runVisionInteractionWithConfig(
				ctx,
				tilePrompt,
				shelfSchema,
				cropBytes,
				"image/jpeg",
				apiKey,
				readerModel,
				interactions.MediaResolutionUltraHigh,
				interactions.ThinkingLevelLow,
				16384,
			)
			if err != nil {
				results[idx] = tileRes{err: err}
				return
			}
			items, parseErr := ParseAndSortShelfResponse(outText)
			results[idx] = tileRes{items: items, err: parseErr}
		}(i, tile)
	}
	wg.Wait()

	var allDets []tileDetection
	successCount := 0
	var firstErr error
	for i, res := range results {
		if res.err != nil {
			if firstErr == nil {
				firstErr = res.err
			}
			continue
		}
		successCount++
		tp := tiles[i]
		for _, item := range res.items {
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

	if successCount == 0 {
		if firstErr != nil {
			return &ScanResult{Triage: triage}, firstErr
		}
		books, err := g.analyzeSinglePass(ctx, imageBytes, mimeType, apiKey, readerModel, scanMode)
		if err != nil {
			return &ScanResult{Triage: triage}, err
		}
		return &ScanResult{Books: books, Triage: triage}, nil
	}

	return &ScanResult{
		Books:  mergeTileDetections(allDets),
		Triage: triage,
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
	var clusters [][]tileDetection
	for _, d := range filtered {
		placed := false
		for ci := range clusters {
			// Check against cluster representative(s). Never merge two detections from the SAME tile
			// unless nearly identical spatial box + metadata (already handled per-tile).
			rep := clusters[ci][0]
			if rep.Tile.Index == d.Tile.Index {
				continue
			}
			if boxesSamePhysicalBook(rep, d) {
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

	x0 := bounds.Min.X + int(math.Floor(float64(box[1]*w)/1000.0))
	y0 := bounds.Min.Y + int(math.Floor(float64(box[0]*h)/1000.0))
	x1 := bounds.Min.X + int(math.Ceil(float64(box[3]*w)/1000.0))
	y1 := bounds.Min.Y + int(math.Ceil(float64(box[2]*h)/1000.0))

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
	if minWidthPx > 0 && cropW < minWidthPx {
		scale := int(math.Ceil(float64(minWidthPx) / float64(cropW)))
		if scale > 3 {
			scale = 3
		}
		if scale >= 2 {
			outImg = bilinearScale(cropped, cropW*scale, cropH*scale)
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
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	xRatio := float64(srcW-1) / float64(max(1, dstW-1))
	yRatio := float64(srcH-1) / float64(max(1, dstH-1))

	for y := 0; y < dstH; y++ {
		fy := float64(y) * yRatio
		y0 := int(fy)
		y1 := min(y0+1, srcH-1)
		wy := fy - float64(y0)
		for x := 0; x < dstW; x++ {
			fx := float64(x) * xRatio
			x0 := int(fx)
			x1 := min(x0+1, srcW-1)
			wx := fx - float64(x0)

			c00 := src.RGBAAt(x0, y0)
			c10 := src.RGBAAt(x1, y0)
			c01 := src.RGBAAt(x0, y1)
			c11 := src.RGBAAt(x1, y1)

			r := (1-wx)*(1-wy)*float64(c00.R) + wx*(1-wy)*float64(c10.R) + (1-wx)*wy*float64(c01.R) + wx*wy*float64(c11.R)
			g := (1-wx)*(1-wy)*float64(c00.G) + wx*(1-wy)*float64(c10.G) + (1-wx)*wy*float64(c01.G) + wx*wy*float64(c11.G)
			b := (1-wx)*(1-wy)*float64(c00.B) + wx*(1-wy)*float64(c10.B) + (1-wx)*wy*float64(c01.B) + wx*wy*float64(c11.B)
			dst.SetRGBA(x, y, color.RGBA{
				R: uint8(math.Round(r)),
				G: uint8(math.Round(g)),
				B: uint8(math.Round(b)),
				A: 255,
			})
		}
	}
	return dst
}

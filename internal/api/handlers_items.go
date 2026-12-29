package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/jpaquay/shelfbox/internal/blob"
	"github.com/jpaquay/shelfbox/internal/crypto"
	"github.com/jpaquay/shelfbox/internal/db"
)

const (
	maxCoverWidth  = 480
	maxCoverHeight = 720
	maxCoverDim    = 4096
	maxCoverPixels = 16_000_000

	maxResourceIDLen     = 128
	maxQueryParamLen     = 512
	maxFilterParamLen    = 64
	maxItemTitleLen      = 500
	maxItemTextLen       = 1000
	maxItemLongTextLen   = 10000
	maxItemShortFieldLen = 64
	maxItemCodeLen       = 32
	maxItemURLLen        = 2048
	maxItemLabels        = 50
	maxLoanedToLen       = 200
	maxExpectedTotal     = 10000
	maxWishlistVolume    = 100000
)

func isValidResourceID(id string) bool {
	if id == "" || len(id) > maxResourceIDLen || id == "." || id == ".." {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if c <= 0x20 || c == 0x7f || c == '/' || c == '\\' {
			return false
		}
	}
	return true
}

func isSafeBlobFilename(name string) bool {
	if name == "" || name == "." || name == ".." || len(name) > maxResourceIDLen+16 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c < 0x20 || c == 0x7f || c == '/' || c == '\\' {
			return false
		}
	}
	return true
}

func validateCoverSourceURL(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	if len(raw) > maxItemURLLen {
		return fmt.Errorf("cover_source_url exceeds max length")
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("invalid cover_source_url")
	}
	return nil
}

func validateItemInputBounds(in *db.ItemInput) error {
	switch {
	case len(in.Title) > maxItemTitleLen:
		return fmt.Errorf("title exceeds max length")
	case len(in.Subtitle) > maxItemTitleLen:
		return fmt.Errorf("subtitle exceeds max length")
	case len(in.ItemType) > maxItemShortFieldLen:
		return fmt.Errorf("item_type exceeds max length")
	case len(in.SeriesName) > 300:
		return fmt.Errorf("series_name exceeds max length")
	case len(in.VolumeNumber) > maxItemShortFieldLen:
		return fmt.Errorf("volume_number exceeds max length")
	case len(in.Authors) > maxItemTextLen:
		return fmt.Errorf("authors exceeds max length")
	case len(in.Illustrators) > maxItemTextLen:
		return fmt.Errorf("illustrators exceeds max length")
	case len(in.Publisher) > 300:
		return fmt.Errorf("publisher exceeds max length")
	case len(in.ISBN10) > maxItemCodeLen || len(in.ISBN13) > maxItemCodeLen:
		return fmt.Errorf("isbn exceeds max length")
	case len(in.Language) > maxItemCodeLen:
		return fmt.Errorf("language exceeds max length")
	case len(in.Summary) > maxItemLongTextLen:
		return fmt.Errorf("summary exceeds max length")
	case len(in.Notes) > maxItemLongTextLen:
		return fmt.Errorf("notes exceeds max length")
	case len(in.ReadingStatus) > maxItemShortFieldLen:
		return fmt.Errorf("reading_status exceeds max length")
	case len(in.EnrichStatus) > maxItemShortFieldLen:
		return fmt.Errorf("enrich_status exceeds max length")
	case len(in.LoanedTo) > maxLoanedToLen:
		return fmt.Errorf("loaned_to exceeds max length")
	case len(in.LoanDueAt) > maxItemShortFieldLen:
		return fmt.Errorf("loan_due_at exceeds max length")
	case len(in.LabelIDs) > maxItemLabels:
		return fmt.Errorf("too many label_ids")
	}
	if loc := strings.TrimSpace(in.LocationID); loc != "" && !isValidResourceID(loc) {
		return fmt.Errorf("invalid location_id")
	}
	if candID := strings.TrimSpace(in.ScanCandidateID); candID != "" && !isValidResourceID(candID) {
		return fmt.Errorf("invalid scan_candidate_id")
	}
	for _, lid := range in.LabelIDs {
		if trimmed := strings.TrimSpace(lid); trimmed != "" && !isValidResourceID(trimmed) {
			return fmt.Errorf("invalid label_id")
		}
	}
	return validateCoverSourceURL(in.CoverSourceURL)
}

// ifNoneMatchMatches implements RFC 9110 §13.1.2 weak comparison for If-None-Match.
func ifNoneMatchMatches(header, etag string) bool {
	header = strings.TrimSpace(header)
	if header == "" {
		return false
	}
	if header == "*" {
		return true
	}
	normalizeTag := func(tag string) string {
		tag = strings.TrimSpace(tag)
		if strings.HasPrefix(tag, "W/") || strings.HasPrefix(tag, "w/") {
			tag = strings.TrimSpace(tag[2:])
		}
		if len(tag) >= 2 && tag[0] == '"' && tag[len(tag)-1] == '"' {
			return tag[1 : len(tag)-1]
		}
		return tag
	}
	target := normalizeTag(etag)
	if target == "" {
		return false
	}
	// Parse comma-separated entity-tags respecting quoted strings.
	inQuotes := false
	escaped := false
	start := 0
	for i := 0; i <= len(header); i++ {
		if i < len(header) {
			c := header[i]
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' && inQuotes {
				escaped = true
				continue
			}
			if c == '"' {
				inQuotes = !inQuotes
				continue
			}
			if c != ',' || inQuotes {
				continue
			}
		}
		token := strings.TrimSpace(header[start:i])
		if token == "*" || (token != "" && normalizeTag(token) == target) {
			return true
		}
		start = i + 1
	}
	return false
}

// sanitizeAndResizeCover decodes an uploaded cover image, resizes it proportionally
// to fit within maxCoverWidth x maxCoverHeight, and re-encodes it to strip EXIF/metadata.
func sanitizeAndResizeCover(data []byte, mimeType string) ([]byte, string, string, error) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, "", "", fmt.Errorf("invalid image data: %w", err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > maxCoverDim || cfg.Height > maxCoverDim || int64(cfg.Width)*int64(cfg.Height) > maxCoverPixels {
		return nil, "", "", fmt.Errorf("image dimensions out of bounds (%dx%d)", cfg.Width, cfg.Height)
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, "", "", fmt.Errorf("decode image: %w", err)
	}
	outImg := resizeImageFit(src, maxCoverWidth, maxCoverHeight)

	var buf bytes.Buffer
	switch mimeType {
	case "image/jpeg":
		if err := jpeg.Encode(&buf, outImg, &jpeg.Options{Quality: 85}); err != nil {
			return nil, "", "", err
		}
		return buf.Bytes(), ".jpg", "image/jpeg", nil
	case "image/png":
		if err := png.Encode(&buf, outImg); err != nil {
			return nil, "", "", err
		}
		return buf.Bytes(), ".png", "image/png", nil
	case "image/gif":
		if err := gif.Encode(&buf, outImg, nil); err != nil {
			return nil, "", "", err
		}
		return buf.Bytes(), ".gif", "image/gif", nil
	default:
		return nil, "", "", fmt.Errorf("unsupported image type: %s", mimeType)
	}
}

func resizeImageFit(src image.Image, maxW, maxH int) image.Image {
	b := src.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	if srcW <= maxW && srcH <= maxH {
		return src
	}
	scale := math.Min(float64(maxW)/float64(srcW), float64(maxH)/float64(srcH))
	dstW := int(math.Round(float64(srcW) * scale))
	dstH := int(math.Round(float64(srcH) * scale))
	if dstW < 1 {
		dstW = 1
	}
	if dstH < 1 {
		dstH = 1
	}
	if dstW > maxW {
		dstW = maxW
	}
	if dstH > maxH {
		dstH = maxH
	}

	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	xRatio := float64(srcW) / float64(dstW)
	yRatio := float64(srcH) / float64(dstH)
	for dy := 0; dy < dstH; dy++ {
		sy := (float64(dy)+0.5)*yRatio - 0.5
		if sy < 0 {
			sy = 0
		}
		y0 := int(math.Floor(sy))
		y1 := y0 + 1
		if y0 >= srcH {
			y0 = srcH - 1
		}
		if y1 >= srcH {
			y1 = srcH - 1
		}
		wy := sy - float64(y0)
		for dx := 0; dx < dstW; dx++ {
			sx := (float64(dx)+0.5)*xRatio - 0.5
			if sx < 0 {
				sx = 0
			}
			x0 := int(math.Floor(sx))
			x1 := x0 + 1
			if x0 >= srcW {
				x0 = srcW - 1
			}
			if x1 >= srcW {
				x1 = srcW - 1
			}
			wx := sx - float64(x0)

			r00, g00, b00, a00 := src.At(b.Min.X+x0, b.Min.Y+y0).RGBA()
			r10, g10, b10, a10 := src.At(b.Min.X+x1, b.Min.Y+y0).RGBA()
			r01, g01, b01, a01 := src.At(b.Min.X+x0, b.Min.Y+y1).RGBA()
			r11, g11, b11, a11 := src.At(b.Min.X+x1, b.Min.Y+y1).RGBA()

			interp := func(c00, c10, c01, c11 uint32) uint8 {
				top := float64(c00)*(1-wx) + float64(c10)*wx
				bot := float64(c01)*(1-wx) + float64(c11)*wx
				v := (top*(1-wy) + bot*wy) / 257.0
				if v < 0 {
					return 0
				}
				if v > 255 {
					return 255
				}
				return uint8(math.Round(v))
			}
			dst.SetRGBA(dx, dy, color.RGBA{
				R: interp(r00, r10, r01, r11),
				G: interp(g00, g10, g01, g11),
				B: interp(b00, b10, b01, b11),
				A: interp(a00, a10, a01, a11),
			})
		}
	}
	return dst
}

func (s *Server) handleListItems(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	queryStr := q.Get("q")
	locationID := q.Get("location_id")
	labelID := q.Get("label_id")
	seriesID := q.Get("series_id")
	itemType := q.Get("item_type")
	readingStatus := q.Get("reading_status")
	coverStatus := q.Get("cover_status")
	sortParam := q.Get("sort")
	if len(queryStr) > maxQueryParamLen ||
		len(locationID) > maxResourceIDLen ||
		len(labelID) > maxResourceIDLen ||
		len(seriesID) > maxResourceIDLen ||
		len(itemType) > maxFilterParamLen ||
		len(readingStatus) > maxFilterParamLen ||
		len(coverStatus) > maxFilterParamLen ||
		len(sortParam) > maxFilterParamLen {
		writeError(w, http.StatusBadRequest, "query parameter exceeds max length")
		return
	}
	filter := db.ItemFilter{
		Query:         queryStr,
		LocationID:    locationID,
		LabelID:       labelID,
		ItemType:      itemType,
		ReadingStatus: readingStatus,
		CoverStatus:   coverStatus,
		SeriesID:      seriesID,
		Sort:          sortParam,
	}
	if v := q.Get("loaned"); v == "true" || v == "1" {
		b := true
		filter.Loaned = &b
	} else if v == "false" || v == "0" {
		b := false
		filter.Loaned = &b
	}
	if v, err := strconv.Atoi(q.Get("limit")); err == nil && v > 0 {
		filter.Limit = v
	}
	if v, err := strconv.Atoi(q.Get("offset")); err == nil && v >= 0 {
		filter.Offset = v
	}

	items, total, err := s.Store.ListItems(r.Context(), filter)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items": items,
		"total": total,
	})
}

func (s *Server) handleCreateItem(w http.ResponseWriter, r *http.Request) {
	var in db.ItemInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	if err := validateItemInputBounds(&in); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	if in.Summary != "" && in.CoverSourceURL != "" {
		in.EnrichStatus = "manual"
	}

	item, err := s.Store.CreateItem(r.Context(), in)
	if err != nil {
		writeStoreError(w, err)
		return
	}

	if item.ReadingStatus != "wishlist" && (item.CoverPath == "" || item.Summary == "") && s.Enrich != nil {
		if item.CoverSourceURL != "" {
			if cp, err := s.Enrich.DownloadAndCacheCover(r.Context(), item.ID, item.CoverSourceURL); err == nil {
				_ = s.Store.SetItemCover(r.Context(), item.ID, cp, item.CoverSourceURL)
				if refreshed, err := s.Store.GetItem(r.Context(), item.ID); err == nil {
					item = refreshed
				}
				if item.Summary == "" {
					s.Enrich.Enqueue(r.Context(), item.ID)
				}
			} else {
				s.Enrich.Enqueue(r.Context(), item.ID)
			}
		} else {
			s.Enrich.Enqueue(r.Context(), item.ID)
		}
	}

	writeJSON(w, http.StatusCreated, item)
}

func (s *Server) handleGetItem(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !isValidResourceID(id) {
		writeError(w, http.StatusBadRequest, "invalid item id")
		return
	}
	item, err := s.Store.GetItem(r.Context(), id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (s *Server) handleUpdateItem(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !isValidResourceID(id) {
		writeError(w, http.StatusBadRequest, "invalid item id")
		return
	}
	var in db.ItemInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	if err := validateItemInputBounds(&in); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	item, err := s.Store.UpdateItem(r.Context(), id, in)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (s *Server) handleDeleteItem(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !isValidResourceID(id) {
		writeError(w, http.StatusBadRequest, "invalid item id")
		return
	}
	item, err := s.Store.GetItem(r.Context(), id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if err := s.Store.DeleteItem(r.Context(), id); err != nil {
		writeStoreError(w, err)
		return
	}
	if item.CoverPath != "" && !strings.HasPrefix(item.CoverPath, "shared:") && s.Blobs != nil {
		if base := filepath.Base(item.CoverPath); isSafeBlobFilename(base) {
			_ = s.Blobs.Delete(r.Context(), blob.KindCovers, base)
		}
	}
	writeJSON(w, http.StatusOK, map[string]string{"deleted": id})
}

func (s *Server) handleGetItemCover(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !isValidResourceID(id) {
		writeError(w, http.StatusBadRequest, "invalid item id")
		return
	}
	item, err := s.Store.GetItem(r.Context(), id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if item.CoverPath == "" || s.Blobs == nil {
		writeError(w, http.StatusNotFound, "no cover cached")
		return
	}
	if strings.HasPrefix(item.CoverPath, "shared:") {
		name := filepath.Base(strings.TrimPrefix(item.CoverPath, "shared:"))
		if !isSafeBlobFilename(name) {
			writeError(w, http.StatusNotFound, "cover file missing")
			return
		}
		hash := strings.TrimSuffix(name, filepath.Ext(name))
		etag := fmt.Sprintf("\"%s\"", hash)
		cacheControl := "private, no-cache"
		if v := strings.TrimSpace(r.URL.Query().Get("v")); v != "" && (v == hash || (len(v) >= 8 && strings.HasPrefix(hash, v))) {
			cacheControl = "private, max-age=31536000, immutable"
		}
		if ifNoneMatchMatches(r.Header.Get("If-None-Match"), etag) {
			w.Header().Set("ETag", etag)
			w.Header().Set("Cache-Control", cacheControl)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		if ss, ok := s.Blobs.(blob.StreamStore); ok {
			rc, meta, err := ss.OpenReader(r.Context(), blob.KindSharedCovers, name)
			if err != nil {
				writeError(w, http.StatusNotFound, "cover file missing")
				return
			}
			defer rc.Close()
			w.Header().Set("Content-Type", meta.ContentType)
			w.Header().Set("ETag", etag)
			w.Header().Set("Cache-Control", cacheControl)
			w.WriteHeader(http.StatusOK)
			_, _ = io.Copy(w, rc)
			return
		}
		data, ct, err := s.Blobs.Get(r.Context(), blob.KindSharedCovers, name)
		if err != nil {
			writeError(w, http.StatusNotFound, "cover file missing")
			return
		}
		w.Header().Set("Content-Type", ct)
		w.Header().Set("ETag", etag)
		w.Header().Set("Cache-Control", cacheControl)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
		return
	}
	filename := filepath.Base(item.CoverPath)
	if !isSafeBlobFilename(filename) {
		writeError(w, http.StatusNotFound, "cover file missing")
		return
	}
	cacheControl := "private, no-cache"
	if ss, ok := s.Blobs.(blob.StreamStore); ok {
		meta, err := ss.Stat(r.Context(), blob.KindCovers, filename)
		if err != nil {
			writeError(w, http.StatusNotFound, "cover file missing")
			return
		}
		var etag string
		if meta.ETag != "" {
			etag = fmt.Sprintf("\"%s\"", meta.ETag)
			if ifNoneMatchMatches(r.Header.Get("If-None-Match"), etag) {
				w.Header().Set("ETag", etag)
				w.Header().Set("Cache-Control", cacheControl)
				w.WriteHeader(http.StatusNotModified)
				return
			}
		}
		rc, rmeta, err := ss.OpenReader(r.Context(), blob.KindCovers, filename)
		if err != nil {
			writeError(w, http.StatusNotFound, "cover file missing")
			return
		}
		defer rc.Close()
		ct := rmeta.ContentType
		if ct == "" {
			ct = meta.ContentType
		}
		w.Header().Set("Content-Type", ct)
		if etag != "" {
			w.Header().Set("ETag", etag)
		}
		w.Header().Set("Cache-Control", cacheControl)
		w.WriteHeader(http.StatusOK)
		_, _ = io.Copy(w, rc)
		return
	}
	data, ct, err := s.Blobs.Get(r.Context(), blob.KindCovers, filename)
	if err != nil {
		writeError(w, http.StatusNotFound, "cover file missing")
		return
	}
	sum := sha256.Sum256(data)
	hash := hex.EncodeToString(sum[:])
	etag := fmt.Sprintf("\"%s\"", hash)
	if ifNoneMatchMatches(r.Header.Get("If-None-Match"), etag) {
		w.Header().Set("ETag", etag)
		w.Header().Set("Cache-Control", cacheControl)
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", cacheControl)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) handleUploadItemCover(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !isValidResourceID(id) {
		writeError(w, http.StatusBadRequest, "invalid item id")
		return
	}
	existing, err := s.Store.GetItem(r.Context(), id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if s.Blobs == nil {
		writeError(w, http.StatusServiceUnavailable, "blob store unavailable")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 6<<20)
	if err := r.ParseMultipartForm(4 << 20); err != nil {
		writeError(w, http.StatusBadRequest, "invalid cover upload")
		return
	}
	if r.MultipartForm != nil {
		defer func() { _ = r.MultipartForm.RemoveAll() }()
	}
	file, _, err := r.FormFile("cover")
	if err != nil {
		writeError(w, http.StatusBadRequest, "missing cover form file")
		return
	}
	defer file.Close()

	data, err := io.ReadAll(io.LimitReader(file, 5<<20+1))
	if err != nil || len(data) == 0 || len(data) > 5<<20 {
		writeError(w, http.StatusBadRequest, "cover must be <= 5MB")
		return
	}

	mimeType := http.DetectContentType(data)
	switch mimeType {
	case "image/jpeg", "image/png", "image/gif":
	default:
		writeError(w, http.StatusBadRequest, fmt.Sprintf("unsupported image type: %s", mimeType))
		return
	}

	cleanData, ext, outMime, err := sanitizeAndResizeCover(data, mimeType)
	if err != nil {
		log.Printf("cover sanitize failed for item %s: %v", id, err)
		if strings.HasPrefix(err.Error(), "image dimensions out of bounds") {
			writeError(w, http.StatusBadRequest, err.Error())
		} else {
			writeError(w, http.StatusBadRequest, "invalid or unsupported cover image")
		}
		return
	}

	filename := id + ext
	if err := s.Blobs.Put(r.Context(), blob.KindCovers, filename, cleanData, outMime); err != nil {
		log.Printf("cover store put failed for item %s: %v", id, crypto.RedactSecrets(err.Error()))
		writeError(w, http.StatusInternalServerError, "failed to store cover image")
		return
	}
	if existing.CoverPath != "" && !strings.HasPrefix(existing.CoverPath, "shared:") {
		if base := filepath.Base(existing.CoverPath); isSafeBlobFilename(base) && base != filename {
			_ = s.Blobs.Delete(r.Context(), blob.KindCovers, base)
		}
	}
	if err := s.Store.SetItemCover(r.Context(), id, filename, ""); err != nil {
		writeStoreError(w, err)
		return
	}
	item, err := s.Store.GetItem(r.Context(), id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (s *Server) handleDeleteItemCover(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !isValidResourceID(id) {
		writeError(w, http.StatusBadRequest, "invalid item id")
		return
	}
	item, err := s.Store.GetItem(r.Context(), id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if item.CoverPath != "" && !strings.HasPrefix(item.CoverPath, "shared:") && s.Blobs != nil {
		if base := filepath.Base(item.CoverPath); isSafeBlobFilename(base) {
			_ = s.Blobs.Delete(r.Context(), blob.KindCovers, base)
		}
	}
	if err := s.Store.ClearItemCover(r.Context(), id); err != nil {
		writeStoreError(w, err)
		return
	}
	updated, err := s.Store.GetItem(r.Context(), id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleEnrichItem(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !isValidResourceID(id) {
		writeError(w, http.StatusBadRequest, "invalid item id")
		return
	}
	if s.Enrich == nil {
		writeError(w, http.StatusServiceUnavailable, "enrichment disabled")
		return
	}
	var body struct {
		CoverSourceURL string `json:"cover_source_url"`
	}
	if r.Body != nil {
		if err := decodeJSON(r, &body); err != nil && err != io.EOF {
			writeError(w, http.StatusBadRequest, "invalid JSON payload")
			return
		}
	}
	if src := strings.TrimSpace(body.CoverSourceURL); src != "" {
		if err := validateCoverSourceURL(src); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		cp, err := s.Enrich.DownloadAndCacheCover(r.Context(), id, src)
		if err != nil {
			log.Printf("enrich cover download failed for item %s: %v", id, crypto.RedactSecrets(err.Error()))
			writeError(w, http.StatusBadRequest, "failed to download selected cover")
			return
		}
		if err := s.Store.SetItemCover(r.Context(), id, cp, src); err != nil {
			writeStoreError(w, err)
			return
		}
		updated, err := s.Store.GetItem(r.Context(), id)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
		return
	}
	if err := s.Enrich.EnrichItem(r.Context(), id); err != nil {
		writeStoreError(w, err)
		return
	}
	item, err := s.Store.GetItem(r.Context(), id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (s *Server) handleLoanItem(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !isValidResourceID(id) {
		writeError(w, http.StatusBadRequest, "invalid item id")
		return
	}
	var body struct {
		LoanedTo  string `json:"loaned_to"`
		LoanDueAt string `json:"loan_due_at"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if len(body.LoanedTo) > maxLoanedToLen || len(body.LoanDueAt) > maxItemShortFieldLen {
		writeError(w, http.StatusBadRequest, "loan field exceeds max length")
		return
	}
	item, err := s.Store.LoanItem(r.Context(), id, body.LoanedTo, body.LoanDueAt)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (s *Server) handleReturnItem(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !isValidResourceID(id) {
		writeError(w, http.StatusBadRequest, "invalid item id")
		return
	}
	item, err := s.Store.ReturnItem(r.Context(), id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (s *Server) handleListSeries(w http.ResponseWriter, r *http.Request) {
	list, err := s.Store.ListSeries(r.Context())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"series": list})
}

func (s *Server) handleGetSeries(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !isValidResourceID(id) {
		writeError(w, http.StatusBadRequest, "invalid series id")
		return
	}
	sr, err := s.Store.GetSeries(r.Context(), id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sr)
}

func (s *Server) handleUpdateSeries(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !isValidResourceID(id) {
		writeError(w, http.StatusBadRequest, "invalid series id")
		return
	}
	var body struct {
		ItemType      string `json:"item_type"`
		Publisher     string `json:"publisher"`
		ExpectedTotal *int   `json:"expected_total"`
		Notes         string `json:"notes"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if len(body.ItemType) > maxItemShortFieldLen || len(body.Publisher) > 300 || len(body.Notes) > maxItemLongTextLen {
		writeError(w, http.StatusBadRequest, "series field exceeds max length")
		return
	}
	if body.ExpectedTotal != nil && (*body.ExpectedTotal < 0 || *body.ExpectedTotal > maxExpectedTotal) {
		writeError(w, http.StatusBadRequest, "expected_total out of bounds")
		return
	}
	sr, err := s.Store.UpdateSeries(r.Context(), id, body.ItemType, body.Publisher, body.ExpectedTotal, body.Notes)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sr)
}

func (s *Server) handleWishlistMissing(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !isValidResourceID(id) {
		writeError(w, http.StatusBadRequest, "invalid series id")
		return
	}
	sr, err := s.Store.GetSeries(r.Context(), id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	var body struct {
		Volume int    `json:"volume"`
		Title  string `json:"title"`
	}
	if err := decodeJSON(r, &body); err != nil || body.Volume <= 0 || body.Volume > maxWishlistVolume {
		writeError(w, http.StatusBadRequest, "positive volume number is required")
		return
	}
	if len(body.Title) > maxItemTitleLen {
		writeError(w, http.StatusBadRequest, "title exceeds max length")
		return
	}
	title := strings.TrimSpace(body.Title)
	if title == "" {
		title = fmt.Sprintf("%s #%d", sr.Name, body.Volume)
	}
	item, err := s.Store.CreateItem(r.Context(), db.ItemInput{
		Title:         title,
		SeriesName:    sr.Name,
		VolumeNumber:  strconv.Itoa(body.Volume),
		ItemType:      sr.ItemType,
		Publisher:     sr.Publisher,
		ReadingStatus: "wishlist",
		EnrichStatus:  "pending",
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if s.Enrich != nil {
		s.Enrich.Enqueue(r.Context(), item.ID)
	}
	writeJSON(w, http.StatusCreated, item)
}

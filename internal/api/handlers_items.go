package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"log"
	"math"
	"mime"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jpaquay/shelfbox/internal/blob"
	"github.com/jpaquay/shelfbox/internal/crypto"
	"github.com/jpaquay/shelfbox/internal/db"
	xdraw "golang.org/x/image/draw"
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
	if id == "" || len(id) > maxResourceIDLen || id == "." || id == ".." || strings.Contains(id, "..") || !utf8.ValidString(id) {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if c <= 0x20 || c == 0x7f || c == '/' || c == '\\' || c == '?' || c == '#' || c == '@' || c == '%' {
			return false
		}
	}
	return true
}

func isSafeBlobFilename(name string) bool {
	if name == "" || name == "." || name == ".." || len(name) > maxResourceIDLen+16 || !utf8.ValidString(name) {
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

func safeServeImageContentType(ct string) string {
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return "application/octet-stream"
	}
	switch strings.ToLower(mediaType) {
	case "image/jpeg", "image/png", "image/gif", "image/webp", "image/bmp", "image/avif":
		return strings.ToLower(mediaType)
	default:
		return "application/octet-stream"
	}
}

func isCleanCoverHost(host, port string) bool {
	if strings.ContainsAny(host, `\%`) || strings.HasSuffix(host, ":") {
		return false
	}
	for _, r := range host {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return false
		}
	}
	if port != "" {
		p, err := strconv.Atoi(port)
		if err != nil || p < 1 || p > 65535 || strconv.Itoa(p) != port {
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
	if len(raw) > maxItemURLLen || !utf8.ValidString(raw) {
		return fmt.Errorf("invalid cover_source_url")
	}
	for _, r := range raw {
		if unicode.IsControl(r) {
			return fmt.Errorf("invalid cover_source_url")
		}
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Hostname() == "" || u.User != nil || u.Opaque != "" || !isCleanCoverHost(u.Host, u.Port()) {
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
	if err := validateImportItemScalars(in); err != nil {
		return err
	}
	for _, f := range []string{in.EnrichStatus, in.LoanedTo, in.LoanDueAt, in.ScanCandidateID, in.CoverSourceURL} {
		if hasInvalidUTF8OrNUL(f) {
			return fmt.Errorf("invalid text encoding or NUL byte")
		}
	}
	if loc := strings.TrimSpace(in.LocationID); loc != "" && !isValidResourceID(loc) {
		return fmt.Errorf("invalid location_id")
	}
	if candID := strings.TrimSpace(in.ScanCandidateID); candID != "" && !isValidResourceID(candID) {
		return fmt.Errorf("invalid scan_candidate_id")
	}
	for _, lid := range in.LabelIDs {
		if hasInvalidUTF8OrNUL(lid) {
			return fmt.Errorf("invalid text encoding or NUL byte")
		}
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
	xdraw.ApproxBiLinear.Scale(dst, dst.Bounds(), src, b, xdraw.Over, nil)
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
		LocationID:    strings.TrimSpace(locationID),
		LabelID:       strings.TrimSpace(labelID),
		ItemType:      strings.ToLower(strings.TrimSpace(itemType)),
		ReadingStatus: strings.ToLower(strings.TrimSpace(readingStatus)),
		CoverStatus:   strings.ToLower(strings.TrimSpace(coverStatus)),
		SeriesID:      strings.TrimSpace(seriesID),
		Sort:          strings.ToLower(strings.TrimSpace(sortParam)),
	}
	if v := strings.ToLower(strings.TrimSpace(q.Get("loaned"))); v == "true" || v == "1" {
		b := true
		filter.Loaned = &b
	} else if v == "false" || v == "0" {
		b := false
		filter.Loaned = &b
	}
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		if v, err := strconv.Atoi(rawLimit); err == nil && v > 0 {
			if v > db.MaxListItemsLimit {
				v = db.MaxListItemsLimit
			}
			filter.Limit = v
		} else if errors.Is(err, strconv.ErrRange) && !strings.HasPrefix(rawLimit, "-") {
			filter.Limit = db.MaxListItemsLimit
		}
	}
	if rawOffset := strings.TrimSpace(q.Get("offset")); rawOffset != "" {
		if v, err := strconv.Atoi(rawOffset); err == nil && v >= 0 {
			filter.Offset = v
		} else if errors.Is(err, strconv.ErrRange) && !strings.HasPrefix(rawOffset, "-") {
			filter.Offset = math.MaxInt
		}
	}

	items, total, err := s.Store.ListItems(r.Context(), filter)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if items == nil {
		items = []db.Item{}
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
			if s.CoverFetchLimiter != nil && !s.CoverFetchLimiter.Allow("coverfetch:"+rateLimitKeyForRequest(r)) {
				s.Enrich.Enqueue(r.Context(), item.ID)
			} else if cp, err := s.Enrich.DownloadAndCacheCover(r.Context(), item.ID, item.CoverSourceURL); err == nil {
				if sErr := s.Store.SetItemCover(r.Context(), item.ID, cp, item.CoverSourceURL); sErr != nil {
					if s.Blobs != nil && cp != "" && !strings.HasPrefix(cp, "shared:") {
						if base := filepath.Base(cp); isSafeBlobFilename(base) {
							cleanupCtx, cancelCleanup := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
							_ = s.Blobs.Delete(cleanupCtx, blob.KindCovers, base)
							cancelCleanup()
						}
					}
					s.Enrich.Enqueue(r.Context(), item.ID)
				} else {
					if refreshed, err := s.Store.GetItem(r.Context(), item.ID); err == nil {
						item = refreshed
					}
					if item.Summary == "" {
						s.Enrich.Enqueue(r.Context(), item.ID)
					}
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
			cleanupCtx, cancelCleanup := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
			_ = s.Blobs.Delete(cleanupCtx, blob.KindCovers, base)
			cancelCleanup()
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
			w.Header().Set("Content-Type", safeServeImageContentType(meta.ContentType))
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
		w.Header().Set("Content-Type", safeServeImageContentType(ct))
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
		w.Header().Set("Content-Type", safeServeImageContentType(ct))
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
	w.Header().Set("Content-Type", safeServeImageContentType(ct))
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

	if r.Body == nil {
		writeError(w, http.StatusBadRequest, "invalid cover upload")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 6<<20)
	if err := r.ParseMultipartForm(4 << 20); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "cover upload exceeds 6MB limit")
			return
		}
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

	if err := r.Context().Err(); err != nil {
		writeCodeError(w, http.StatusServiceUnavailable, "REQUEST_CANCELED", "cover upload canceled")
		return
	}
	filename := id + ext
	if err := s.Blobs.Put(r.Context(), blob.KindCovers, filename, cleanData, outMime); err != nil {
		log.Printf("cover store put failed for item %s: %v", id, crypto.RedactSecrets(err.Error()))
		writeError(w, http.StatusInternalServerError, "failed to store cover image")
		return
	}
	oldBase := ""
	if existing.CoverPath != "" && !strings.HasPrefix(existing.CoverPath, "shared:") {
		if base := filepath.Base(existing.CoverPath); isSafeBlobFilename(base) {
			oldBase = base
		}
	}
	if err := s.Store.SetItemCover(r.Context(), id, filename, ""); err != nil {
		if oldBase != filename {
			cleanupCtx, cancelCleanup := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
			_ = s.Blobs.Delete(cleanupCtx, blob.KindCovers, filename)
			cancelCleanup()
		}
		writeStoreError(w, err)
		return
	}
	if oldBase != "" && oldBase != filename {
		cleanupCtx, cancelCleanup := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
		_ = s.Blobs.Delete(cleanupCtx, blob.KindCovers, oldBase)
		cancelCleanup()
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
	if err := s.Store.ClearItemCover(r.Context(), id); err != nil {
		writeStoreError(w, err)
		return
	}
	if item.CoverPath != "" && !strings.HasPrefix(item.CoverPath, "shared:") && s.Blobs != nil {
		if base := filepath.Base(item.CoverPath); isSafeBlobFilename(base) {
			cleanupCtx, cancelCleanup := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
			_ = s.Blobs.Delete(cleanupCtx, blob.KindCovers, base)
			cancelCleanup()
		}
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
	if s.CoverFetchLimiter != nil && !s.CoverFetchLimiter.Allow("coverfetch:"+rateLimitKeyForRequest(r)) {
		writeCodeError(w, http.StatusTooManyRequests, "RATE_LIMITED", "Too many enrichment requests. Please wait before trying again.")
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
		existing, err := s.Store.GetItem(r.Context(), id)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		cp, err := s.Enrich.DownloadAndCacheCover(r.Context(), id, src)
		if err != nil {
			log.Printf("enrich cover download failed for item %s: %v", id, crypto.RedactSecrets(err.Error()))
			writeError(w, http.StatusBadRequest, "failed to download selected cover")
			return
		}
		oldBase := ""
		if existing.CoverPath != "" && !strings.HasPrefix(existing.CoverPath, "shared:") {
			if base := filepath.Base(existing.CoverPath); isSafeBlobFilename(base) {
				oldBase = base
			}
		}
		newBase := ""
		if cp != "" && !strings.HasPrefix(cp, "shared:") {
			if base := filepath.Base(cp); isSafeBlobFilename(base) {
				newBase = base
			}
		}
		if err := s.Store.SetItemCover(r.Context(), id, cp, src); err != nil {
			if s.Blobs != nil && newBase != "" && oldBase != newBase {
				cleanupCtx, cancelCleanup := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
				_ = s.Blobs.Delete(cleanupCtx, blob.KindCovers, newBase)
				cancelCleanup()
			}
			writeStoreError(w, err)
			return
		}
		if s.Blobs != nil && oldBase != "" && oldBase != newBase {
			cleanupCtx, cancelCleanup := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
			_ = s.Blobs.Delete(cleanupCtx, blob.KindCovers, oldBase)
			cancelCleanup()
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
	if hasInvalidUTF8OrNUL(body.LoanedTo) || hasInvalidUTF8OrNUL(body.LoanDueAt) {
		writeError(w, http.StatusBadRequest, "invalid text encoding or NUL byte")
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
	if hasInvalidUTF8OrNUL(body.ItemType) || hasInvalidUTF8OrNUL(body.Publisher) || hasInvalidUTF8OrNUL(body.Notes) {
		writeError(w, http.StatusBadRequest, "invalid text encoding or NUL byte")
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
	if hasInvalidUTF8OrNUL(body.Title) {
		writeError(w, http.StatusBadRequest, "invalid text encoding or NUL byte")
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
		if s.CoverFetchLimiter == nil || s.CoverFetchLimiter.Allow("coverfetch:"+rateLimitKeyForRequest(r)) {
			s.Enrich.Enqueue(r.Context(), item.ID)
		}
	}
	writeJSON(w, http.StatusCreated, item)
}

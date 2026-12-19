package api

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/jpaquay/shelfbox/internal/blob"
	"github.com/jpaquay/shelfbox/internal/db"
)

func (s *Server) handleListItems(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	filter := db.ItemFilter{
		Query:         q.Get("q"),
		LocationID:    q.Get("location_id"),
		LabelID:       q.Get("label_id"),
		ItemType:      q.Get("item_type"),
		ReadingStatus: q.Get("reading_status"),
		CoverStatus:   q.Get("cover_status"),
		SeriesID:      q.Get("series_id"),
		Sort:          q.Get("sort"),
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
	item, err := s.Store.GetItem(r.Context(), id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (s *Server) handleUpdateItem(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var in db.ItemInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON payload")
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
		_ = s.Blobs.Delete(r.Context(), blob.KindCovers, filepath.Base(item.CoverPath))
	}
	writeJSON(w, http.StatusOK, map[string]string{"deleted": id})
}

func (s *Server) handleGetItemCover(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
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
		hash := strings.TrimSuffix(name, filepath.Ext(name))
		etag := fmt.Sprintf("\"%s\"", hash)
		cacheControl := "public, max-age=31536000, immutable"
		if inm := strings.TrimSpace(r.Header.Get("If-None-Match")); inm != "" && (inm == etag || inm == hash || inm == "W/"+etag) {
			w.Header().Set("ETag", etag)
			w.Header().Set("Cache-Control", cacheControl)
			w.WriteHeader(http.StatusNotModified)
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
	data, ct, err := s.Blobs.Get(r.Context(), blob.KindCovers, filepath.Base(item.CoverPath))
	if err != nil {
		writeError(w, http.StatusNotFound, "cover file missing")
		return
	}
	sum := sha256.Sum256(data)
	hash := hex.EncodeToString(sum[:])
	etag := fmt.Sprintf("\"%s\"", hash)
	cacheControl := "private, no-cache"
	if inm := strings.TrimSpace(r.Header.Get("If-None-Match")); inm != "" && (inm == etag || inm == hash || inm == "W/"+etag) {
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
	existing, err := s.Store.GetItem(r.Context(), id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if s.Blobs == nil {
		writeError(w, http.StatusServiceUnavailable, "blob store unavailable")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 10<<20)
	if err := r.ParseMultipartForm(10 << 20); err != nil {
		writeError(w, http.StatusBadRequest, "invalid cover upload")
		return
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
	ext := ""
	switch mimeType {
	case "image/jpeg":
		ext = ".jpg"
	case "image/png":
		ext = ".png"
	case "image/webp":
		ext = ".webp"
	case "image/gif":
		ext = ".gif"
	default:
		writeError(w, http.StatusBadRequest, fmt.Sprintf("unsupported image type: %s", mimeType))
		return
	}

	filename := id + ext
	if err := s.Blobs.Put(r.Context(), blob.KindCovers, filename, data, mimeType); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if existing.CoverPath != "" && !strings.HasPrefix(existing.CoverPath, "shared:") && filepath.Base(existing.CoverPath) != filename {
		_ = s.Blobs.Delete(r.Context(), blob.KindCovers, filepath.Base(existing.CoverPath))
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
	item, err := s.Store.GetItem(r.Context(), id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if item.CoverPath != "" && !strings.HasPrefix(item.CoverPath, "shared:") && s.Blobs != nil {
		_ = s.Blobs.Delete(r.Context(), blob.KindCovers, filepath.Base(item.CoverPath))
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
	if s.Enrich == nil {
		writeError(w, http.StatusServiceUnavailable, "enrichment disabled")
		return
	}
	var body struct {
		CoverSourceURL string `json:"cover_source_url"`
	}
	if r.Body != nil {
		_ = decodeJSON(r, &body)
	}
	if src := strings.TrimSpace(body.CoverSourceURL); src != "" {
		cp, err := s.Enrich.DownloadAndCacheCover(r.Context(), id, src)
		if err != nil {
			writeError(w, http.StatusBadRequest, "failed to download selected cover: "+err.Error())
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
	var body struct {
		LoanedTo  string `json:"loaned_to"`
		LoanDueAt string `json:"loan_due_at"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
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
	sr, err := s.Store.GetSeries(r.Context(), id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sr)
}

func (s *Server) handleUpdateSeries(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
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
	sr, err := s.Store.UpdateSeries(r.Context(), id, body.ItemType, body.Publisher, body.ExpectedTotal, body.Notes)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sr)
}

func (s *Server) handleWishlistMissing(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sr, err := s.Store.GetSeries(r.Context(), id)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	var body struct {
		Volume int    `json:"volume"`
		Title  string `json:"title"`
	}
	if err := decodeJSON(r, &body); err != nil || body.Volume <= 0 {
		writeError(w, http.StatusBadRequest, "positive volume number is required")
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

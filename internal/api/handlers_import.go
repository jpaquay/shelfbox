package api

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jpaquay/shelfbox/internal/db"
)

const (
	maxBulkImportBodyBytes      = 512 << 10 // 512 KiB
	maxCSVParseErrors           = 50
	maxCSVColumns               = 64
	maxCSVEmptyLines            = 2000
	maxConcurrentImportsPerUser = 1
	bulkImportStoreTimeout      = 30 * time.Second
)

type importConcurrencyTracker struct {
	mu     sync.Mutex
	byUser map[string]int
}

func (tr *importConcurrencyTracker) acquire(key string) (release func(), ok bool) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.byUser == nil {
		tr.byUser = make(map[string]int)
	}
	if tr.byUser[key] >= maxConcurrentImportsPerUser {
		return nil, false
	}
	tr.byUser[key]++
	var once sync.Once
	return func() {
		once.Do(func() {
			tr.mu.Lock()
			if n := tr.byUser[key]; n <= 1 {
				delete(tr.byUser, key)
			} else {
				tr.byUser[key] = n - 1
			}
			tr.mu.Unlock()
		})
	}, true
}

func hasInvalidUTF8OrNUL(s string) bool {
	return strings.IndexByte(s, 0) >= 0 || !utf8.ValidString(s)
}

func validateImportItemScalars(in *db.ItemInput) error {
	if in.PublishedYear != nil && (*in.PublishedYear < 0 || *in.PublishedYear > 9999) {
		return errors.New("invalid published_year")
	}
	if in.PageCount != nil && (*in.PageCount < 0 || *in.PageCount > 100000) {
		return errors.New("invalid page_count")
	}
	if in.Rating < 0 || in.Rating > 5 {
		return errors.New("invalid rating")
	}
	fields := []string{
		in.Title, in.Subtitle, in.ItemType, in.SeriesName, in.VolumeNumber,
		in.Authors, in.Illustrators, in.Publisher, in.ISBN10, in.ISBN13,
		in.Language, in.Summary, in.Notes, in.LocationID, in.ReadingStatus,
	}
	for _, f := range fields {
		if hasInvalidUTF8OrNUL(f) {
			return errors.New("invalid text encoding or NUL byte")
		}
	}
	return nil
}

type bulkImportEntry struct {
	ISBN          string `json:"isbn"`
	ISBN10        string `json:"isbn10"`
	ISBN13        string `json:"isbn13"`
	Title         string `json:"title"`
	Subtitle      string `json:"subtitle"`
	ItemType      string `json:"item_type"`
	SeriesName    string `json:"series_name"`
	VolumeNumber  string `json:"volume_number"`
	Authors       string `json:"authors"`
	Illustrators  string `json:"illustrators"`
	Publisher     string `json:"publisher"`
	PublishedYear *int   `json:"published_year"`
	Language      string `json:"language"`
	PageCount     *int   `json:"page_count"`
	Summary       string `json:"summary"`
	Notes         string `json:"notes"`
	LocationID    string `json:"location_id"`
	ReadingStatus string `json:"reading_status"`
	Rating        int    `json:"rating"`
}

type bulkImportDefaults struct {
	LocationID    string
	ReadingStatus string
	ItemType      string
}

type bulkImportRequest struct {
	CSV                  string            `json:"csv"`
	Items                []bulkImportEntry `json:"items"`
	ISBNs                []string          `json:"isbns"`
	DefaultLocationID    string            `json:"default_location_id"`
	DefaultReadingStatus string            `json:"default_reading_status"`
	DefaultItemType      string            `json:"default_item_type"`
}

type parsedImportBatch struct {
	rows       []db.ImportItemRow
	invalid    []db.ImportRowResult
	totalCount int
}

var importHeaderAliases = map[string]string{
	"id":             "id",
	"isbn":           "isbn",
	"isbn10":         "isbn10",
	"isbn_10":        "isbn10",
	"isbn-10":        "isbn10",
	"isbn13":         "isbn13",
	"isbn_13":        "isbn13",
	"isbn-13":        "isbn13",
	"title":          "title",
	"subtitle":       "subtitle",
	"item_type":      "item_type",
	"type":           "item_type",
	"series_name":    "series_name",
	"series":         "series_name",
	"volume_number":  "volume_number",
	"volume":         "volume_number",
	"vol":            "volume_number",
	"authors":        "authors",
	"author":         "authors",
	"illustrators":   "illustrators",
	"illustrator":    "illustrators",
	"publisher":      "publisher",
	"published_year": "published_year",
	"year":           "published_year",
	"language":       "language",
	"lang":           "language",
	"page_count":     "page_count",
	"pages":          "page_count",
	"summary":        "summary",
	"notes":          "notes",
	"location_id":    "location_id",
	"location":       "location",
	"reading_status": "reading_status",
	"status":         "reading_status",
	"rating":         "rating",
}

func looksLikeISBNToken(raw string) bool {
	s := db.NormalizeISBN(raw)
	if s == "" {
		return false
	}
	digits := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			digits++
		case c == 'X' && i == len(s)-1:
			digits++
		default:
			return false
		}
	}
	return digits >= 7
}

func isCSVHeaderRow(rec []string) bool {
	matched := 0
	for _, cell := range rec {
		key := strings.ToLower(strings.TrimSpace(cell))
		if key == "" {
			continue
		}
		if looksLikeISBNToken(key) {
			return false
		}
		if _, ok := importHeaderAliases[key]; ok {
			matched++
		}
	}
	return matched > 0
}

func applyImportDefaults(in *db.ItemInput, defs bulkImportDefaults) {
	if strings.TrimSpace(in.LocationID) == "" && strings.TrimSpace(defs.LocationID) != "" {
		in.LocationID = strings.TrimSpace(defs.LocationID)
	}
	if strings.TrimSpace(in.ReadingStatus) == "" && strings.TrimSpace(defs.ReadingStatus) != "" {
		in.ReadingStatus = strings.TrimSpace(defs.ReadingStatus)
	}
	if strings.TrimSpace(in.ItemType) == "" && strings.TrimSpace(defs.ItemType) != "" {
		in.ItemType = strings.TrimSpace(defs.ItemType)
	}
}

func assignSingleISBN(in *db.ItemInput, raw string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return
	}
	norm := db.NormalizeISBN(raw)
	if len(norm) == 10 && strings.TrimSpace(in.ISBN10) == "" {
		in.ISBN10 = raw
		return
	}
	if strings.TrimSpace(in.ISBN13) == "" {
		in.ISBN13 = raw
		return
	}
	if strings.TrimSpace(in.ISBN10) == "" {
		in.ISBN10 = raw
	}
}

func parseImportCSV(raw string, defs bulkImportDefaults) parsedImportBatch {
	raw = strings.TrimPrefix(raw, "\xef\xbb\xbf")
	cr := csv.NewReader(strings.NewReader(raw))
	cr.FieldsPerRecord = -1
	cr.TrimLeadingSpace = true

	var batch parsedImportBatch
	var headers []string
	decidedHeader := false
	parseErrs := 0
	emptyLines := 0

	for {
		rec, err := cr.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			var pe *csv.ParseError
			line := 0
			if errors.As(err, &pe) {
				line = pe.StartLine
			}
			if line < 1 {
				line = batch.totalCount + 1
			}
			batch.totalCount++
			batch.invalid = append(batch.invalid, db.ImportRowResult{
				Line:   line,
				Status: db.ImportStatusInvalid,
				Reason: "malformed CSV row",
			})
			parseErrs++
			if parseErrs >= maxCSVParseErrors || batch.totalCount > db.MaxBulkImportRows {
				break
			}
			// Guard against csv.Reader repeating the same unrecoverable syntax error.
			if pe != nil && pe.Err == csv.ErrQuote {
				break
			}
			continue
		}

		if len(rec) > maxCSVColumns {
			line, _ := cr.FieldPos(0)
			if line < 1 {
				line = batch.totalCount + 1
			}
			batch.totalCount++
			if batch.totalCount > db.MaxBulkImportRows {
				return batch
			}
			batch.invalid = append(batch.invalid, db.ImportRowResult{
				Line:   line,
				Status: db.ImportStatusInvalid,
				Reason: "too many CSV columns",
			})
			if !decidedHeader {
				break
			}
			continue
		}

		// Skip blank lines while keeping accurate 1-indexed line numbers via FieldPos.
		allEmpty := true
		for _, c := range rec {
			if strings.TrimSpace(c) != "" {
				allEmpty = false
				break
			}
		}
		if allEmpty {
			emptyLines++
			if emptyLines > maxCSVEmptyLines {
				break
			}
			continue
		}

		line, _ := cr.FieldPos(0)
		if line < 1 {
			line = batch.totalCount + 1
		}

		if !decidedHeader {
			decidedHeader = true
			if isCSVHeaderRow(rec) {
				headers = make([]string, len(rec))
				for i, c := range rec {
					headers[i] = importHeaderAliases[strings.ToLower(strings.TrimSpace(c))]
				}
				continue
			}
		}

		batch.totalCount++
		if batch.totalCount > db.MaxBulkImportRows {
			return batch
		}

		var in db.ItemInput
		if len(headers) > 0 {
			var rowErr string
			for i, val := range rec {
				if i >= len(headers) {
					break
				}
				col := headers[i]
				v := strings.TrimSpace(val)
				if v == "" || col == "" || col == "id" || col == "location" {
					continue
				}
				switch col {
				case "isbn":
					assignSingleISBN(&in, v)
				case "isbn10":
					in.ISBN10 = v
				case "isbn13":
					in.ISBN13 = v
				case "title":
					in.Title = v
				case "subtitle":
					in.Subtitle = v
				case "item_type":
					in.ItemType = v
				case "series_name":
					in.SeriesName = v
				case "volume_number":
					in.VolumeNumber = v
				case "authors":
					in.Authors = v
				case "illustrators":
					in.Illustrators = v
				case "publisher":
					in.Publisher = v
				case "published_year":
					yr, convErr := strconv.Atoi(v)
					if convErr != nil || yr < 0 || yr > 9999 {
						rowErr = "invalid published_year"
					} else {
						in.PublishedYear = &yr
					}
				case "language":
					in.Language = v
				case "page_count":
					pg, convErr := strconv.Atoi(v)
					if convErr != nil || pg < 0 || pg > 100000 {
						rowErr = "invalid page_count"
					} else {
						in.PageCount = &pg
					}
				case "summary":
					in.Summary = v
				case "notes":
					in.Notes = v
				case "location_id":
					in.LocationID = v
				case "reading_status":
					in.ReadingStatus = v
				case "rating":
					rt, convErr := strconv.Atoi(v)
					if convErr != nil || rt < 0 || rt > 5 {
						rowErr = "invalid rating"
					} else {
						in.Rating = rt
					}
				}
			}
			if rowErr != "" {
				pref := db.NormalizeISBN(in.ISBN13)
				if pref == "" {
					pref = db.NormalizeISBN(in.ISBN10)
				}
				batch.invalid = append(batch.invalid, db.ImportRowResult{
					Line:   line,
					Status: db.ImportStatusInvalid,
					ISBN:   pref,
					Title:  in.Title,
					Reason: rowErr,
				})
				continue
			}
		} else {
			c0 := strings.TrimSpace(rec[0])
			if len(rec) == 1 {
				if looksLikeISBNToken(c0) {
					assignSingleISBN(&in, c0)
				} else {
					in.Title = c0
				}
			} else {
				c1 := strings.TrimSpace(rec[1])
				if looksLikeISBNToken(c0) {
					assignSingleISBN(&in, c0)
					in.Title = c1
				} else {
					in.Title = c0
					assignSingleISBN(&in, c1)
				}
				if len(rec) >= 3 {
					in.Authors = strings.TrimSpace(rec[2])
				}
				if len(rec) >= 4 {
					in.SeriesName = strings.TrimSpace(rec[3])
				}
				if len(rec) >= 5 {
					in.VolumeNumber = strings.TrimSpace(rec[4])
				}
			}
		}

		applyImportDefaults(&in, defs)
		if err := validateImportItemScalars(&in); err != nil {
			pref := db.NormalizeISBN(in.ISBN13)
			if pref == "" {
				pref = db.NormalizeISBN(in.ISBN10)
			}
			batch.invalid = append(batch.invalid, db.ImportRowResult{
				Line:   line,
				Status: db.ImportStatusInvalid,
				ISBN:   pref,
				Title:  in.Title,
				Reason: err.Error(),
			})
			continue
		}
		if err := validateItemInputBounds(&in); err != nil {
			pref := db.NormalizeISBN(in.ISBN13)
			if pref == "" {
				pref = db.NormalizeISBN(in.ISBN10)
			}
			batch.invalid = append(batch.invalid, db.ImportRowResult{
				Line:   line,
				Status: db.ImportStatusInvalid,
				ISBN:   pref,
				Title:  in.Title,
				Reason: err.Error(),
			})
			continue
		}
		batch.rows = append(batch.rows, db.ImportItemRow{Line: line, Input: in})
	}

	return batch
}

func parseImportEntries(entries []bulkImportEntry, defs bulkImportDefaults) parsedImportBatch {
	batch := parsedImportBatch{totalCount: len(entries)}
	if batch.totalCount > db.MaxBulkImportRows {
		return batch
	}
	for i, e := range entries {
		line := i + 1
		in := db.ItemInput{
			Title:         strings.TrimSpace(e.Title),
			Subtitle:      strings.TrimSpace(e.Subtitle),
			ItemType:      strings.TrimSpace(e.ItemType),
			SeriesName:    strings.TrimSpace(e.SeriesName),
			VolumeNumber:  strings.TrimSpace(e.VolumeNumber),
			Authors:       strings.TrimSpace(e.Authors),
			Illustrators:  strings.TrimSpace(e.Illustrators),
			Publisher:     strings.TrimSpace(e.Publisher),
			PublishedYear: e.PublishedYear,
			ISBN10:        strings.TrimSpace(e.ISBN10),
			ISBN13:        strings.TrimSpace(e.ISBN13),
			Language:      strings.TrimSpace(e.Language),
			PageCount:     e.PageCount,
			Summary:       strings.TrimSpace(e.Summary),
			Notes:         strings.TrimSpace(e.Notes),
			LocationID:    strings.TrimSpace(e.LocationID),
			ReadingStatus: strings.TrimSpace(e.ReadingStatus),
			Rating:        e.Rating,
		}
		if hasInvalidUTF8OrNUL(e.ISBN) {
			batch.invalid = append(batch.invalid, db.ImportRowResult{
				Line:   line,
				Status: db.ImportStatusInvalid,
				Title:  in.Title,
				Reason: "invalid text encoding or NUL byte",
			})
			continue
		}
		if strings.TrimSpace(e.ISBN) != "" {
			assignSingleISBN(&in, e.ISBN)
		}
		applyImportDefaults(&in, defs)
		if err := validateImportItemScalars(&in); err != nil {
			pref := db.NormalizeISBN(in.ISBN13)
			if pref == "" {
				pref = db.NormalizeISBN(in.ISBN10)
			}
			batch.invalid = append(batch.invalid, db.ImportRowResult{
				Line:   line,
				Status: db.ImportStatusInvalid,
				ISBN:   pref,
				Title:  in.Title,
				Reason: err.Error(),
			})
			continue
		}
		if err := validateItemInputBounds(&in); err != nil {
			pref := db.NormalizeISBN(in.ISBN13)
			if pref == "" {
				pref = db.NormalizeISBN(in.ISBN10)
			}
			batch.invalid = append(batch.invalid, db.ImportRowResult{
				Line:   line,
				Status: db.ImportStatusInvalid,
				ISBN:   pref,
				Title:  in.Title,
				Reason: err.Error(),
			})
			continue
		}
		batch.rows = append(batch.rows, db.ImportItemRow{Line: line, Input: in})
	}
	return batch
}

func (s *Server) handleBulkImportItems(w http.ResponseWriter, r *http.Request) {
	keyID := db.UserIDFromContext(r.Context())
	if keyID == "" || keyID == db.DefaultUserID {
		keyID = "ip:" + clientIPFromRequest(r)
	}
	if s.ImportLimiter != nil {
		if !s.ImportLimiter.Allow("import:" + keyID) {
			writeCodeError(w, http.StatusTooManyRequests, "RATE_LIMITED", "Too many bulk import requests. Please wait before trying again.")
			return
		}
	}

	if r.Body == nil {
		writeError(w, http.StatusBadRequest, "empty import payload")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBulkImportBodyBytes)
	rawBody, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "import payload exceeds 512KB limit")
			return
		}
		writeError(w, http.StatusBadRequest, "failed to read import payload")
		return
	}
	if len(bytes.TrimSpace(rawBody)) == 0 {
		writeError(w, http.StatusBadRequest, "empty import payload")
		return
	}

	var mediaType string
	if ct := strings.TrimSpace(r.Header.Get("Content-Type")); ct != "" {
		var mtErr error
		mediaType, _, mtErr = mime.ParseMediaType(ct)
		if mtErr != nil {
			writeError(w, http.StatusBadRequest, "invalid Content-Type header")
			return
		}
	}
	var batch parsedImportBatch

	switch mediaType {
	case "text/csv", "text/plain":
		batch = parseImportCSV(string(rawBody), bulkImportDefaults{})
	default:
		var req bulkImportRequest
		dec := json.NewDecoder(bytes.NewReader(rawBody))
		if err := dec.Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON import payload")
			return
		}
		var extra any
		if err := dec.Decode(&extra); err != io.EOF {
			writeError(w, http.StatusBadRequest, "unexpected trailing JSON data")
			return
		}
		defs := bulkImportDefaults{
			LocationID:    req.DefaultLocationID,
			ReadingStatus: req.DefaultReadingStatus,
			ItemType:      req.DefaultItemType,
		}
		if defs.LocationID != "" && !isValidResourceID(strings.TrimSpace(defs.LocationID)) {
			writeError(w, http.StatusBadRequest, "invalid default_location_id")
			return
		}
		if len(defs.ReadingStatus) > maxItemShortFieldLen || hasInvalidUTF8OrNUL(defs.ReadingStatus) {
			writeError(w, http.StatusBadRequest, "invalid default_reading_status")
			return
		}
		if len(defs.ItemType) > maxItemShortFieldLen || hasInvalidUTF8OrNUL(defs.ItemType) {
			writeError(w, http.StatusBadRequest, "invalid default_item_type")
			return
		}
		switch {
		case strings.TrimSpace(req.CSV) != "":
			batch = parseImportCSV(req.CSV, defs)
		case len(req.Items) > 0:
			batch = parseImportEntries(req.Items, defs)
		case len(req.ISBNs) > 0:
			if len(req.ISBNs) > db.MaxBulkImportRows {
				batch.totalCount = len(req.ISBNs)
				break
			}
			entries := make([]bulkImportEntry, len(req.ISBNs))
			for i, isbn := range req.ISBNs {
				entries[i] = bulkImportEntry{ISBN: isbn}
			}
			batch = parseImportEntries(entries, defs)
		default:
			writeError(w, http.StatusBadRequest, "no import rows provided")
			return
		}
	}

	if batch.totalCount == 0 {
		writeError(w, http.StatusBadRequest, "no import rows provided")
		return
	}
	if batch.totalCount > db.MaxBulkImportRows {
		writeError(w, http.StatusBadRequest, "import batch exceeds maximum of "+strconv.Itoa(db.MaxBulkImportRows)+" rows")
		return
	}

	if len(batch.rows) == 0 {
		merged := append([]db.ImportRowResult(nil), batch.invalid...)
		sort.SliceStable(merged, func(i, j int) bool {
			return merged[i].Line < merged[j].Line
		})
		writeJSON(w, http.StatusOK, db.BulkImportResult{
			Summary: db.BulkImportSummary{
				Total:   len(merged),
				Invalid: len(merged),
			},
			Results: merged,
		})
		return
	}

	if err := r.Context().Err(); err != nil {
		writeCodeError(w, http.StatusServiceUnavailable, "REQUEST_CANCELED", "Import request canceled before processing.")
		return
	}
	releaseUser, ok := s.importTracker.acquire(keyID)
	if !ok {
		writeCodeError(w, http.StatusTooManyRequests, "TOO_MANY_CONCURRENT_IMPORTS", "A bulk import is already in progress for your account. Please wait for it to finish.")
		return
	}
	defer releaseUser()

	if s.importSem != nil {
		wait := s.importSemWaitTimeout
		if wait <= 0 {
			wait = 2 * time.Second
		}
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case s.importSem <- struct{}{}:
			defer func() { <-s.importSem }()
		case <-r.Context().Done():
			writeCodeError(w, http.StatusServiceUnavailable, "REQUEST_CANCELED", "Import request canceled while waiting for capacity.")
			return
		case <-timer.C:
			w.Header().Set("Retry-After", "2")
			writeCodeError(w, http.StatusServiceUnavailable, "IMPORT_BUSY", "Bulk import service is busy. Please try again shortly.")
			return
		}
	}

	importCtx, cancelImport := context.WithTimeout(r.Context(), bulkImportStoreTimeout)
	defer cancelImport()
	storeRes, err := s.Store.BulkImportItems(importCtx, batch.rows)
	if err != nil {
		writeStoreError(w, err)
		return
	}

	merged := make([]db.ImportRowResult, 0, len(batch.invalid)+len(storeRes.Results))
	merged = append(merged, batch.invalid...)
	merged = append(merged, storeRes.Results...)
	sort.SliceStable(merged, func(i, j int) bool {
		return merged[i].Line < merged[j].Line
	})

	var summary db.BulkImportSummary
	for _, rr := range merged {
		summary.Total++
		switch rr.Status {
		case db.ImportStatusCreated:
			summary.Created++
		case db.ImportStatusDuplicateSkipped:
			summary.DuplicateSkipped++
		case db.ImportStatusInvalid:
			summary.Invalid++
		}
	}

	writeJSON(w, http.StatusOK, db.BulkImportResult{
		Summary: summary,
		Results: merged,
	})
}

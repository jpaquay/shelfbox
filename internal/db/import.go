package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"cloud.google.com/go/firestore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// MaxBulkImportRows caps the number of entries accepted in a single bulk import call.
const MaxBulkImportRows = 200

// ImportItemStatus describes the outcome for a single row in a bulk import batch.
type ImportItemStatus string

const (
	ImportStatusCreated          ImportItemStatus = "created"
	ImportStatusDuplicateSkipped ImportItemStatus = "duplicate_skipped"
	ImportStatusInvalid          ImportItemStatus = "invalid"
)

// ImportItemRow represents one parsed entry with its 1-indexed source line number.
type ImportItemRow struct {
	Line  int       `json:"line"`
	Input ItemInput `json:"input"`
}

// ImportRowResult reports the per-row outcome of a bulk import operation.
type ImportRowResult struct {
	Line   int              `json:"line"`
	Status ImportItemStatus `json:"status"`
	ISBN   string           `json:"isbn,omitempty"`
	Title  string           `json:"title,omitempty"`
	ItemID string           `json:"item_id,omitempty"`
	Reason string           `json:"reason,omitempty"`
}

// BulkImportSummary aggregates counts across all rows processed in a bulk import batch.
type BulkImportSummary struct {
	Total            int `json:"total"`
	Created          int `json:"created"`
	DuplicateSkipped int `json:"duplicate_skipped"`
	Invalid          int `json:"invalid"`
}

// BulkImportResult is the structured response returned by Store.BulkImportItems.
type BulkImportResult struct {
	Summary BulkImportSummary `json:"summary"`
	Results []ImportRowResult `json:"results"`
}

// NormalizeISBN trims whitespace, uppercases, and strips common ISBN hyphen/dash,
// whitespace, and invisible formatting separators.
func NormalizeISBN(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range strings.ToUpper(strings.TrimSpace(raw)) {
		switch r {
		case '-', ' ', '\t', '\r', '\n', '\v', '\f',
			'\u00a0', '\u00ad',
			'\u200b', '\u200c', '\u200d',
			'\u2010', '\u2011', '\u2012', '\u2013', '\u2014', '\u2015',
			'\u2212', '\ufeff':
			continue
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// ValidateISBN10 checks whether isbn is a syntactically and check-digit valid ISBN-10.
func ValidateISBN10(isbn string) bool {
	if len(isbn) != 10 {
		return false
	}
	sum := 0
	for i := 0; i < 10; i++ {
		c := isbn[i]
		var val int
		if c >= '0' && c <= '9' {
			val = int(c - '0')
		} else if i == 9 && c == 'X' {
			val = 10
		} else {
			return false
		}
		sum += (10 - i) * val
	}
	return sum%11 == 0
}

// ValidateISBN13 checks whether isbn is a syntactically and check-digit valid ISBN-13 (978/979 prefix).
func ValidateISBN13(isbn string) bool {
	if len(isbn) != 13 {
		return false
	}
	if !strings.HasPrefix(isbn, "978") && !strings.HasPrefix(isbn, "979") {
		return false
	}
	sum := 0
	for i := 0; i < 13; i++ {
		c := isbn[i]
		if c < '0' || c > '9' {
			return false
		}
		d := int(c - '0')
		if i%2 == 0 {
			sum += d
		} else {
			sum += 3 * d
		}
	}
	return sum%10 == 0
}

// ISBN10ToISBN13 converts a valid ISBN-10 to its canonical 978-prefixed ISBN-13 equivalent.
// Returns "" if isbn10 is invalid.
func ISBN10ToISBN13(isbn10 string) string {
	norm := NormalizeISBN(isbn10)
	if !ValidateISBN10(norm) {
		return ""
	}
	prefix := "978" + norm[:9]
	sum := 0
	for i := 0; i < 12; i++ {
		d := int(prefix[i] - '0')
		if i%2 == 0 {
			sum += d
		} else {
			sum += 3 * d
		}
	}
	check := (10 - (sum % 10)) % 10
	return prefix + string(rune('0'+check))
}

// NormalizeAndValidateISBNs normalizes an ISBN-10/ISBN-13 pair, validates check digits,
// swaps accidentally placed values, and derives ISBN-13 from valid ISBN-10 when missing.
func NormalizeAndValidateISBNs(raw10, raw13 string) (string, string, error) {
	n10 := NormalizeISBN(raw10)
	n13 := NormalizeISBN(raw13)

	n10, n13 = swapISBNFieldsIfReversed(n10, n13)

	if n10 != "" && !ValidateISBN10(n10) {
		return "", "", fmt.Errorf("invalid ISBN-10")
	}
	if n13 != "" && !ValidateISBN13(n13) {
		return "", "", fmt.Errorf("invalid ISBN-13")
	}
	if n10 != "" {
		derived := ISBN10ToISBN13(n10)
		if n13 == "" {
			n13 = derived
		} else if n13 != derived {
			return "", "", fmt.Errorf("isbn10 and isbn13 do not match")
		}
	}
	return n10, n13, nil
}

func preferredISBN(isbn10, isbn13 string) string {
	if isbn13 != "" {
		return isbn13
	}
	return isbn10
}

func isCleanImportHost(host, port string) bool {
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

func validateImportCoverURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if len(trimmed) > 2048 || !utf8.ValidString(trimmed) {
		return "", fmt.Errorf("invalid cover_source_url")
	}
	for _, r := range trimmed {
		if unicode.IsControl(r) {
			return "", fmt.Errorf("invalid cover_source_url")
		}
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Hostname() == "" || u.User != nil || u.Opaque != "" || !isCleanImportHost(u.Host, u.Port()) {
		return "", fmt.Errorf("invalid cover_source_url")
	}
	return trimmed, nil
}

func prepareImportItem(row ImportItemRow, fallbackLine int) (line int, in ItemInput, isbn10, isbn13 string, errMsg string) {
	line = row.Line
	if line < 1 {
		line = fallbackLine
	}
	in = row.Input
	isbn10, isbn13, err := NormalizeAndValidateISBNs(in.ISBN10, in.ISBN13)
	if err != nil {
		return line, in, NormalizeISBN(in.ISBN10), NormalizeISBN(in.ISBN13), err.Error()
	}
	title := truncateRunes(in.Title, maxItemTitleRunes)
	if title == "" {
		if pref := preferredISBN(isbn10, isbn13); pref != "" {
			title = "ISBN " + pref
		} else {
			return line, in, "", "", "isbn or title is required"
		}
	}
	coverURL, coverErr := validateImportCoverURL(in.CoverSourceURL)
	if coverErr != nil {
		return line, in, isbn10, isbn13, coverErr.Error()
	}
	in.Title = title
	in.Subtitle = truncateRunes(in.Subtitle, maxItemTitleRunes)
	in.SeriesName = truncateRunes(in.SeriesName, maxItemMetaRunes)
	in.VolumeNumber = truncateRunes(in.VolumeNumber, 64)
	in.Authors = truncateRunes(in.Authors, maxItemMetaRunes)
	in.Illustrators = truncateRunes(in.Illustrators, maxItemMetaRunes)
	in.Publisher = truncateRunes(in.Publisher, maxItemMetaRunes)
	in.ISBN10 = isbn10
	in.ISBN13 = isbn13
	in.Language = strings.ToLower(truncateRunes(in.Language, 16))
	in.Summary = truncateRunes(in.Summary, maxItemSummaryRunes)
	in.Notes = truncateRunes(in.Notes, maxItemNotesRunes)
	in.LocationID = strings.TrimSpace(in.LocationID)
	in.ItemType = normalizeItemType(in.ItemType)
	in.ReadingStatus = normalizeReadingStatus(in.ReadingStatus)
	if in.Rating < 0 {
		in.Rating = 0
	} else if in.Rating > 5 {
		in.Rating = 5
	}
	in.LoanedTo = truncateRunes(in.LoanedTo, maxItemMetaRunes)
	in.LoanedAt = truncateRunes(in.LoanedAt, 64)
	in.LoanDueAt = truncateRunes(in.LoanDueAt, 64)
	in.CoverSourceURL = coverURL
	in.EnrichStatus = truncateRunes(in.EnrichStatus, 32)
	if in.EnrichStatus == "" {
		in.EnrichStatus = "pending"
	}
	in.ScanCandidateID = truncateRunes(in.ScanCandidateID, 128)
	in.LabelIDs = dedupCleanLabelIDs(in.LabelIDs)
	return line, in, isbn10, isbn13, ""
}

func swapISBNFieldsIfReversed(n10, n13 string) (string, string) {
	switch {
	case len(n10) == 13 && n13 == "":
		return "", n10
	case len(n13) == 10 && n10 == "":
		return n13, ""
	case len(n10) == 13 && len(n13) == 10:
		return n13, n10
	default:
		return n10, n13
	}
}

func indexExistingISBNs(by13, by10 map[string]string, id, raw10, raw13 string) {
	n10, n13 := swapISBNFieldsIfReversed(NormalizeISBN(raw10), NormalizeISBN(raw13))
	if n13 != "" {
		if _, ok := by13[n13]; !ok {
			by13[n13] = id
		}
	}
	if n10 != "" {
		if _, ok := by10[n10]; !ok {
			by10[n10] = id
		}
		if derived := ISBN10ToISBN13(n10); derived != "" {
			if _, ok := by13[derived]; !ok {
				by13[derived] = id
			}
		}
	}
}

func findDuplicateISBN(by13, by10 map[string]string, isbn10, isbn13 string) (string, bool) {
	if isbn13 != "" {
		if id, ok := by13[isbn13]; ok {
			return id, true
		}
	}
	if isbn10 != "" {
		if id, ok := by10[isbn10]; ok {
			return id, true
		}
	}
	return "", false
}

func recordBulkResult(res *BulkImportResult, rr ImportRowResult) {
	res.Results = append(res.Results, rr)
	res.Summary.Total++
	switch rr.Status {
	case ImportStatusCreated:
		res.Summary.Created++
	case ImportStatusDuplicateSkipped:
		res.Summary.DuplicateSkipped++
	case ImportStatusInvalid:
		res.Summary.Invalid++
	}
}

func firestoreImportDocID(isbn10, isbn13 string) string {
	if isbn13 != "" {
		return "isbn-" + isbn13
	}
	if isbn10 != "" {
		return "isbn-" + isbn10
	}
	return newID()
}

func validateImportRefs(locID string, labelIDs []string, validLocs, validLabels map[string]bool) string {
	if locID != "" && !validLocs[locID] {
		return "invalid location_id"
	}
	for _, lid := range labelIDs {
		if !validLabels[lid] {
			return "invalid label_id"
		}
	}
	return ""
}

// BulkImportItems validates and inserts a bounded batch of items into SQLite,
// suppressing duplicate ISBNs (both existing records and earlier rows in the same batch).
// Rows referencing unknown location_id, label_id, or scan_candidate_id are marked invalid
// instead of aborting the entire batch on a foreign-key violation.
func (s *SQLiteStore) BulkImportItems(ctx context.Context, rows []ImportItemRow) (BulkImportResult, error) {
	if s == nil || s.db == nil {
		return BulkImportResult{}, fmt.Errorf("%w: sqlite store not initialized", ErrInvalid)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if len(rows) > MaxBulkImportRows {
		return BulkImportResult{}, fmt.Errorf("%w: import batch exceeds maximum of %d rows", ErrInvalid, MaxBulkImportRows)
	}
	res := BulkImportResult{
		Results: make([]ImportRowResult, 0, len(rows)),
	}
	if len(rows) == 0 {
		return res, nil
	}

	err := s.runImmediateTx(ctx, func(ctx context.Context, conn *sql.Conn) error {
		by13 := make(map[string]string)
		by10 := make(map[string]string)
		existingRows, err := conn.QueryContext(ctx, `SELECT id, isbn10, isbn13 FROM items WHERE isbn10 != '' OR isbn13 != ''`)
		if err != nil {
			return err
		}
		for existingRows.Next() {
			var id, i10, i13 string
			if err := existingRows.Scan(&id, &i10, &i13); err != nil {
				_ = existingRows.Close()
				return err
			}
			indexExistingISBNs(by13, by10, id, i10, i13)
		}
		if err := existingRows.Err(); err != nil {
			_ = existingRows.Close()
			return err
		}
		_ = existingRows.Close()

		validLocs := make(map[string]bool)
		locRows, err := conn.QueryContext(ctx, `SELECT id FROM locations`)
		if err != nil {
			return err
		}
		for locRows.Next() {
			var id string
			if err := locRows.Scan(&id); err != nil {
				_ = locRows.Close()
				return err
			}
			validLocs[id] = true
		}
		if err := locRows.Err(); err != nil {
			_ = locRows.Close()
			return err
		}
		_ = locRows.Close()

		validLabels := make(map[string]bool)
		lblRows, err := conn.QueryContext(ctx, `SELECT id FROM labels`)
		if err != nil {
			return err
		}
		for lblRows.Next() {
			var id string
			if err := lblRows.Scan(&id); err != nil {
				_ = lblRows.Close()
				return err
			}
			validLabels[id] = true
		}
		if err := lblRows.Err(); err != nil {
			_ = lblRows.Close()
			return err
		}
		_ = lblRows.Close()

		type cachedSeries struct {
			id        string
			publisher string
		}
		seriesByLower := make(map[string]cachedSeries)
		serRows, err := conn.QueryContext(ctx, `SELECT id, name, publisher FROM series`)
		if err != nil {
			return err
		}
		for serRows.Next() {
			var id, name, pub string
			if err := serRows.Scan(&id, &name, &pub); err != nil {
				_ = serRows.Close()
				return err
			}
			seriesByLower[strings.ToLower(strings.TrimSpace(name))] = cachedSeries{id: id, publisher: pub}
		}
		if err := serRows.Err(); err != nil {
			_ = serRows.Close()
			return err
		}
		_ = serRows.Close()

		now := nowRFC3339()
		for idx, row := range rows {
			if err := ctx.Err(); err != nil {
				return err
			}
			line, in, isbn10, isbn13, errMsg := prepareImportItem(row, idx+1)
			pref := preferredISBN(isbn10, isbn13)
			if errMsg != "" {
				recordBulkResult(&res, ImportRowResult{
					Line:   line,
					Status: ImportStatusInvalid,
					ISBN:   pref,
					Title:  truncateRunes(row.Input.Title, maxItemTitleRunes),
					Reason: errMsg,
				})
				continue
			}
			if refErr := validateImportRefs(in.LocationID, in.LabelIDs, validLocs, validLabels); refErr != "" {
				recordBulkResult(&res, ImportRowResult{
					Line:   line,
					Status: ImportStatusInvalid,
					ISBN:   pref,
					Title:  in.Title,
					Reason: refErr,
				})
				continue
			}
			if in.ScanCandidateID != "" {
				var found int
				if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM scan_candidates WHERE id = ?`, in.ScanCandidateID).Scan(&found); err != nil {
					return err
				}
				if found == 0 {
					recordBulkResult(&res, ImportRowResult{
						Line:   line,
						Status: ImportStatusInvalid,
						ISBN:   pref,
						Title:  in.Title,
						Reason: "invalid scan_candidate_id",
					})
					continue
				}
			}
			if dupID, dup := findDuplicateISBN(by13, by10, isbn10, isbn13); dup {
				recordBulkResult(&res, ImportRowResult{
					Line:   line,
					Status: ImportStatusDuplicateSkipped,
					ISBN:   pref,
					Title:  in.Title,
					ItemID: dupID,
					Reason: "duplicate ISBN",
				})
				continue
			}

			seriesID := ""
			if in.SeriesName != "" {
				lower := strings.ToLower(in.SeriesName)
				if existing, ok := seriesByLower[lower]; ok {
					seriesID = existing.id
					if in.Publisher != "" && existing.publisher == "" {
						if _, uErr := conn.ExecContext(ctx,
							`UPDATE series SET publisher = ?, updated_at = ? WHERE id = ?`,
							in.Publisher, now, seriesID,
						); uErr != nil {
							return uErr
						}
						existing.publisher = in.Publisher
						seriesByLower[lower] = existing
					}
				} else {
					seriesID = newID()
					if _, err := conn.ExecContext(ctx, `
						INSERT INTO series(id, name, item_type, publisher, created_at, updated_at)
						VALUES (?, ?, ?, ?, ?, ?)
					`, seriesID, in.SeriesName, in.ItemType, in.Publisher, now, now); err != nil {
						return err
					}
					seriesByLower[lower] = cachedSeries{id: seriesID, publisher: in.Publisher}
				}
			}

			id := newID()
			volSort := parseVolumeSort(in.VolumeNumber)
			var volSortVal any
			if volSort != nil {
				volSortVal = *volSort
			}

			_, err = conn.ExecContext(ctx, `
				INSERT INTO items(
					id, title, subtitle, item_type, series_id, series_name, volume_number, volume_num_sort,
					authors, illustrators, publisher, published_year, isbn10, isbn13, language, page_count,
					summary, notes, location_id, reading_status, rating, loaned_to, loaned_at, loan_due_at,
					cover_source_url, enrich_status, scan_candidate_id, created_at, updated_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			`,
				id,
				in.Title,
				in.Subtitle,
				in.ItemType,
				nullIfEmpty(seriesID),
				in.SeriesName,
				in.VolumeNumber,
				volSortVal,
				in.Authors,
				in.Illustrators,
				in.Publisher,
				in.PublishedYear,
				isbn10,
				isbn13,
				in.Language,
				in.PageCount,
				in.Summary,
				in.Notes,
				nullIfEmpty(in.LocationID),
				in.ReadingStatus,
				in.Rating,
				in.LoanedTo,
				in.LoanedAt,
				in.LoanDueAt,
				in.CoverSourceURL,
				in.EnrichStatus,
				nullIfEmpty(in.ScanCandidateID),
				now,
				now,
			)
			if err != nil {
				return err
			}
			if len(in.LabelIDs) > 0 {
				if err := s.setItemLabelsTx(ctx, conn, id, in.LabelIDs); err != nil {
					return err
				}
			}

			indexExistingISBNs(by13, by10, id, isbn10, isbn13)
			recordBulkResult(&res, ImportRowResult{
				Line:   line,
				Status: ImportStatusCreated,
				ISBN:   pref,
				Title:  in.Title,
				ItemID: id,
			})
		}
		return nil
	})
	if err != nil {
		return BulkImportResult{}, err
	}
	return res, nil
}

// BulkImportItems validates and inserts a bounded batch of items into Firestore,
// suppressing duplicate ISBNs against a fresh tenant item ISBN scan, earlier rows in the batch,
// and concurrent retries via deterministic document IDs ("isbn-<isbn>") with Create().
//
// Invariants / Tradeoffs:
//   - Rows without an ISBN receive random UUID document IDs and are NOT idempotent across retries
//     after a partial mid-batch RPC failure.
//   - UpdateItem does not rename existing "isbn-*" document IDs; callers editing an imported item's
//     ISBN should treat the document ID as an immutable import key.
func (s *FirestoreStore) BulkImportItems(ctx context.Context, rows []ImportItemRow) (BulkImportResult, error) {
	if len(rows) > MaxBulkImportRows {
		return BulkImportResult{}, fmt.Errorf("%w: import batch exceeds maximum of %d rows", ErrInvalid, MaxBulkImportRows)
	}
	uid := UserIDFromContext(ctx)
	if uid == "" {
		return BulkImportResult{}, ErrUnauthorized
	}
	if !isValidTenantUID(uid) {
		return BulkImportResult{}, ErrInvalid
	}
	if s == nil {
		return BulkImportResult{}, fmt.Errorf("%w: firestore store not initialized", ErrInvalid)
	}

	res := BulkImportResult{
		Results: make([]ImportRowResult, 0, len(rows)),
	}
	if len(rows) == 0 {
		return res, nil
	}

	var (
		by13          map[string]string
		by10          map[string]string
		validLocs     map[string]bool
		validLabels   map[string]bool
		seriesByLower map[string]string
		err           error
	)
	if s.client != nil && s.snapshotLoader == nil {
		// Bypass the 60s per-instance snapshot cache so multi-instance imports see fresh ISBNs,
		// locations, labels, and series.
		itemsCol, cErr := s.col(ctx, "items")
		if cErr != nil {
			return BulkImportResult{}, cErr
		}
		itemSnaps, gErr := itemsCol.Select("id", "isbn10", "isbn13").Documents(ctx).GetAll()
		if gErr != nil {
			return BulkImportResult{}, gErr
		}
		by13 = make(map[string]string, len(itemSnaps))
		by10 = make(map[string]string, len(itemSnaps))
		for _, ds := range itemSnaps {
			var partial struct {
				ID     string `firestore:"id"`
				ISBN10 string `firestore:"isbn10"`
				ISBN13 string `firestore:"isbn13"`
			}
			if dErr := ds.DataTo(&partial); dErr != nil {
				return BulkImportResult{}, dErr
			}
			if partial.ID == "" {
				partial.ID = ds.Ref.ID
			}
			indexExistingISBNs(by13, by10, partial.ID, partial.ISBN10, partial.ISBN13)
		}

		locs, lErr := s.loadLocations(ctx)
		if lErr != nil {
			return BulkImportResult{}, lErr
		}
		validLocs = make(map[string]bool, len(locs))
		for _, l := range locs {
			validLocs[l.ID] = true
		}

		labels, lbErr := s.loadLabels(ctx)
		if lbErr != nil {
			return BulkImportResult{}, lbErr
		}
		validLabels = make(map[string]bool, len(labels))
		for _, lb := range labels {
			validLabels[lb.ID] = true
		}

		serCol, sErr := s.col(ctx, "series")
		if sErr != nil {
			return BulkImportResult{}, sErr
		}
		serSnaps, ssErr := serCol.Select("id", "name", "name_lower").Documents(ctx).GetAll()
		if ssErr != nil {
			return BulkImportResult{}, ssErr
		}
		seriesByLower = make(map[string]string, len(serSnaps))
		for _, ds := range serSnaps {
			var sd struct {
				ID        string `firestore:"id"`
				Name      string `firestore:"name"`
				NameLower string `firestore:"name_lower"`
			}
			if dErr := ds.DataTo(&sd); dErr != nil {
				return BulkImportResult{}, dErr
			}
			sid := sd.ID
			if sid == "" {
				sid = ds.Ref.ID
			}
			key := strings.ToLower(strings.TrimSpace(sd.NameLower))
			if key == "" {
				key = strings.ToLower(strings.TrimSpace(sd.Name))
			}
			if key != "" {
				seriesByLower[key] = sid
			}
		}
	} else {
		snap, sErr := s.getUserSnapshot(ctx)
		if sErr != nil {
			return BulkImportResult{}, sErr
		}
		by13 = make(map[string]string, len(snap.items))
		by10 = make(map[string]string, len(snap.items))
		for _, d := range snap.items {
			indexExistingISBNs(by13, by10, d.ID, d.ISBN10, d.ISBN13)
		}
		validLocs = make(map[string]bool, len(snap.locations))
		for _, l := range snap.locations {
			validLocs[l.ID] = true
		}
		validLabels = make(map[string]bool, len(snap.labels))
		for _, lb := range snap.labels {
			validLabels[lb.ID] = true
		}
		seriesByLower = make(map[string]string, len(snap.series))
		for _, sr := range snap.series {
			key := strings.ToLower(strings.TrimSpace(sr.NameLower))
			if key == "" {
				key = strings.ToLower(strings.TrimSpace(sr.Name))
			}
			if key != "" {
				seriesByLower[key] = sr.ID
			}
		}
	}

	now := nowRFC3339()
	createdAny := false
	defer func() {
		if createdAny {
			s.invalidateUser(ctx)
		}
	}()

	type pendingWrite struct {
		resultIdx int
		line      int
		pref      string
		doc       fsItemDoc
	}
	var writes []pendingWrite

	for idx, row := range rows {
		if err := ctx.Err(); err != nil {
			return BulkImportResult{}, err
		}
		line, in, isbn10, isbn13, errMsg := prepareImportItem(row, idx+1)
		pref := preferredISBN(isbn10, isbn13)
		if errMsg != "" {
			recordBulkResult(&res, ImportRowResult{
				Line:   line,
				Status: ImportStatusInvalid,
				ISBN:   pref,
				Title:  truncateRunes(row.Input.Title, maxItemTitleRunes),
				Reason: errMsg,
			})
			continue
		}
		if refErr := validateImportRefs(in.LocationID, in.LabelIDs, validLocs, validLabels); refErr != "" {
			recordBulkResult(&res, ImportRowResult{
				Line:   line,
				Status: ImportStatusInvalid,
				ISBN:   pref,
				Title:  in.Title,
				Reason: refErr,
			})
			continue
		}
		if dupID, dup := findDuplicateISBN(by13, by10, isbn10, isbn13); dup {
			recordBulkResult(&res, ImportRowResult{
				Line:   line,
				Status: ImportStatusDuplicateSkipped,
				ISBN:   pref,
				Title:  in.Title,
				ItemID: dupID,
				Reason: "duplicate ISBN",
			})
			continue
		}

		id := firestoreImportDocID(isbn10, isbn13)
		seriesID := ""
		if s.bulkImportWriter == nil && in.SeriesName != "" {
			lower := strings.ToLower(in.SeriesName)
			if existingID, ok := seriesByLower[lower]; ok {
				seriesID = existingID
			} else {
				seriesID, err = s.ensureSeries(ctx, in.SeriesName, in.ItemType, in.Publisher)
				if err != nil {
					return BulkImportResult{}, err
				}
				seriesByLower[lower] = seriesID
				createdAny = true
			}
		}

		doc := fsItemDoc{
			ID:              id,
			Title:           in.Title,
			Subtitle:        in.Subtitle,
			ItemType:        in.ItemType,
			SeriesID:        seriesID,
			SeriesName:      in.SeriesName,
			VolumeNumber:    in.VolumeNumber,
			VolumeNumSort:   parseVolumeSort(in.VolumeNumber),
			Authors:         in.Authors,
			Illustrators:    in.Illustrators,
			Publisher:       in.Publisher,
			PublishedYear:   cloneIntPtr(in.PublishedYear),
			ISBN10:          isbn10,
			ISBN13:          isbn13,
			Language:        in.Language,
			PageCount:       cloneIntPtr(in.PageCount),
			Summary:         in.Summary,
			Notes:           in.Notes,
			LocationID:      in.LocationID,
			ReadingStatus:   in.ReadingStatus,
			Rating:          in.Rating,
			LoanedTo:        in.LoanedTo,
			LoanedAt:        in.LoanedAt,
			LoanDueAt:       in.LoanDueAt,
			CoverSourceURL:  in.CoverSourceURL,
			EnrichStatus:    in.EnrichStatus,
			ScanCandidateID: in.ScanCandidateID,
			LabelIDs:        in.LabelIDs,
			CreatedAt:       now,
			UpdatedAt:       now,
		}

		indexExistingISBNs(by13, by10, id, isbn10, isbn13)
		resIdx := len(res.Results)
		recordBulkResult(&res, ImportRowResult{
			Line:   line,
			Status: ImportStatusCreated,
			ISBN:   pref,
			Title:  in.Title,
			ItemID: id,
		})
		writes = append(writes, pendingWrite{
			resultIdx: resIdx,
			line:      line,
			pref:      pref,
			doc:       doc,
		})
	}

	if len(writes) == 0 {
		return res, nil
	}

	if s.bulkImportWriter != nil {
		for _, pw := range writes {
			if err := ctx.Err(); err != nil {
				return BulkImportResult{}, err
			}
			if err := s.bulkImportWriter(ctx, uid, pw.doc); err != nil {
				if errors.Is(err, ErrConflict) {
					res.Results[pw.resultIdx].Status = ImportStatusDuplicateSkipped
					res.Results[pw.resultIdx].Reason = "duplicate ISBN"
					res.Summary.Created--
					res.Summary.DuplicateSkipped++
					continue
				}
				return BulkImportResult{}, err
			}
			createdAny = true
		}
		return res, nil
	}

	itemsCol, err := s.col(ctx, "items")
	if err != nil {
		return BulkImportResult{}, err
	}
	bw := s.client.BulkWriter(ctx)
	jobs := make([]*firestore.BulkWriterJob, len(writes))
	for i, pw := range writes {
		job, jErr := bw.Create(itemsCol.Doc(pw.doc.ID), pw.doc)
		if jErr != nil {
			if i > 0 {
				createdAny = true
			}
			bw.End()
			return BulkImportResult{}, fmt.Errorf("enqueue bulk import item: %w", jErr)
		}
		jobs[i] = job
	}
	bw.End()

	var firstErr error
	for i, job := range jobs {
		if _, jErr := job.Results(); jErr != nil {
			if status.Code(jErr) == codes.AlreadyExists {
				res.Results[writes[i].resultIdx].Status = ImportStatusDuplicateSkipped
				res.Results[writes[i].resultIdx].Reason = "duplicate ISBN"
				res.Summary.Created--
				res.Summary.DuplicateSkipped++
				continue
			}
			if firstErr == nil {
				firstErr = jErr
			}
			continue
		}
		createdAny = true
	}
	if firstErr != nil {
		return BulkImportResult{}, firstErr
	}
	return res, nil
}

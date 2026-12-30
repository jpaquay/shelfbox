package db

import (
	"context"
	"errors"
	"fmt"
	"strings"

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
	in.Title = title
	in.ISBN10 = isbn10
	in.ISBN13 = isbn13
	in.ItemType = normalizeItemType(in.ItemType)
	in.ReadingStatus = normalizeReadingStatus(in.ReadingStatus)
	if in.Rating < 0 {
		in.Rating = 0
	} else if in.Rating > 5 {
		in.Rating = 5
	}
	if strings.TrimSpace(in.EnrichStatus) == "" {
		in.EnrichStatus = "pending"
	}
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

// BulkImportItems validates and inserts a bounded batch of items into SQLite,
// suppressing duplicate ISBNs (both existing records and earlier rows in the same batch).
func (s *SQLiteStore) BulkImportItems(ctx context.Context, rows []ImportItemRow) (BulkImportResult, error) {
	if len(rows) > MaxBulkImportRows {
		return BulkImportResult{}, fmt.Errorf("%w: import batch exceeds maximum of %d rows", ErrInvalid, MaxBulkImportRows)
	}
	res := BulkImportResult{
		Results: make([]ImportRowResult, 0, len(rows)),
	}
	if len(rows) == 0 {
		return res, nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return BulkImportResult{}, err
	}
	defer func() { _ = tx.Rollback() }()

	by13 := make(map[string]string)
	by10 := make(map[string]string)
	existingRows, err := tx.QueryContext(ctx, `SELECT id, isbn10, isbn13 FROM items WHERE isbn10 != '' OR isbn13 != ''`)
	if err != nil {
		return BulkImportResult{}, err
	}
	for existingRows.Next() {
		var id, i10, i13 string
		if err := existingRows.Scan(&id, &i10, &i13); err != nil {
			_ = existingRows.Close()
			return BulkImportResult{}, err
		}
		indexExistingISBNs(by13, by10, id, i10, i13)
	}
	if err := existingRows.Err(); err != nil {
		_ = existingRows.Close()
		return BulkImportResult{}, err
	}
	_ = existingRows.Close()

	now := nowRFC3339()
	createdAny := false
	for idx, row := range rows {
		line, in, isbn10, isbn13, errMsg := prepareImportItem(row, idx+1)
		pref := preferredISBN(isbn10, isbn13)
		if errMsg != "" {
			recordBulkResult(&res, ImportRowResult{
				Line:   line,
				Status: ImportStatusInvalid,
				ISBN:   pref,
				Title:  strings.TrimSpace(row.Input.Title),
				Reason: errMsg,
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

		seriesName := truncateRunes(in.SeriesName, maxItemMetaRunes)
		publisher := truncateRunes(in.Publisher, maxItemMetaRunes)
		seriesID, err := s.ensureSeriesTx(ctx, tx, seriesName, in.ItemType, publisher)
		if err != nil {
			return BulkImportResult{}, err
		}

		id := newID()
		volSort := parseVolumeSort(in.VolumeNumber)
		var volSortVal any
		if volSort != nil {
			volSortVal = *volSort
		}

		_, err = tx.ExecContext(ctx, `
			INSERT INTO items(
				id, title, subtitle, item_type, series_id, series_name, volume_number, volume_num_sort,
				authors, illustrators, publisher, published_year, isbn10, isbn13, language, page_count,
				summary, notes, location_id, reading_status, rating, loaned_to, loaned_at, loan_due_at,
				cover_source_url, enrich_status, scan_candidate_id, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
			id,
			in.Title,
			truncateRunes(in.Subtitle, maxItemTitleRunes),
			in.ItemType,
			nullIfEmpty(seriesID),
			seriesName,
			truncateRunes(in.VolumeNumber, 64),
			volSortVal,
			truncateRunes(in.Authors, maxItemMetaRunes),
			truncateRunes(in.Illustrators, maxItemMetaRunes),
			publisher,
			in.PublishedYear,
			isbn10,
			isbn13,
			strings.ToLower(truncateRunes(in.Language, 16)),
			in.PageCount,
			truncateRunes(in.Summary, maxItemSummaryRunes),
			truncateRunes(in.Notes, maxItemNotesRunes),
			nullIfEmpty(strings.TrimSpace(in.LocationID)),
			in.ReadingStatus,
			in.Rating,
			truncateRunes(in.LoanedTo, maxItemMetaRunes),
			strings.TrimSpace(in.LoanedAt),
			strings.TrimSpace(in.LoanDueAt),
			truncateRunes(in.CoverSourceURL, 2048),
			strings.TrimSpace(in.EnrichStatus),
			nullIfEmpty(in.ScanCandidateID),
			now,
			now,
		)
		if err != nil {
			return BulkImportResult{}, err
		}
		if len(in.LabelIDs) > 0 {
			if err := s.setItemLabelsTx(ctx, tx, id, in.LabelIDs); err != nil {
				return BulkImportResult{}, err
			}
		}

		indexExistingISBNs(by13, by10, id, isbn10, isbn13)
		createdAny = true
		recordBulkResult(&res, ImportRowResult{
			Line:   line,
			Status: ImportStatusCreated,
			ISBN:   pref,
			Title:  in.Title,
			ItemID: id,
		})
	}

	if createdAny {
		if err := tx.Commit(); err != nil {
			return BulkImportResult{}, err
		}
	}
	return res, nil
}

// BulkImportItems validates and inserts a bounded batch of items into Firestore,
// suppressing duplicate ISBNs against existing tenant items, earlier rows in the batch,
// and concurrent retries via deterministic document IDs with Create().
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

	res := BulkImportResult{
		Results: make([]ImportRowResult, 0, len(rows)),
	}
	if len(rows) == 0 {
		return res, nil
	}

	snap, err := s.getUserSnapshot(ctx)
	if err != nil {
		return BulkImportResult{}, err
	}

	by13 := make(map[string]string, len(snap.items))
	by10 := make(map[string]string, len(snap.items))
	for _, d := range snap.items {
		indexExistingISBNs(by13, by10, d.ID, d.ISBN10, d.ISBN13)
	}

	now := nowRFC3339()
	createdAny := false
	defer func() {
		if createdAny {
			s.invalidateUser(ctx)
		}
	}()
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
				Title:  strings.TrimSpace(row.Input.Title),
				Reason: errMsg,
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
		if s.bulkImportWriter == nil {
			seriesID, err = s.ensureSeries(ctx, in.SeriesName, in.ItemType, in.Publisher)
			if err != nil {
				return BulkImportResult{}, err
			}
		}

		doc := fsItemDoc{
			ID:              id,
			Title:           in.Title,
			Subtitle:        truncateRunes(in.Subtitle, maxItemTitleRunes),
			ItemType:        in.ItemType,
			SeriesID:        seriesID,
			SeriesName:      truncateRunes(in.SeriesName, maxItemMetaRunes),
			VolumeNumber:    truncateRunes(in.VolumeNumber, 64),
			VolumeNumSort:   parseVolumeSort(in.VolumeNumber),
			Authors:         truncateRunes(in.Authors, maxItemMetaRunes),
			Illustrators:    truncateRunes(in.Illustrators, maxItemMetaRunes),
			Publisher:       truncateRunes(in.Publisher, maxItemMetaRunes),
			PublishedYear:   in.PublishedYear,
			ISBN10:          isbn10,
			ISBN13:          isbn13,
			Language:        strings.ToLower(truncateRunes(in.Language, 16)),
			PageCount:       in.PageCount,
			Summary:         truncateRunes(in.Summary, maxItemSummaryRunes),
			Notes:           truncateRunes(in.Notes, maxItemNotesRunes),
			LocationID:      strings.TrimSpace(in.LocationID),
			ReadingStatus:   in.ReadingStatus,
			Rating:          in.Rating,
			LoanedTo:        truncateRunes(in.LoanedTo, maxItemMetaRunes),
			LoanedAt:        strings.TrimSpace(in.LoanedAt),
			LoanDueAt:       strings.TrimSpace(in.LoanDueAt),
			CoverSourceURL:  truncateRunes(in.CoverSourceURL, 2048),
			EnrichStatus:    strings.TrimSpace(in.EnrichStatus),
			ScanCandidateID: strings.TrimSpace(in.ScanCandidateID),
			LabelIDs:        dedupCleanLabelIDs(in.LabelIDs),
			CreatedAt:       now,
			UpdatedAt:       now,
		}

		if s.bulkImportWriter != nil {
			if err := s.bulkImportWriter(ctx, uid, doc); err != nil {
				if errors.Is(err, ErrConflict) {
					indexExistingISBNs(by13, by10, id, isbn10, isbn13)
					recordBulkResult(&res, ImportRowResult{
						Line:   line,
						Status: ImportStatusDuplicateSkipped,
						ISBN:   pref,
						Title:  in.Title,
						ItemID: id,
						Reason: "duplicate ISBN",
					})
					continue
				}
				return BulkImportResult{}, err
			}
		} else {
			c, err := s.col(ctx, "items")
			if err != nil {
				return BulkImportResult{}, err
			}
			if _, err := c.Doc(id).Create(ctx, doc); err != nil {
				if status.Code(err) == codes.AlreadyExists {
					indexExistingISBNs(by13, by10, id, isbn10, isbn13)
					recordBulkResult(&res, ImportRowResult{
						Line:   line,
						Status: ImportStatusDuplicateSkipped,
						ISBN:   pref,
						Title:  in.Title,
						ItemID: id,
						Reason: "duplicate ISBN",
					})
					continue
				}
				return BulkImportResult{}, err
			}
		}

		indexExistingISBNs(by13, by10, id, isbn10, isbn13)
		createdAny = true
		recordBulkResult(&res, ImportRowResult{
			Line:   line,
			Status: ImportStatusCreated,
			ISBN:   pref,
			Title:  in.Title,
			ItemID: id,
		})
	}

	return res, nil
}

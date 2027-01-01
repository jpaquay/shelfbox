package db

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

var (
	validItemTypes = map[string]bool{
		"book":          true,
		"comic":         true,
		"manga":         true,
		"graphic_novel": true,
		"magazine":      true,
	}
	validReadingStatuses = map[string]bool{
		"unread":    true,
		"reading":   true,
		"read":      true,
		"abandoned": true,
		"wishlist":  true,
	}
	numRe = regexp.MustCompile(`(\d+(?:\.\d+)?)`)
)

func normalizeItemType(v string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	if validItemTypes[v] {
		return v
	}
	return "book"
}

func normalizeReadingStatus(v string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	if validReadingStatuses[v] {
		return v
	}
	return "unread"
}

func parseVolumeSort(vol string) *float64 {
	vol = strings.TrimSpace(vol)
	if vol == "" {
		return nil
	}
	// Special issues (HS, Hors-série, Spécial) and multi-volume editions (Intégrale, Omnibus, Coffret,
	// or ranges like "1-2", "1–3", "1/2") shouldn't collide with individual main-series volumes in gap detection.
	lower := strings.ToLower(vol)
	for _, kw := range []string{"hs", "hors", "special", "spécial", "intégrale", "integrale", "omnibus", "coffret"} {
		if strings.Contains(lower, kw) {
			return nil
		}
	}
	nums := numRe.FindAllString(vol, -1)
	if len(nums) != 1 {
		return nil
	}
	f, err := strconv.ParseFloat(nums[0], 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return nil
	}
	return &f
}

func cleanISBN(s string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(s)) {
		if (r >= '0' && r <= '9') || r == 'X' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func normalizeISBNPair(raw10, raw13 string) (string, string) {
	return swapISBNFieldsIfReversed(cleanISBN(raw10), cleanISBN(raw13))
}

func pickCandidateISBN(edited ItemInput) string {
	isbn10, isbn13 := normalizeISBNPair(edited.ISBN10, edited.ISBN13)
	if isbn13 != "" {
		return isbn13
	}
	return isbn10
}

func (s *SQLiteStore) ensureSeriesTx(ctx context.Context, tx *sql.Tx, seriesName, itemType, publisher string) (string, error) {
	seriesName = strings.TrimSpace(seriesName)
	if seriesName == "" {
		return "", nil
	}
	var id string
	err := tx.QueryRowContext(ctx, `SELECT id FROM series WHERE name = ? COLLATE NOCASE`, seriesName).Scan(&id)
	if err == nil {
		if publisher != "" {
			if _, uErr := tx.ExecContext(ctx,
				`UPDATE series SET publisher = CASE WHEN publisher = '' THEN ? ELSE publisher END, updated_at = ? WHERE id = ?`,
				publisher, nowRFC3339(), id,
			); uErr != nil {
				return "", uErr
			}
		}
		return id, nil
	}
	if err != sql.ErrNoRows {
		return "", err
	}

	id = newID()
	now := nowRFC3339()
	_, err = tx.ExecContext(ctx, `
		INSERT INTO series(id, name, item_type, publisher, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)
	`, id, seriesName, normalizeItemType(itemType), strings.TrimSpace(publisher), now, now)
	if err != nil {
		return "", err
	}
	return id, nil
}

func (s *SQLiteStore) setItemLabelsTx(ctx context.Context, tx *sql.Tx, itemID string, labelIDs []string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM item_labels WHERE item_id = ?`, itemID); err != nil {
		return err
	}
	seen := make(map[string]bool)
	for _, lid := range labelIDs {
		lid = strings.TrimSpace(lid)
		if lid == "" || seen[lid] {
			continue
		}
		seen[lid] = true
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO item_labels(item_id, label_id) VALUES (?, ?)`, itemID, lid); err != nil {
			return err
		}
	}
	return nil
}

// CreateItem inserts a new book or comic strip into SQLite, linking series and labels.
func (s *SQLiteStore) CreateItem(ctx context.Context, in ItemInput) (*Item, error) {
	title := truncateRunes(in.Title, maxItemTitleRunes)
	if title == "" {
		return nil, fmt.Errorf("%w: title is required", ErrInvalid)
	}

	itemType := normalizeItemType(in.ItemType)
	readingStatus := normalizeReadingStatus(in.ReadingStatus)
	rating := in.Rating
	if rating < 0 {
		rating = 0
	} else if rating > 5 {
		rating = 5
	}

	isbn10, isbn13 := normalizeISBNPair(in.ISBN10, in.ISBN13)

	enrichStatus := strings.TrimSpace(in.EnrichStatus)
	if enrichStatus == "" {
		enrichStatus = "pending"
	}

	volSort := parseVolumeSort(in.VolumeNumber)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	seriesName := truncateRunes(in.SeriesName, maxItemMetaRunes)
	publisher := truncateRunes(in.Publisher, maxItemMetaRunes)

	seriesID, err := s.ensureSeriesTx(ctx, tx, seriesName, itemType, publisher)
	if err != nil {
		return nil, err
	}

	id := newID()
	now := nowRFC3339()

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
		title,
		truncateRunes(in.Subtitle, maxItemTitleRunes),
		itemType,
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
		readingStatus,
		rating,
		truncateRunes(in.LoanedTo, maxItemMetaRunes),
		strings.TrimSpace(in.LoanedAt),
		strings.TrimSpace(in.LoanDueAt),
		truncateRunes(in.CoverSourceURL, 2048),
		enrichStatus,
		nullIfEmpty(strings.TrimSpace(in.ScanCandidateID)),
		now,
		now,
	)
	if err != nil {
		return nil, err
	}

	if err := s.setItemLabelsTx(ctx, tx, id, in.LabelIDs); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetItem(ctx, id)
}

// UpdateItem updates all mutable fields of an existing item.
func (s *SQLiteStore) UpdateItem(ctx context.Context, id string, in ItemInput) (*Item, error) {
	title := truncateRunes(in.Title, maxItemTitleRunes)
	if title == "" {
		return nil, fmt.Errorf("%w: title is required", ErrInvalid)
	}

	itemType := normalizeItemType(in.ItemType)
	readingStatus := normalizeReadingStatus(in.ReadingStatus)
	rating := in.Rating
	if rating < 0 {
		rating = 0
	} else if rating > 5 {
		rating = 5
	}

	isbn10, isbn13 := normalizeISBNPair(in.ISBN10, in.ISBN13)
	volSort := parseVolumeSort(in.VolumeNumber)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	seriesName := truncateRunes(in.SeriesName, maxItemMetaRunes)
	publisher := truncateRunes(in.Publisher, maxItemMetaRunes)

	seriesID, err := s.ensureSeriesTx(ctx, tx, seriesName, itemType, publisher)
	if err != nil {
		return nil, err
	}

	var volSortVal any
	if volSort != nil {
		volSortVal = *volSort
	}

	enrichStatus := strings.TrimSpace(in.EnrichStatus)
	if enrichStatus == "" {
		enrichStatus = "manual"
	}

	res, err := tx.ExecContext(ctx, `
		UPDATE items SET
			title = ?, subtitle = ?, item_type = ?, series_id = ?, series_name = ?,
			volume_number = ?, volume_num_sort = ?, authors = ?, illustrators = ?,
			publisher = ?, published_year = ?, isbn10 = ?, isbn13 = ?, language = ?,
			page_count = ?, summary = ?, notes = ?, location_id = ?, reading_status = ?,
			rating = ?, loaned_to = ?, loaned_at = ?, loan_due_at = ?,
			cover_source_url = CASE WHEN ? != '' THEN ? ELSE cover_source_url END,
			enrich_status = ?, updated_at = ?
		WHERE id = ?
	`,
		title,
		truncateRunes(in.Subtitle, maxItemTitleRunes),
		itemType,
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
		readingStatus,
		rating,
		truncateRunes(in.LoanedTo, maxItemMetaRunes),
		strings.TrimSpace(in.LoanedAt),
		strings.TrimSpace(in.LoanDueAt),
		truncateRunes(in.CoverSourceURL, 2048),
		truncateRunes(in.CoverSourceURL, 2048),
		enrichStatus,
		nowRFC3339(),
		id,
	)
	if err != nil {
		return nil, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, ErrNotFound
	}

	if in.LabelIDs != nil {
		if err := s.setItemLabelsTx(ctx, tx, id, in.LabelIDs); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetItem(ctx, id)
}

// DeleteItem removes an item by ID.
func (s *SQLiteStore) DeleteItem(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM items WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetItemEnrichment updates cover/summary enrichment fields without touching user fields unless empty.
func (s *SQLiteStore) SetItemEnrichment(ctx context.Context, id, coverPath, coverSourceURL, summary, isbn10, isbn13, publisher string, year, pageCount *int, status, errMsg string) error {
	res, err := s.db.ExecContext(ctx, `
		UPDATE items SET
			cover_path = CASE WHEN ? != '' THEN ? ELSE cover_path END,
			cover_source_url = CASE WHEN ? != '' THEN ? ELSE cover_source_url END,
			summary = CASE WHEN summary = '' AND ? != '' THEN ? ELSE summary END,
			isbn10 = CASE WHEN isbn10 = '' AND ? != '' THEN ? ELSE isbn10 END,
			isbn13 = CASE WHEN isbn13 = '' AND ? != '' THEN ? ELSE isbn13 END,
			publisher = CASE WHEN publisher = '' AND ? != '' THEN ? ELSE publisher END,
			published_year = CASE WHEN published_year IS NULL AND ? IS NOT NULL THEN ? ELSE published_year END,
			page_count = CASE WHEN page_count IS NULL AND ? IS NOT NULL THEN ? ELSE page_count END,
			enrich_status = ?,
			enrich_error = ?,
			updated_at = ?
		WHERE id = ?
	`,
		coverPath, coverPath,
		coverSourceURL, coverSourceURL,
		summary, summary,
		isbn10, isbn10,
		isbn13, isbn13,
		publisher, publisher,
		year, year,
		pageCount, pageCount,
		status, errMsg, nowRFC3339(), id,
	)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetItemCover explicitly sets an item's local cover path.
func (s *SQLiteStore) SetItemCover(ctx context.Context, id, coverPath, sourceURL string) error {
	res, err := s.db.ExecContext(ctx, `
		UPDATE items SET cover_path = ?, cover_source_url = CASE WHEN ? != '' THEN ? ELSE cover_source_url END, updated_at = ?
		WHERE id = ?
	`, coverPath, sourceURL, sourceURL, nowRFC3339(), id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ClearItemCover clears both cover_path and cover_source_url on an item.
func (s *SQLiteStore) ClearItemCover(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `
		UPDATE items SET cover_path = '', cover_source_url = '', updated_at = ?
		WHERE id = ?
	`, nowRFC3339(), id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// LoanItem marks an item as loaned to someone.
func (s *SQLiteStore) LoanItem(ctx context.Context, id, loanedTo, dueAt string) (*Item, error) {
	loanedTo = truncateRunes(loanedTo, maxItemMetaRunes)
	if loanedTo == "" {
		return nil, fmt.Errorf("%w: loaned_to is required", ErrInvalid)
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE items SET loaned_to = ?, loaned_at = ?, loan_due_at = ?, updated_at = ?
		WHERE id = ?
	`, loanedTo, nowRFC3339(), strings.TrimSpace(dueAt), nowRFC3339(), id)
	if err != nil {
		return nil, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, ErrNotFound
	}
	return s.GetItem(ctx, id)
}

// ReturnItem clears loan tracking fields on an item.
func (s *SQLiteStore) ReturnItem(ctx context.Context, id string) (*Item, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE items SET loaned_to = '', loaned_at = '', loan_due_at = '', updated_at = ?
		WHERE id = ?
	`, nowRFC3339(), id)
	if err != nil {
		return nil, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, ErrNotFound
	}
	return s.GetItem(ctx, id)
}

// GetItem fetches a single item with its labels and location path.
func (s *SQLiteStore) GetItem(ctx context.Context, id string) (*Item, error) {
	items, _, err := s.queryItems(ctx, "WHERE i.id = ?", []any{id}, "ORDER BY i.updated_at DESC", 1, 0)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, ErrNotFound
	}
	return &items[0], nil
}

// ListItems queries items with FTS5 search, filters, sorting, and pagination.
func (s *SQLiteStore) ListItems(ctx context.Context, f ItemFilter) ([]Item, int, error) {
	var where []string
	var args []any
	joinFTS := ""

	if ftsQ := sanitizeFTSQuery(f.Query); ftsQ != "" {
		joinFTS = "JOIN items_fts fts ON fts.rowid = i.rowid"
		where = append(where, "items_fts MATCH ?")
		args = append(args, ftsQ)
	}

	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = tx.Rollback() }()

	if strings.TrimSpace(f.LocationID) != "" {
		ids, err := locationSubtreeIDsTx(ctx, tx, strings.TrimSpace(f.LocationID))
		if err == sql.ErrNoRows {
			return []Item{}, 0, nil
		}
		if err != nil {
			return nil, 0, err
		}
		placeholders := make([]string, len(ids))
		for idx, lid := range ids {
			placeholders[idx] = "?"
			args = append(args, lid)
		}
		where = append(where, fmt.Sprintf("i.location_id IN (%s)", strings.Join(placeholders, ",")))
	}

	if strings.TrimSpace(f.LabelID) != "" {
		where = append(where, "EXISTS (SELECT 1 FROM item_labels il WHERE il.item_id = i.id AND il.label_id = ?)")
		args = append(args, strings.TrimSpace(f.LabelID))
	}

	if itemType := strings.ToLower(strings.TrimSpace(f.ItemType)); itemType != "" {
		where = append(where, "i.item_type = ?")
		args = append(args, itemType)
	}

	if readingStatus := strings.ToLower(strings.TrimSpace(f.ReadingStatus)); readingStatus != "" {
		where = append(where, "i.reading_status = ?")
		args = append(args, readingStatus)
	}

	switch strings.ToLower(strings.TrimSpace(f.CoverStatus)) {
	case "with_cover":
		where = append(where, "i.cover_path != ''")
	case "missing_cover":
		where = append(where, "i.cover_path = ''")
	}

	if f.Loaned != nil {
		if *f.Loaned {
			where = append(where, "i.loaned_to != ''")
		} else {
			where = append(where, "i.loaned_to = ''")
		}
	}

	if strings.TrimSpace(f.SeriesID) != "" {
		where = append(where, "i.series_id = ?")
		args = append(args, strings.TrimSpace(f.SeriesID))
	}

	whereSQL := ""
	if len(where) > 0 {
		whereSQL = "WHERE " + strings.Join(where, " AND ")
	}
	if joinFTS != "" {
		whereSQL = joinFTS + " " + whereSQL
	}

	orderSQL := "ORDER BY i.updated_at DESC, i.id ASC"
	switch normalizeSortOrder(f.Sort) {
	case "title_asc":
		orderSQL = "ORDER BY i.title COLLATE NOCASE ASC, i.id ASC"
	case "series_asc":
		orderSQL = "ORDER BY CASE WHEN i.series_name = '' THEN 1 ELSE 0 END, i.series_name COLLATE NOCASE ASC, COALESCE(i.volume_num_sort, 999999) ASC, i.title COLLATE NOCASE ASC, i.id ASC"
	case "year_desc":
		orderSQL = "ORDER BY COALESCE(i.published_year, 0) DESC, i.title COLLATE NOCASE ASC, i.id ASC"
	case "created_desc":
		orderSQL = "ORDER BY i.created_at DESC, i.id ASC"
	}

	limit := normalizeListLimit(f.Limit)
	offset := normalizeListOffset(f.Offset)

	return s.queryItemsTx(ctx, tx, whereSQL, args, orderSQL, limit, offset)
}

// ListItemsNeedingEnrichment returns item IDs missing either a local cover or a summary.
func (s *SQLiteStore) ListItemsNeedingEnrichment(ctx context.Context, limit int) ([]string, error) {
	if limit <= 0 || limit > MaxListItemsLimit {
		limit = MaxListItemsLimit
	}
	rows, err := s.readDB.QueryContext(ctx, `
		SELECT id FROM items
		WHERE reading_status != 'wishlist' AND enrich_status != 'failed' AND (cover_path = '' OR summary = '')
		ORDER BY CASE WHEN isbn13 != '' OR isbn10 != '' THEN 0 ELSE 1 END, updated_at DESC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *SQLiteStore) queryItems(ctx context.Context, whereSQL string, args []any, orderSQL string, limit, offset int) ([]Item, int, error) {
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = tx.Rollback() }()
	return s.queryItemsTx(ctx, tx, whereSQL, args, orderSQL, limit, offset)
}

func (s *SQLiteStore) queryItemsTx(ctx context.Context, tx *sql.Tx, whereSQL string, args []any, orderSQL string, limit, offset int) ([]Item, int, error) {

	var total int
	countQuery := fmt.Sprintf(`SELECT COUNT(*) FROM items i %s`, whereSQL)
	if err := tx.QueryRowContext(ctx, countQuery, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	queryArgs := append([]any{}, args...)
	queryArgs = append(queryArgs, limit, offset)

	query := fmt.Sprintf(`
		SELECT
			i.id, i.title, i.subtitle, i.item_type, COALESCE(i.series_id, ''), i.series_name,
			i.volume_number, i.volume_num_sort, i.authors, i.illustrators, i.publisher,
			i.published_year, i.isbn10, i.isbn13, i.language, i.page_count,
			i.summary, i.notes, COALESCE(i.location_id, ''), i.reading_status, i.rating,
			i.loaned_to, i.loaned_at, i.loan_due_at, i.cover_path, i.cover_source_url,
			i.enrich_status, i.enrich_error, COALESCE(i.scan_candidate_id, ''),
			i.created_at, i.updated_at
		FROM items i
		%s
		%s
		LIMIT ? OFFSET ?
	`, whereSQL, orderSQL)

	rows, err := tx.QueryContext(ctx, query, queryArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var items []Item
	var itemIDs []string
	for rows.Next() {
		var it Item
		var volSort sql.NullFloat64
		var pubYear sql.NullInt64
		var pageCount sql.NullInt64
		if err := rows.Scan(
			&it.ID, &it.Title, &it.Subtitle, &it.ItemType, &it.SeriesID, &it.SeriesName,
			&it.VolumeNumber, &volSort, &it.Authors, &it.Illustrators, &it.Publisher,
			&pubYear, &it.ISBN10, &it.ISBN13, &it.Language, &pageCount,
			&it.Summary, &it.Notes, &it.LocationID, &it.ReadingStatus, &it.Rating,
			&it.LoanedTo, &it.LoanedAt, &it.LoanDueAt, &it.CoverPath, &it.CoverSourceURL,
			&it.EnrichStatus, &it.EnrichError, &it.ScanCandidateID,
			&it.CreatedAt, &it.UpdatedAt,
		); err != nil {
			return nil, 0, err
		}
		if volSort.Valid {
			v := volSort.Float64
			it.VolumeNumSort = &v
		}
		if pubYear.Valid {
			v := int(pubYear.Int64)
			it.PublishedYear = &v
		}
		if pageCount.Valid {
			v := int(pageCount.Int64)
			it.PageCount = &v
		}
		if it.CoverPath != "" {
			it.CoverURL = CoverURLForItem(it.ID, it.CoverPath)
		}
		it.Labels = []Label{}
		items = append(items, it)
		itemIDs = append(itemIDs, it.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	_ = rows.Close()

	if len(items) == 0 {
		return []Item{}, total, nil
	}

	locPaths, err := locationPathsMapTx(ctx, tx)
	if err != nil {
		return nil, 0, err
	}

	labelsByItem, err := fetchLabelsForItemsTx(ctx, tx, itemIDs)
	if err != nil {
		return nil, 0, err
	}

	for i := range items {
		if items[i].LocationID != "" && locPaths != nil {
			items[i].LocationPath = locPaths[items[i].LocationID]
		}
		if lbs, ok := labelsByItem[items[i].ID]; ok {
			items[i].Labels = lbs
		}
	}

	return items, total, nil
}

func (s *SQLiteStore) fetchLabelsForItems(ctx context.Context, itemIDs []string) (map[string][]Label, error) {
	return fetchLabelsForItemsTx(ctx, s.readDB, itemIDs)
}

func fetchLabelsForItemsTx(ctx context.Context, q queryRower, itemIDs []string) (map[string][]Label, error) {
	result := make(map[string][]Label)
	if len(itemIDs) == 0 {
		return result, nil
	}
	placeholders := make([]string, len(itemIDs))
	args := make([]any, len(itemIDs))
	for i, id := range itemIDs {
		placeholders[i] = "?"
		args[i] = id
	}
	query := fmt.Sprintf(`
		SELECT il.item_id, lb.id, lb.name, lb.color, lb.created_at
		FROM item_labels il
		JOIN labels lb ON lb.id = il.label_id
		WHERE il.item_id IN (%s)
		ORDER BY lb.name COLLATE NOCASE ASC
	`, strings.Join(placeholders, ","))
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var itemID string
		var lb Label
		if err := rows.Scan(&itemID, &lb.ID, &lb.Name, &lb.Color, &lb.CreatedAt); err != nil {
			return nil, err
		}
		result[itemID] = append(result[itemID], lb)
	}
	return result, rows.Err()
}

// ListSeries returns all series with owned, wishlist, and missing volume gap analysis.
func (s *SQLiteStore) ListSeries(ctx context.Context) ([]Series, error) {
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `
		SELECT id, name, item_type, publisher, expected_total, notes, created_at, updated_at
		FROM series
		ORDER BY name COLLATE NOCASE ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var list []Series
	for rows.Next() {
		var sr Series
		var exp sql.NullInt64
		if err := rows.Scan(&sr.ID, &sr.Name, &sr.ItemType, &sr.Publisher, &exp, &sr.Notes, &sr.CreatedAt, &sr.UpdatedAt); err != nil {
			return nil, err
		}
		if exp.Valid {
			v := int(exp.Int64)
			sr.ExpectedTotal = &v
		}
		sr.OwnedVolumes = []int{}
		sr.WishlistVolumes = []int{}
		sr.MissingVolumes = []int{}
		list = append(list, sr)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	_ = rows.Close()

	if len(list) == 0 {
		return []Series{}, nil
	}

	itemRows, err := tx.QueryContext(ctx, `
		SELECT id, series_id, series_name, title, volume_num_sort, reading_status, cover_path
		FROM items
		WHERE series_id IS NOT NULL AND series_id != ''
		ORDER BY series_id ASC, COALESCE(volume_num_sort, 999999) ASC, title COLLATE NOCASE ASC
	`)
	if err != nil {
		return nil, err
	}
	defer itemRows.Close()

	bySeries := make(map[string][]Item, len(list))
	for itemRows.Next() {
		var it Item
		var volSort sql.NullFloat64
		if err := itemRows.Scan(&it.ID, &it.SeriesID, &it.SeriesName, &it.Title, &volSort, &it.ReadingStatus, &it.CoverPath); err != nil {
			return nil, err
		}
		if volSort.Valid {
			v := volSort.Float64
			it.VolumeNumSort = &v
		}
		if it.CoverPath != "" {
			it.CoverURL = CoverURLForItem(it.ID, it.CoverPath)
		}
		bySeries[it.SeriesID] = append(bySeries[it.SeriesID], it)
	}
	if err := itemRows.Err(); err != nil {
		return nil, err
	}

	for i := range list {
		computeSeriesMetrics(&list[i], bySeries[list[i].ID], false)
	}
	return list, nil
}

// GetSeries returns a single series with its sorted items and missing-volume calculations.
func (s *SQLiteStore) GetSeries(ctx context.Context, id string) (*Series, error) {
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var sr Series
	var exp sql.NullInt64
	err = tx.QueryRowContext(ctx, `
		SELECT id, name, item_type, publisher, expected_total, notes, created_at, updated_at
		FROM series WHERE id = ?
	`, id).Scan(&sr.ID, &sr.Name, &sr.ItemType, &sr.Publisher, &exp, &sr.Notes, &sr.CreatedAt, &sr.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if exp.Valid {
		v := int(exp.Int64)
		sr.ExpectedTotal = &v
	}
	sr.OwnedVolumes = []int{}
	sr.WishlistVolumes = []int{}
	sr.MissingVolumes = []int{}

	orderSQL := "ORDER BY CASE WHEN i.series_name = '' THEN 1 ELSE 0 END, i.series_name COLLATE NOCASE ASC, COALESCE(i.volume_num_sort, 999999) ASC, i.title COLLATE NOCASE ASC, i.id ASC"
	items, _, err := s.queryItemsTx(ctx, tx, "WHERE i.series_id = ?", []any{sr.ID}, orderSQL, MaxListItemsLimit, 0)
	if err != nil {
		return nil, err
	}
	computeSeriesMetrics(&sr, items, true)
	return &sr, nil
}

// UpdateSeries updates series metadata such as expected_total, publisher, item_type, and notes.
func (s *SQLiteStore) UpdateSeries(ctx context.Context, id, itemType, publisher string, expectedTotal *int, notes string) (*Series, error) {
	if expectedTotal != nil && *expectedTotal < 0 {
		expectedTotal = nil
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE series
		SET item_type = CASE WHEN ? != '' THEN ? ELSE item_type END,
		    publisher = ?,
		    expected_total = ?,
		    notes = ?,
		    updated_at = ?
		WHERE id = ?
	`, strings.TrimSpace(itemType), normalizeItemType(itemType), strings.TrimSpace(publisher), expectedTotal, strings.TrimSpace(notes), nowRFC3339(), id)
	if err != nil {
		return nil, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, ErrNotFound
	}
	return s.GetSeries(ctx, id)
}

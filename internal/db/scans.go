package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
)

type ScanCandidateInput struct {
	Position     int
	BoxYMin      int
	BoxXMin      int
	BoxYMax      int
	BoxXMax      int
	RawSpineText string
	Title        string
	Subtitle     string
	SeriesName   string
	VolumeNumber string
	Authors      string
	Illustrators string
	Publisher    string
	ItemType     string
	Language     string
	ISBN         string
	Confidence   string
}

// CreateScanSession records a new bookshelf scan session.
func (s *SQLiteStore) CreateScanSession(ctx context.Context, imagePath, imageMime string, width, height int, defaultLocationID, modelUsed string) (*ScanSession, error) {
	id := newID()
	now := nowRFC3339()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO scan_sessions(
			id, image_path, image_mime, image_width, image_height,
			default_location_id, status, model_used, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, 'analyzing', ?, ?, ?)
	`, id, imagePath, imageMime, width, height, nullIfEmpty(defaultLocationID), modelUsed, now, now)
	if err != nil {
		return nil, err
	}
	return s.GetScanSession(ctx, id)
}

// SetScanImagePath updates the stored image filename on a scan session.
func (s *SQLiteStore) SetScanImagePath(ctx context.Context, sessionID, imagePath string) error {
	res, err := s.db.ExecContext(ctx, `
		UPDATE scan_sessions SET image_path = ?, updated_at = ? WHERE id = ?
	`, imagePath, nowRFC3339(), sessionID)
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

// SetScanTriage stores serialized Pass 0 triage metadata on a scan session.
func (s *SQLiteStore) SetScanTriage(ctx context.Context, sessionID, triageJSON string) error {
	trimmed := strings.TrimSpace(triageJSON)
	if trimmed != "" && !json.Valid([]byte(trimmed)) {
		return fmt.Errorf("%w: invalid triage JSON", ErrInvalid)
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE scan_sessions SET triage_json = ?, updated_at = ? WHERE id = ?
	`, trimmed, nowRFC3339(), sessionID)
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

// SetScanProgress stores serialized live progress state on an in-flight scan session.
func (s *SQLiteStore) SetScanProgress(ctx context.Context, sessionID, progressJSON string) error {
	trimmed := strings.TrimSpace(progressJSON)
	if trimmed != "" && !json.Valid([]byte(trimmed)) {
		return fmt.Errorf("%w: invalid progress JSON", ErrInvalid)
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE scan_sessions SET progress_json = ?, updated_at = ? WHERE id = ?
	`, trimmed, nowRFC3339(), sessionID)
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

func isValidScanSessionStatus(status string) bool {
	switch status {
	case "analyzing", "reviewing", "completed", "failed":
		return true
	}
	return false
}

// SaveScanResults persists detected candidates and marks the session as reviewing (or failed).
func (s *SQLiteStore) SaveScanResults(ctx context.Context, sessionID, status, errMsg string, candidates []ScanCandidateInput) (*ScanSession, error) {
	if !isValidScanSessionStatus(status) {
		return nil, fmt.Errorf("%w: invalid scan session status", ErrInvalid)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var curStatus string
	if err := tx.QueryRowContext(ctx, `SELECT status FROM scan_sessions WHERE id = ?`, sessionID).Scan(&curStatus); err != nil {
		if err == sql.ErrNoRows {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if (curStatus == "failed" || curStatus == "completed") && status != curStatus {
		return nil, fmt.Errorf("%w: cannot transition scan session from %s to %s", ErrConflict, curStatus, status)
	}

	now := nowRFC3339()
	for idx, c := range candidates {
		pos := c.Position
		if pos <= 0 {
			pos = idx + 1
		}
		conf := strings.ToLower(strings.TrimSpace(c.Confidence))
		if conf != "high" && conf != "medium" && conf != "low" {
			conf = "medium"
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO scan_candidates(
				id, session_id, position, box_ymin, box_xmin, box_ymax, box_xmax,
				raw_spine_text, title, subtitle, series_name, volume_number,
				authors, illustrators, publisher, item_type, language, isbn,
				confidence, status, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'pending', ?, ?)
		`,
			newID(), sessionID, pos, c.BoxYMin, c.BoxXMin, c.BoxYMax, c.BoxXMax,
			strings.TrimSpace(c.RawSpineText),
			strings.TrimSpace(c.Title),
			strings.TrimSpace(c.Subtitle),
			strings.TrimSpace(c.SeriesName),
			strings.TrimSpace(c.VolumeNumber),
			strings.TrimSpace(c.Authors),
			strings.TrimSpace(c.Illustrators),
			strings.TrimSpace(c.Publisher),
			normalizeItemType(c.ItemType),
			strings.ToLower(strings.TrimSpace(c.Language)),
			cleanISBN(c.ISBN),
			conf,
			now, now,
		)
		if err != nil {
			return nil, err
		}
	}

	res, err := tx.ExecContext(ctx, `
		UPDATE scan_sessions SET status = ?, error_message = ?, updated_at = ? WHERE id = ?
	`, status, errMsg, now, sessionID)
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

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetScanSession(ctx, sessionID)
}

// AddScanCandidate appends a manually added spine/book candidate to an existing scan session.
func (s *SQLiteStore) AddScanCandidate(ctx context.Context, sessionID string, c ScanCandidateInput) (*ScanCandidate, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM scan_sessions WHERE id = ?`, sessionID).Scan(&exists); err != nil {
		if err == sql.ErrNoRows {
			return nil, ErrNotFound
		}
		return nil, err
	}

	var maxPos int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(position), 0) FROM scan_candidates WHERE session_id = ?`, sessionID).Scan(&maxPos); err != nil {
		return nil, err
	}

	id := newID()
	now := nowRFC3339()
	pos := c.Position
	if pos <= 0 {
		pos = maxPos + 1
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO scan_candidates(
			id, session_id, position, box_ymin, box_xmin, box_ymax, box_xmax,
			raw_spine_text, title, subtitle, series_name, volume_number,
			authors, illustrators, publisher, item_type, language, isbn,
			confidence, status, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'high', 'pending', ?, ?)
	`,
		id, sessionID, pos, c.BoxYMin, c.BoxXMin, c.BoxYMax, c.BoxXMax,
		strings.TrimSpace(c.RawSpineText),
		strings.TrimSpace(c.Title),
		strings.TrimSpace(c.Subtitle),
		strings.TrimSpace(c.SeriesName),
		strings.TrimSpace(c.VolumeNumber),
		strings.TrimSpace(c.Authors),
		strings.TrimSpace(c.Illustrators),
		strings.TrimSpace(c.Publisher),
		normalizeItemType(c.ItemType),
		strings.ToLower(strings.TrimSpace(c.Language)),
		cleanISBN(c.ISBN),
		now, now,
	)
	if err != nil {
		return nil, err
	}
	if err := refreshScanSessionStatusTx(ctx, tx, sessionID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetScanCandidate(ctx, sessionID, id)
}

// ListScanSessions returns recent scan sessions with progress counts.
func (s *SQLiteStore) ListScanSessions(ctx context.Context, limit int) ([]ScanSession, error) {
	if limit <= 0 {
		limit = 20
	} else if limit > MaxListScanSessionsLimit {
		limit = MaxListScanSessionsLimit
	}
	rows, err := s.readDB.QueryContext(ctx, `
		SELECT
			ss.id, ss.image_path, ss.image_mime, ss.image_width, ss.image_height,
			COALESCE(ss.default_location_id, ''), ss.status, ss.error_message, ss.model_used,
			COALESCE(ss.triage_json, ''), COALESCE(ss.progress_json, ''),
			ss.created_at, ss.updated_at,
			COUNT(sc.id) AS total,
			COALESCE(SUM(CASE WHEN sc.status = 'pending' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN sc.status = 'confirmed' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN sc.status = 'skipped' THEN 1 ELSE 0 END), 0)
		FROM scan_sessions ss
		LEFT JOIN scan_candidates sc ON sc.session_id = ss.id
		GROUP BY ss.id
		ORDER BY ss.created_at DESC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []ScanSession
	for rows.Next() {
		var ss ScanSession
		var triageRaw, progressRaw string
		if err := rows.Scan(
			&ss.ID, &ss.ImagePath, &ss.ImageMime, &ss.ImageWidth, &ss.ImageHeight,
			&ss.DefaultLocationID, &ss.Status, &ss.ErrorMessage, &ss.ModelUsed,
			&triageRaw, &progressRaw,
			&ss.CreatedAt, &ss.UpdatedAt,
			&ss.TotalCandidates, &ss.PendingCount, &ss.ConfirmedCount, &ss.SkippedCount,
		); err != nil {
			return nil, err
		}
		if trimmed := strings.TrimSpace(triageRaw); trimmed != "" && json.Valid([]byte(trimmed)) {
			ss.Triage = json.RawMessage(trimmed)
		}
		if trimmed := strings.TrimSpace(progressRaw); trimmed != "" && json.Valid([]byte(trimmed)) {
			ss.Progress = json.RawMessage(trimmed)
		}
		ss.ImageURL = "/api/scans/" + ss.ID + "/image"
		out = append(out, ss)
	}
	return out, rows.Err()
}

// GetScanSession fetches a scan session and all its ordered candidates.
func (s *SQLiteStore) GetScanSession(ctx context.Context, id string) (*ScanSession, error) {
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var ss ScanSession
	var triageRaw, progressRaw string
	err = tx.QueryRowContext(ctx, `
		SELECT
			id, image_path, image_mime, image_width, image_height,
			COALESCE(default_location_id, ''), status, error_message, model_used,
			COALESCE(triage_json, ''), COALESCE(progress_json, ''),
			created_at, updated_at
		FROM scan_sessions WHERE id = ?
	`, id).Scan(
		&ss.ID, &ss.ImagePath, &ss.ImageMime, &ss.ImageWidth, &ss.ImageHeight,
		&ss.DefaultLocationID, &ss.Status, &ss.ErrorMessage, &ss.ModelUsed,
		&triageRaw, &progressRaw,
		&ss.CreatedAt, &ss.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if trimmed := strings.TrimSpace(triageRaw); trimmed != "" && json.Valid([]byte(trimmed)) {
		ss.Triage = json.RawMessage(trimmed)
	}
	if trimmed := strings.TrimSpace(progressRaw); trimmed != "" && json.Valid([]byte(trimmed)) {
		ss.Progress = json.RawMessage(trimmed)
	}
	ss.ImageURL = "/api/scans/" + ss.ID + "/image"

	rows, err := tx.QueryContext(ctx, `
		SELECT
			id, session_id, position, box_ymin, box_xmin, box_ymax, box_xmax,
			raw_spine_text, title, subtitle, series_name, volume_number,
			authors, illustrators, publisher, item_type, language, isbn,
			confidence, status, COALESCE(confirmed_item_id, ''), created_at, updated_at
		FROM scan_candidates
		WHERE session_id = ?
		ORDER BY position ASC, created_at ASC
	`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	ss.Candidates = []ScanCandidate{}
	for rows.Next() {
		var c ScanCandidate
		if err := rows.Scan(
			&c.ID, &c.SessionID, &c.Position, &c.BoxYMin, &c.BoxXMin, &c.BoxYMax, &c.BoxXMax,
			&c.RawSpineText, &c.Title, &c.Subtitle, &c.SeriesName, &c.VolumeNumber,
			&c.Authors, &c.Illustrators, &c.Publisher, &c.ItemType, &c.Language, &c.ISBN,
			&c.Confidence, &c.Status, &c.ConfirmedItemID, &c.CreatedAt, &c.UpdatedAt,
		); err != nil {
			return nil, err
		}
		ss.Candidates = append(ss.Candidates, c)
		ss.TotalCandidates++
		switch c.Status {
		case "pending":
			ss.PendingCount++
		case "confirmed":
			ss.ConfirmedCount++
		case "skipped":
			ss.SkippedCount++
		}
	}
	return &ss, rows.Err()
}

// GetScanCandidate fetches a single candidate inside a session.
func (s *SQLiteStore) GetScanCandidate(ctx context.Context, sessionID, candidateID string) (*ScanCandidate, error) {
	var c ScanCandidate
	err := s.readDB.QueryRowContext(ctx, `
		SELECT
			id, session_id, position, box_ymin, box_xmin, box_ymax, box_xmax,
			raw_spine_text, title, subtitle, series_name, volume_number,
			authors, illustrators, publisher, item_type, language, isbn,
			confidence, status, COALESCE(confirmed_item_id, ''), created_at, updated_at
		FROM scan_candidates
		WHERE session_id = ? AND id = ?
	`, sessionID, candidateID).Scan(
		&c.ID, &c.SessionID, &c.Position, &c.BoxYMin, &c.BoxXMin, &c.BoxYMax, &c.BoxXMax,
		&c.RawSpineText, &c.Title, &c.Subtitle, &c.SeriesName, &c.VolumeNumber,
		&c.Authors, &c.Illustrators, &c.Publisher, &c.ItemType, &c.Language, &c.ISBN,
		&c.Confidence, &c.Status, &c.ConfirmedItemID, &c.CreatedAt, &c.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// ConfirmScanCandidate marks a candidate as confirmed and links it to the created item.
func (s *SQLiteStore) ConfirmScanCandidate(ctx context.Context, sessionID, candidateID, itemID string, edited ItemInput) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `
		UPDATE scan_candidates SET
			status = 'confirmed',
			confirmed_item_id = ?,
			title = ?,
			subtitle = ?,
			series_name = ?,
			volume_number = ?,
			authors = ?,
			illustrators = ?,
			publisher = ?,
			item_type = ?,
			language = ?,
			isbn = ?,
			updated_at = ?
		WHERE session_id = ? AND id = ?
	`,
		itemID,
		strings.TrimSpace(edited.Title),
		strings.TrimSpace(edited.Subtitle),
		strings.TrimSpace(edited.SeriesName),
		strings.TrimSpace(edited.VolumeNumber),
		strings.TrimSpace(edited.Authors),
		strings.TrimSpace(edited.Illustrators),
		strings.TrimSpace(edited.Publisher),
		normalizeItemType(edited.ItemType),
		strings.ToLower(strings.TrimSpace(edited.Language)),
		pickCandidateISBN(edited),
		nowRFC3339(),
		sessionID,
		candidateID,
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
	if err := refreshScanSessionStatusTx(ctx, tx, sessionID); err != nil {
		return err
	}
	return tx.Commit()
}

// ConfirmScanCandidatesBatch marks multiple scan candidates as confirmed in one transaction
// and refreshes the session status once at the end.
func (s *SQLiteStore) ConfirmScanCandidatesBatch(ctx context.Context, sessionID string, confirms []ScanCandidateConfirm) error {
	if len(confirms) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx, `
		UPDATE scan_candidates SET
			status = 'confirmed',
			confirmed_item_id = ?,
			title = ?,
			subtitle = ?,
			series_name = ?,
			volume_number = ?,
			authors = ?,
			illustrators = ?,
			publisher = ?,
			item_type = ?,
			language = ?,
			isbn = ?,
			updated_at = ?
		WHERE session_id = ? AND id = ?
	`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	now := nowRFC3339()
	for _, cf := range confirms {
		res, err := stmt.ExecContext(ctx,
			cf.ItemID,
			strings.TrimSpace(cf.Edited.Title),
			strings.TrimSpace(cf.Edited.Subtitle),
			strings.TrimSpace(cf.Edited.SeriesName),
			strings.TrimSpace(cf.Edited.VolumeNumber),
			strings.TrimSpace(cf.Edited.Authors),
			strings.TrimSpace(cf.Edited.Illustrators),
			strings.TrimSpace(cf.Edited.Publisher),
			normalizeItemType(cf.Edited.ItemType),
			strings.ToLower(strings.TrimSpace(cf.Edited.Language)),
			pickCandidateISBN(cf.Edited),
			now,
			sessionID,
			cf.CandidateID,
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
	}
	if err := refreshScanSessionStatusTx(ctx, tx, sessionID); err != nil {
		return err
	}
	return tx.Commit()
}

// SetScanCandidateStatus updates a candidate's status to skipped or pending.
func (s *SQLiteStore) SetScanCandidateStatus(ctx context.Context, sessionID, candidateID, status string) error {
	if status != "skipped" && status != "pending" {
		return fmt.Errorf("%w: invalid candidate status", ErrInvalid)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `
		UPDATE scan_candidates SET status = ?, updated_at = ? WHERE session_id = ? AND id = ?
	`, status, nowRFC3339(), sessionID, candidateID)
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
	if err := refreshScanSessionStatusTx(ctx, tx, sessionID); err != nil {
		return err
	}
	return tx.Commit()
}

// DeleteScanSession removes a scan session and returns its image path so callers can delete the file.
func (s *SQLiteStore) DeleteScanSession(ctx context.Context, sessionID string) (string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()

	var imagePath string
	err = tx.QueryRowContext(ctx, `SELECT image_path FROM scan_sessions WHERE id = ?`, sessionID).Scan(&imagePath)
	if err == sql.ErrNoRows {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM scan_sessions WHERE id = ?`, sessionID)
	if err != nil {
		return "", err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return "", err
	}
	if n == 0 {
		return "", ErrNotFound
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return imagePath, nil
}

func refreshScanSessionStatusTx(ctx context.Context, tx *sql.Tx, sessionID string) error {
	var pending, total int
	err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*), COALESCE(SUM(CASE WHEN status = 'pending' THEN 1 ELSE 0 END), 0)
		FROM scan_candidates WHERE session_id = ?
	`, sessionID).Scan(&total, &pending)
	if err != nil {
		return err
	}
	newStatus := "reviewing"
	if total > 0 && pending == 0 {
		newStatus = "completed"
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE scan_sessions SET status = ?, updated_at = ? WHERE id = ? AND status != 'failed'
	`, newStatus, nowRFC3339(), sessionID)
	return err
}

// ItemSignature holds lightweight identity fields used for cross-photo deduplication.
type ItemSignature struct {
	Title        string
	SeriesName   string
	VolumeNumber string
	Authors      string
	ISBN10       string
	ISBN13       string
}

// ListItemSignatures returns identity fields for all non-wishlist items in the catalog.
func (s *SQLiteStore) ListItemSignatures(ctx context.Context) ([]ItemSignature, error) {
	rows, err := s.readDB.QueryContext(ctx, `
		SELECT title, series_name, volume_number, authors, isbn10, isbn13
		FROM items
		WHERE reading_status != 'wishlist'
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []ItemSignature
	for rows.Next() {
		var sig ItemSignature
		if err := rows.Scan(&sig.Title, &sig.SeriesName, &sig.VolumeNumber, &sig.Authors, &sig.ISBN10, &sig.ISBN13); err != nil {
			return nil, err
		}
		out = append(out, sig)
	}
	return out, rows.Err()
}

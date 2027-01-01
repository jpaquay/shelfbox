package db

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"unicode/utf8"
)

// ListLabels returns all labels with attached item counts.
func (s *SQLiteStore) ListLabels(ctx context.Context) ([]Label, error) {
	rows, err := s.readDB.QueryContext(ctx, `
		SELECT lb.id, lb.name, lb.color, COUNT(il.item_id) AS item_count, lb.created_at
		FROM labels lb
		LEFT JOIN item_labels il ON il.label_id = lb.id
		GROUP BY lb.id
		ORDER BY lb.name COLLATE NOCASE ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Label
	for rows.Next() {
		var lb Label
		if err := rows.Scan(&lb.ID, &lb.Name, &lb.Color, &lb.ItemCount, &lb.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, lb)
	}
	return out, rows.Err()
}

// GetLabel fetches a label by ID.
func (s *SQLiteStore) GetLabel(ctx context.Context, id string) (*Label, error) {
	var lb Label
	err := s.readDB.QueryRowContext(ctx, `
		SELECT lb.id, lb.name, lb.color, COUNT(il.item_id) AS item_count, lb.created_at
		FROM labels lb
		LEFT JOIN item_labels il ON il.label_id = lb.id
		WHERE lb.id = ?
		GROUP BY lb.id
	`, id).Scan(&lb.ID, &lb.Name, &lb.Color, &lb.ItemCount, &lb.CreatedAt)
	if err == sql.ErrNoRows {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &lb, nil
}

// ValidateLabelName checks if a label name conforms to length and non-empty rules.
func ValidateLabelName(name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("%w: label name is required", ErrInvalid)
	}
	if utf8.RuneCountInString(name) > maxLabelNameRunes {
		return fmt.Errorf("%w: label name exceeds maximum length", ErrInvalid)
	}
	return nil
}

// CreateLabel creates a new label or returns ErrConflict if a label with that name exists.
func (s *SQLiteStore) CreateLabel(ctx context.Context, name, color string) (*Label, error) {
	if err := ValidateLabelName(name); err != nil {
		return nil, err
	}
	name = strings.TrimSpace(name)
	color = normalizeHexColor(color)
	id := newID()
	now := nowRFC3339()

	_, err := s.db.ExecContext(ctx, `
		INSERT INTO labels(id, name, color, created_at) VALUES (?, ?, ?, ?)
	`, id, name, color, now)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			return nil, fmt.Errorf("%w: label already exists", ErrConflict)
		}
		return nil, err
	}
	return s.GetLabel(ctx, id)
}

// UpdateLabel modifies an existing label.
func (s *SQLiteStore) UpdateLabel(ctx context.Context, id, name, color string) (*Label, error) {
	if err := ValidateLabelName(name); err != nil {
		return nil, err
	}
	name = strings.TrimSpace(name)
	color = normalizeHexColor(color)

	res, err := s.db.ExecContext(ctx, `
		UPDATE labels SET name = ?, color = ? WHERE id = ?
	`, name, color, id)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			return nil, fmt.Errorf("%w: label already exists", ErrConflict)
		}
		return nil, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, ErrNotFound
	}
	return s.GetLabel(ctx, id)
}

// DeleteLabel removes a label and its item associations.
func (s *SQLiteStore) DeleteLabel(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM labels WHERE id = ?`, id)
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

func normalizeHexColor(color string) string {
	color = strings.TrimSpace(color)
	if len(color) == 7 && color[0] == '#' {
		for _, r := range color[1:] {
			if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
				return "#4f6d7a"
			}
		}
		return strings.ToLower(color)
	}
	return "#4f6d7a"
}

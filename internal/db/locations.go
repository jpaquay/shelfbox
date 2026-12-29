package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// ListLocations returns all locations enriched with breadcrumb paths and direct/recursive item counts.
func (s *SQLiteStore) ListLocations(ctx context.Context) ([]Location, error) {
	rows, err := s.readDB.QueryContext(ctx, `
		SELECT l.id, l.name, l.description, COALESCE(l.parent_id, ''), l.created_at, l.updated_at,
		       COUNT(i.id) AS direct_count
		FROM locations l
		LEFT JOIN items i ON i.location_id = l.id
		GROUP BY l.id
		ORDER BY l.name COLLATE NOCASE ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var locs []Location
	byID := make(map[string]*Location)
	children := make(map[string][]string)

	for rows.Next() {
		var loc Location
		if err := rows.Scan(
			&loc.ID, &loc.Name, &loc.Description, &loc.ParentID,
			&loc.CreatedAt, &loc.UpdatedAt, &loc.DirectCount,
		); err != nil {
			return nil, err
		}
		locs = append(locs, loc)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	for i := range locs {
		byID[locs[i].ID] = &locs[i]
		if locs[i].ParentID != "" {
			children[locs[i].ParentID] = append(children[locs[i].ParentID], locs[i].ID)
		}
	}

	var calcTotal func(id string, seen map[string]bool) int
	calcTotal = func(id string, seen map[string]bool) int {
		if seen[id] {
			return 0
		}
		seen[id] = true
		loc := byID[id]
		if loc == nil {
			return 0
		}
		total := loc.DirectCount
		for _, cid := range children[id] {
			total += calcTotal(cid, seen)
		}
		return total
	}

	buildPath := func(id string) string {
		var parts []string
		cur := id
		seen := make(map[string]bool)
		for cur != "" && !seen[cur] {
			seen[cur] = true
			loc := byID[cur]
			if loc == nil {
				break
			}
			parts = append(parts, loc.Name)
			cur = loc.ParentID
		}
		for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
			parts[i], parts[j] = parts[j], parts[i]
		}
		return strings.Join(parts, " › ")
	}

	for i := range locs {
		locs[i].Path = buildPath(locs[i].ID)
		locs[i].TotalCount = calcTotal(locs[i].ID, make(map[string]bool))
	}

	sort.Slice(locs, func(i, j int) bool {
		return strings.ToLower(locs[i].Path) < strings.ToLower(locs[j].Path)
	})
	return locs, nil
}

// GetLocation retrieves a single location by ID with its breadcrumb path.
func (s *SQLiteStore) GetLocation(ctx context.Context, id string) (*Location, error) {
	locs, err := s.ListLocations(ctx)
	if err != nil {
		return nil, err
	}
	for i := range locs {
		if locs[i].ID == id {
			return &locs[i], nil
		}
	}
	return nil, ErrNotFound
}

// CreateLocation inserts a new location.
func (s *SQLiteStore) CreateLocation(ctx context.Context, name, description, parentID string) (*Location, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("%w: location name is required", ErrInvalid)
	}
	parentID = strings.TrimSpace(parentID)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	if parentID != "" {
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM locations WHERE id = ?`, parentID).Scan(&count); err != nil {
			return nil, err
		}
		if count == 0 {
			return nil, fmt.Errorf("%w: parent location does not exist", ErrInvalid)
		}
	}

	id := newID()
	now := nowRFC3339()
	_, err = tx.ExecContext(ctx, `
		INSERT INTO locations(id, name, description, parent_id, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)
	`, id, name, strings.TrimSpace(description), nullIfEmpty(parentID), now, now)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetLocation(ctx, id)
}

// UpdateLocation modifies an existing location, guarding against circular parent references.
func (s *SQLiteStore) UpdateLocation(ctx context.Context, id, name, description, parentID string) (*Location, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("%w: location name is required", ErrInvalid)
	}
	parentID = strings.TrimSpace(parentID)
	if parentID == id {
		return nil, fmt.Errorf("%w: location cannot be its own parent", ErrInvalid)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	if parentID != "" {
		descendants, err := locationSubtreeIDsTx(ctx, tx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		for _, d := range descendants {
			if d == parentID {
				return nil, fmt.Errorf("%w: circular parent location", ErrInvalid)
			}
		}
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM locations WHERE id = ?`, parentID).Scan(&count); err != nil {
			return nil, err
		}
		if count == 0 {
			return nil, fmt.Errorf("%w: parent location not found", ErrInvalid)
		}
	}

	res, err := tx.ExecContext(ctx, `
		UPDATE locations
		SET name = ?, description = ?, parent_id = ?, updated_at = ?
		WHERE id = ?
	`, name, strings.TrimSpace(description), nullIfEmpty(parentID), nowRFC3339(), id)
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
	return s.GetLocation(ctx, id)
}

// DeleteLocation removes a location (children's parent_id and items' location_id are set to NULL).
func (s *SQLiteStore) DeleteLocation(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM locations WHERE id = ?`, id)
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

// locationPathsMap resolves location IDs to breadcrumb paths without joining the items table.
func (s *SQLiteStore) locationPathsMap(ctx context.Context) (map[string]string, error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT id, name, COALESCE(parent_id, '') FROM locations`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type node struct {
		name     string
		parentID string
	}
	nodes := make(map[string]node)
	for rows.Next() {
		var id, name, parentID string
		if err := rows.Scan(&id, &name, &parentID); err != nil {
			return nil, err
		}
		nodes[id] = node{name: name, parentID: parentID}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	paths := make(map[string]string, len(nodes))
	for id := range nodes {
		var parts []string
		cur := id
		seen := make(map[string]bool)
		for cur != "" && !seen[cur] {
			seen[cur] = true
			n, ok := nodes[cur]
			if !ok {
				break
			}
			parts = append(parts, n.name)
			cur = n.parentID
		}
		for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
			parts[i], parts[j] = parts[j], parts[i]
		}
		paths[id] = strings.Join(parts, " › ")
	}
	return paths, nil
}

type queryRower interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func (s *SQLiteStore) locationSubtreeIDs(ctx context.Context, rootID string) ([]string, error) {
	return locationSubtreeIDsTx(ctx, s.readDB, rootID)
}

func locationSubtreeIDsTx(ctx context.Context, q queryRower, rootID string) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, COALESCE(parent_id, '') FROM locations`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	children := make(map[string][]string)
	exists := false
	for rows.Next() {
		var id, parentID string
		if err := rows.Scan(&id, &parentID); err != nil {
			return nil, err
		}
		if id == rootID {
			exists = true
		}
		if parentID != "" {
			children[parentID] = append(children[parentID], id)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !exists {
		return nil, sql.ErrNoRows
	}

	var result []string
	queue := []string{rootID}
	seen := map[string]bool{rootID: true}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		result = append(result, cur)
		for _, ch := range children[cur] {
			if !seen[ch] {
				seen[ch] = true
				queue = append(queue, ch)
			}
		}
	}
	return result, nil
}

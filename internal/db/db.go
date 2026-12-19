package db

import (
	"context"
	"crypto/rand"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed migrations/001_init.sql
var migration001 string

// SQLiteStore wraps the SQLite database connection and implements Store.
type SQLiteStore struct {
	db     *sql.DB
	dbPath string
}

// Open initializes the SQLite database, enables WAL & foreign keys, and applies migrations.
func Open(ctx context.Context, dbPath string) (*SQLiteStore, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, fmt.Errorf("create db dir: %w", err)
	}

	sqlDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}

	// SQLite handles concurrent readers best with a single writer connection in-process.
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)

	pragmas := []string{
		"PRAGMA journal_mode = WAL;",
		"PRAGMA synchronous = NORMAL;",
		"PRAGMA foreign_keys = ON;",
		"PRAGMA busy_timeout = 5000;",
	}
	for _, p := range pragmas {
		if _, err := sqlDB.ExecContext(ctx, p); err != nil {
			_ = sqlDB.Close()
			return nil, fmt.Errorf("exec pragma %q: %w", p, err)
		}
	}

	store := &SQLiteStore{db: sqlDB, dbPath: dbPath}
	if err := store.migrate(ctx); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}

	return store, nil
}

// Backend identifies the active storage driver.
func (s *SQLiteStore) Backend() string {
	return "sqlite"
}

// Close closes the underlying database connection.
func (s *SQLiteStore) Close() error {
	return s.db.Close()
}

// Ping verifies database connectivity.
func (s *SQLiteStore) Ping(ctx context.Context) error {
	return s.db.PingContext(ctx)
}

func (s *SQLiteStore) migrate(ctx context.Context) error {
	var exists int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='schema_migrations'`).Scan(&exists)
	if err != nil {
		return err
	}

	if exists > 0 {
		var count int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 1`).Scan(&count); err == nil && count > 0 {
			return s.migrateV2(ctx)
		}
	}

	if _, err := s.db.ExecContext(ctx, migration001); err != nil {
		return err
	}

	if _, err := s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO schema_migrations(version, applied_at) VALUES (1, ?)`,
		nowRFC3339(),
	); err != nil {
		return err
	}
	return s.migrateV2(ctx)
}

func (s *SQLiteStore) migrateV2(ctx context.Context) error {
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 2`).Scan(&count); err == nil && count > 0 {
		return nil
	}

	hasTriageCol := false
	rows, err := s.db.QueryContext(ctx, `PRAGMA table_info(scan_sessions)`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var cid, notNull, pk int
		var name, colType string
		var dflt sql.NullString
		if scanErr := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); scanErr == nil && name == "triage_json" {
			hasTriageCol = true
		}
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	if !hasTriageCol {
		if _, err := s.db.ExecContext(ctx, `ALTER TABLE scan_sessions ADD COLUMN triage_json TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}

	_, err = s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO schema_migrations(version, applied_at) VALUES (2, ?)`,
		nowRFC3339(),
	)
	return err
}

// BackupTo writes a consistent snapshot of the SQLite database using VACUUM INTO.
func (s *SQLiteStore) BackupTo(ctx context.Context, destPath string) error {
	_ = os.Remove(destPath)
	escaped := strings.ReplaceAll(destPath, "'", "''")
	_, err := s.db.ExecContext(ctx, fmt.Sprintf("VACUUM INTO '%s'", escaped))
	return err
}

// GetSetting retrieves a setting value by key.
func (s *SQLiteStore) GetSetting(ctx context.Context, key string) (string, error) {
	var val string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&val)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return val, err
}

// SetSetting stores or updates a setting key/value pair.
func (s *SQLiteStore) SetSetting(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO settings(key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		key, value,
	)
	return err
}

// GetStats returns aggregate collection counters for the dashboard.
func (s *SQLiteStore) GetStats(ctx context.Context) (Stats, error) {
	var st Stats
	err := s.db.QueryRowContext(ctx, `
		SELECT
			COUNT(*) AS total_items,
			COALESCE(SUM(CASE WHEN item_type = 'book' AND reading_status != 'wishlist' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN item_type IN ('comic', 'manga', 'graphic_novel', 'magazine') AND reading_status != 'wishlist' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN loaned_to != '' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN reading_status = 'wishlist' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN cover_path = '' AND reading_status != 'wishlist' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN summary = '' AND reading_status != 'wishlist' THEN 1 ELSE 0 END), 0)
		FROM items
	`).Scan(
		&st.TotalItems,
		&st.BooksCount,
		&st.ComicsCount,
		&st.LoanedCount,
		&st.WishlistCount,
		&st.MissingCovers,
		&st.MissingSummaries,
	)
	if err != nil {
		return st, err
	}

	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM series`).Scan(&st.SeriesCount)
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM locations`).Scan(&st.LocationsCount)
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM scan_sessions WHERE status = 'reviewing'`).Scan(&st.PendingScans)

	return st, nil
}

// GetCatalogCache is a no-op on SQLite (global cross-tenant cache is used on Firestore).
func (s *SQLiteStore) GetCatalogCache(_ context.Context, _, _ string) (*CatalogCacheEntry, error) {
	return nil, nil
}

// PutCatalogCache is a no-op on SQLite.
func (s *SQLiteStore) PutCatalogCache(_ context.Context, _ CatalogCacheEntry) error {
	return nil
}

func newID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%s-%s-%s-%s-%s",
		hex.EncodeToString(b[0:4]),
		hex.EncodeToString(b[4:6]),
		hex.EncodeToString(b[6:8]),
		hex.EncodeToString(b[8:10]),
		hex.EncodeToString(b[10:16]),
	)
}

func nowRFC3339() string {
	return time.Now().UTC().Format(time.RFC3339)
}

func nullIfEmpty(s string) sql.NullString {
	s = strings.TrimSpace(s)
	if s == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: s, Valid: true}
}

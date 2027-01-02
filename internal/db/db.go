package db

import (
	"context"
	"crypto/rand"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	mrand "math/rand/v2"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	sqlite "modernc.org/sqlite"
)

//go:embed migrations/001_init.sql
var migration001 string

// SQLiteStore wraps the SQLite database connection pools and implements Store.
type SQLiteStore struct {
	db     *sql.DB
	readDB *sql.DB
	dbPath string
}

// Open initializes the SQLite database, enables WAL & foreign keys, and applies migrations.
func Open(ctx context.Context, dbPath string) (*SQLiteStore, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if dbPath != ":memory:" && !strings.HasPrefix(dbPath, "file:") {
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
			return nil, fmt.Errorf("create db dir: %w", err)
		}
	}

	sqlDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}

	// Single writer connection prevents SQLITE_BUSY write-lock contention across goroutines.
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)

	if _, err := sqlDB.ExecContext(ctx, "PRAGMA busy_timeout = 5000;"); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("exec pragma %q: %w", "PRAGMA busy_timeout = 5000;", err)
	}
	if err := ensureWALMode(ctx, sqlDB); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("exec pragma %q: %w", "PRAGMA journal_mode = WAL;", err)
	}
	pragmas := []string{
		"PRAGMA synchronous = NORMAL;",
		"PRAGMA foreign_keys = ON;",
		"PRAGMA temp_store = MEMORY;",
		"PRAGMA cache_size = -8000;",
	}
	for _, p := range pragmas {
		if _, err := sqlDB.ExecContext(ctx, p); err != nil {
			_ = sqlDB.Close()
			return nil, fmt.Errorf("exec pragma %q: %w", p, err)
		}
	}

	store := &SQLiteStore{db: sqlDB, readDB: sqlDB, dbPath: dbPath}
	if err := store.migrate(ctx); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}

	// Open a separate bounded read-only pool for concurrent WAL readers on file-backed DBs.
	// Skip URI construction if dbPath contains URI meta-characters (?, #, %).
	if dbPath != ":memory:" && !strings.Contains(dbPath, "mode=memory") && !strings.HasPrefix(dbPath, "file:") && !strings.ContainsAny(dbPath, "?#%") {
		roDSN := dbPath + "?mode=ro&_pragma=busy_timeout(5000)&_pragma=query_only(ON)&_pragma=temp_store(MEMORY)&_pragma=cache_size(-8000)"
		if roDB, roErr := sql.Open("sqlite", roDSN); roErr == nil {
			roDB.SetMaxOpenConns(4)
			roDB.SetMaxIdleConns(4)
			if pingErr := roDB.PingContext(ctx); pingErr == nil {
				store.readDB = roDB
			} else {
				_ = roDB.Close()
				if err := ctx.Err(); err != nil {
					_ = sqlDB.Close()
					return nil, err
				}
			}
		}
	}

	return store, nil
}

// Backend identifies the active storage driver.
func (s *SQLiteStore) Backend() string {
	return "sqlite"
}

// Close closes the underlying database connections.
func (s *SQLiteStore) Close() error {
	if s == nil {
		return nil
	}
	var err1, err2 error
	if s.readDB != nil && s.readDB != s.db {
		err1 = s.readDB.Close()
	}
	if s.db != nil {
		err2 = s.db.Close()
	}
	return errors.Join(err2, err1)
}

// Ping verifies database connectivity.
func (s *SQLiteStore) Ping(ctx context.Context) error {
	if s == nil || s.readDB == nil {
		return fmt.Errorf("%w: sqlite store not initialized", ErrInvalid)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return s.readDB.PingContext(ctx)
}

const sqliteBusyRetryTimeout = 10 * time.Second

func isSQLiteBusyErr(err error) bool {
	if err == nil {
		return false
	}
	var se *sqlite.Error
	if errors.As(err, &se) {
		primary := se.Code() & 0xff
		if primary == 5 || primary == 6 { // SQLITE_BUSY, SQLITE_LOCKED
			return true
		}
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "sqlite_busy") ||
		strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database table is locked")
}

func retryOnSQLiteBusy(ctx context.Context, timeout time.Duration, fn func() error) error {
	deadline := time.Now().Add(timeout)
	backoff := 5 * time.Millisecond
	const maxBackoff = 100 * time.Millisecond
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := fn()
		if err == nil || !isSQLiteBusyErr(err) {
			return err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return err
		}
		wait := backoff + time.Duration(mrand.IntN(10))*time.Millisecond
		if wait > remaining {
			wait = remaining
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

func ensureWALMode(ctx context.Context, sqlDB *sql.DB) error {
	return retryOnSQLiteBusy(ctx, sqliteBusyRetryTimeout, func() error {
		var mode string
		if err := sqlDB.QueryRowContext(ctx, "PRAGMA journal_mode;").Scan(&mode); err != nil {
			return err
		}
		if strings.EqualFold(mode, "wal") || strings.EqualFold(mode, "memory") {
			return nil
		}
		return sqlDB.QueryRowContext(ctx, "PRAGMA journal_mode = WAL;").Scan(&mode)
	})
}

type sqlExecQuerier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func (s *SQLiteStore) runImmediateTx(ctx context.Context, fn func(context.Context, *sql.Conn) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	// Serialize schema checks, DDL, and read-then-write quota updates across concurrent
	// connections/handles so callers never race on ALTER TABLE or deadlock on SHARED->RESERVED upgrades.
	if err := retryOnSQLiteBusy(ctx, sqliteBusyRetryTimeout, func() error {
		_, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`)
		return err
	}); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), `ROLLBACK`)
		}
	}()

	if err := fn(ctx, conn); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return err
	}
	committed = true
	return nil
}

func (s *SQLiteStore) migrate(ctx context.Context) error {
	return s.runImmediateTx(ctx, s.migrateConn)
}

func (s *SQLiteStore) migrateV2(ctx context.Context) error {
	return s.runImmediateTx(ctx, s.migrateV2Conn)
}

func (s *SQLiteStore) migrateConn(ctx context.Context, conn *sql.Conn) error {
	var exists int
	err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='schema_migrations'`).Scan(&exists)
	if err != nil {
		return err
	}

	if exists > 0 {
		var count int
		err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 1`).Scan(&count)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		if err == nil && count > 0 {
			return s.migrateV2Conn(ctx, conn)
		}
	}

	if _, err := conn.ExecContext(ctx, migration001); err != nil {
		return err
	}

	if _, err := conn.ExecContext(ctx,
		`INSERT OR IGNORE INTO schema_migrations(version, applied_at) VALUES (1, ?)`,
		nowRFC3339(),
	); err != nil {
		return err
	}
	return s.migrateV2Conn(ctx, conn)
}

func (s *SQLiteStore) migrateV2Conn(ctx context.Context, conn *sql.Conn) error {
	var count int
	err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 2`).Scan(&count)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if err == nil && count > 0 {
		return s.migrateV3Conn(ctx, conn)
	}

	hasTriageCol := false
	rows, err := conn.QueryContext(ctx, `PRAGMA table_info(scan_sessions)`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var cid, notNull, pk int
		var name, colType string
		var dflt sql.NullString
		if scanErr := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); scanErr != nil {
			_ = rows.Close()
			return scanErr
		}
		if name == "triage_json" {
			hasTriageCol = true
		}
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	if !hasTriageCol {
		if _, err := conn.ExecContext(ctx, `ALTER TABLE scan_sessions ADD COLUMN triage_json TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}

	if _, err := conn.ExecContext(ctx,
		`INSERT OR IGNORE INTO schema_migrations(version, applied_at) VALUES (2, ?)`,
		nowRFC3339(),
	); err != nil {
		return err
	}
	return s.migrateV3Conn(ctx, conn)
}

func (s *SQLiteStore) migrateV3Conn(ctx context.Context, conn *sql.Conn) error {
	var count int
	err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 3`).Scan(&count)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if err == nil && count > 0 {
		return s.migrateV4Conn(ctx, conn)
	}

	hasProgressCol := false
	rows, err := conn.QueryContext(ctx, `PRAGMA table_info(scan_sessions)`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var cid, notNull, pk int
		var name, colType string
		var dflt sql.NullString
		if scanErr := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); scanErr != nil {
			_ = rows.Close()
			return scanErr
		}
		if name == "progress_json" {
			hasProgressCol = true
		}
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	if !hasProgressCol {
		if _, err := conn.ExecContext(ctx, `ALTER TABLE scan_sessions ADD COLUMN progress_json TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}

	if _, err := conn.ExecContext(ctx,
		`INSERT OR IGNORE INTO schema_migrations(version, applied_at) VALUES (3, ?)`,
		nowRFC3339(),
	); err != nil {
		return err
	}
	return s.migrateV4Conn(ctx, conn)
}

func (s *SQLiteStore) migrateV4Conn(ctx context.Context, conn *sql.Conn) error {
	var count int
	err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 4`).Scan(&count)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if err == nil && count > 0 {
		return nil
	}
	if _, err := conn.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS global_counters (
			key TEXT PRIMARY KEY,
			day TEXT NOT NULL,
			count INTEGER NOT NULL DEFAULT 0
		)
	`); err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx,
		`INSERT OR IGNORE INTO schema_migrations(version, applied_at) VALUES (4, ?)`,
		nowRFC3339(),
	)
	return err
}

const maxSQLitePathLen = 4096

func validateSQLiteFilePath(p string) (string, error) {
	if len(p) > maxSQLitePathLen || !utf8.ValidString(p) {
		return "", ErrInvalid
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return "", ErrInvalid
		}
	}
	trimmed := strings.TrimSpace(p)
	if trimmed == "" || strings.HasSuffix(trimmed, "/") || strings.HasSuffix(trimmed, `\`) {
		return "", ErrInvalid
	}
	for _, seg := range strings.FieldsFunc(trimmed, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return "", ErrInvalid
		}
	}
	cleaned := filepath.Clean(trimmed)
	base := filepath.Base(cleaned)
	if base == "" || base == "." || base == ".." || base == "/" || base == `\` {
		return "", ErrInvalid
	}
	return cleaned, nil
}

func resolveSQLiteFilePathFromDSN(dbPath string) (string, bool) {
	if dbPath == "" || dbPath == ":memory:" {
		return "", false
	}
	if !strings.HasPrefix(dbPath, "file:") {
		return dbPath, true
	}
	u, err := url.Parse(dbPath)
	if err != nil {
		return "", false
	}
	for _, m := range u.Query()["mode"] {
		if strings.EqualFold(m, "memory") {
			return "", false
		}
	}
	p := u.Path
	if p == "" {
		p = u.Opaque
	}
	if p == "" || p == ":memory:" {
		return "", false
	}
	return p, true
}

func evalPathWithParent(p string) string {
	dir, base := filepath.Split(p)
	if dir == "" {
		return p
	}
	if resolvedDir, err := filepath.EvalSymlinks(dir); err == nil {
		return filepath.Join(resolvedDir, base)
	}
	return p
}

func isActiveSQLitePath(dbPath, cleanDest string) bool {
	resolvedDB, ok := resolveSQLiteFilePathFromDSN(dbPath)
	if !ok {
		return false
	}
	absDB, err1 := filepath.Abs(resolvedDB)
	absDest, err2 := filepath.Abs(cleanDest)
	if err1 == nil && err2 == nil {
		canonDest := evalPathWithParent(absDest)
		for _, p := range []string{absDB, absDB + "-wal", absDB + "-shm", absDB + "-journal"} {
			if absDest == p || canonDest == evalPathWithParent(p) {
				return true
			}
			if dbInfo, e1 := os.Stat(p); e1 == nil {
				if destInfo, e2 := os.Lstat(absDest); e2 == nil && os.SameFile(dbInfo, destInfo) {
					return true
				}
			}
		}
	}
	return false
}

// BackupTo writes a consistent snapshot of the SQLite database using VACUUM INTO
// via a unique temporary file in the destination directory and atomic rename.
func (s *SQLiteStore) BackupTo(ctx context.Context, destPath string) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("%w: sqlite store not initialized", ErrInvalid)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	cleanDest, err := validateSQLiteFilePath(destPath)
	if err != nil {
		return fmt.Errorf("%w: invalid backup destination path", ErrInvalid)
	}
	if isActiveSQLitePath(s.dbPath, cleanDest) {
		return fmt.Errorf("%w: backup destination must not overwrite the active database", ErrInvalid)
	}
	if info, err := os.Lstat(cleanDest); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return fmt.Errorf("%w: backup destination must be a regular file", ErrInvalid)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	tmpPath := filepath.Join(filepath.Dir(cleanDest), "."+filepath.Base(cleanDest)+".tmp-"+hex.EncodeToString(rnd[:]))
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := s.db.ExecContext(ctx, `VACUUM INTO ?`, tmpPath); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, cleanDest); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// StripSettingFromSQLiteFile removes sensitive keys from the settings table of an exported SQLite backup file,
// overwriting freed B-tree pages with PRAGMA secure_delete = ON and compacting via VACUUM.
func StripSettingFromSQLiteFile(ctx context.Context, dbPath string, keys ...string) error {
	if len(keys) == 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	cleanPath, err := validateSQLiteFilePath(dbPath)
	if err != nil {
		return fmt.Errorf("%w: invalid sqlite file path", ErrInvalid)
	}
	info, err := os.Lstat(cleanPath)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fmt.Errorf("%w: sqlite file path must be a regular file", ErrInvalid)
	}
	dbPath = cleanPath
	tmpDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return err
	}
	defer tmpDB.Close()
	// Pin to a single connection so connection-scoped PRAGMA secure_delete applies to DELETE and VACUUM.
	tmpDB.SetMaxOpenConns(1)
	tmpDB.SetMaxIdleConns(1)
	if _, err := tmpDB.ExecContext(ctx, `PRAGMA busy_timeout = 5000;`); err != nil {
		return err
	}
	if _, err := tmpDB.ExecContext(ctx, `PRAGMA secure_delete = ON;`); err != nil {
		return err
	}
	tx, err := tmpDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, k := range keys {
		if _, err := tx.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, k); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if _, err := tmpDB.ExecContext(ctx, `VACUUM;`); err != nil {
		return err
	}
	// Truncate any WAL sidecar so deleted secret frames cannot linger in -wal.
	if _, err := tmpDB.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE);`); err != nil {
		return err
	}
	return nil
}

// IncrementQuotaIfUnderLimit atomically increments a numeric setting key if current value < limit.
// A limit <= 0 or a corrupt/negative stored value fails closed and never allows increments.
func (s *SQLiteStore) IncrementQuotaIfUnderLimit(ctx context.Context, key string, limit int) (int, bool, error) {
	if s == nil || s.db == nil {
		return 0, false, fmt.Errorf("%w: sqlite store not initialized", ErrInvalid)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if limit <= 0 {
		cur, err := s.GetSetting(ctx, key)
		if err != nil {
			return 0, false, err
		}
		v, _ := strconv.Atoi(strings.TrimSpace(cur))
		if v < 0 {
			v = 0
		}
		return v, false, nil
	}
	var next int
	var allowed bool
	err := s.runImmediateTx(ctx, func(ctx context.Context, conn *sql.Conn) error {
		var raw string
		err := conn.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&raw)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		cur := 0
		if err == nil && strings.TrimSpace(raw) != "" {
			parsed, convErr := strconv.Atoi(strings.TrimSpace(raw))
			if convErr != nil || parsed < 0 {
				next = limit
				allowed = false
				return fmt.Errorf("corrupt quota value for %q", key)
			}
			cur = parsed
		}
		if cur >= limit {
			next = cur
			allowed = false
			return nil
		}
		next = cur + 1
		if _, err := conn.ExecContext(ctx,
			`INSERT INTO settings(key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
			key, strconv.Itoa(next),
		); err != nil {
			next = cur
			allowed = false
			return err
		}
		allowed = true
		return nil
	})
	if err != nil {
		return next, false, err
	}
	return next, allowed, nil
}

// ReserveGlobalDailyCap atomically increments a daily global counter if under capLimit for day.
// A capLimit <= 0 or a negative stored counter for the active day fails closed.
func (s *SQLiteStore) ReserveGlobalDailyCap(ctx context.Context, key, day string, capLimit int) (bool, error) {
	if s == nil || s.db == nil {
		return false, fmt.Errorf("%w: sqlite store not initialized", ErrInvalid)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if capLimit <= 0 {
		return false, nil
	}
	var allowed bool
	err := s.runImmediateTx(ctx, func(ctx context.Context, conn *sql.Conn) error {
		var storedDay string
		var count int
		err := conn.QueryRowContext(ctx, `SELECT day, count FROM global_counters WHERE key = ?`, key).Scan(&storedDay, &count)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		if err == sql.ErrNoRows || storedDay != day {
			count = 0
		} else if count < 0 {
			return fmt.Errorf("corrupt daily counter value for %q", key)
		}
		if count >= capLimit {
			allowed = false
			return nil
		}
		if _, err := conn.ExecContext(ctx, `
			INSERT INTO global_counters(key, day, count) VALUES (?, ?, ?)
			ON CONFLICT(key) DO UPDATE SET day = excluded.day, count = excluded.count
		`, key, day, count+1); err != nil {
			return err
		}
		allowed = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return allowed, nil
}

// GetSetting retrieves a setting value by key.
func (s *SQLiteStore) GetSetting(ctx context.Context, key string) (string, error) {
	if s == nil || s.readDB == nil {
		return "", fmt.Errorf("%w: sqlite store not initialized", ErrInvalid)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var val string
	err := s.readDB.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&val)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return val, err
}

// SetSetting stores or updates a setting key/value pair.
func (s *SQLiteStore) SetSetting(ctx context.Context, key, value string) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("%w: sqlite store not initialized", ErrInvalid)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO settings(key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		key, value,
	)
	return err
}

// GetStats returns aggregate collection counters for the dashboard.
func (s *SQLiteStore) GetStats(ctx context.Context) (Stats, error) {
	var st Stats
	if s == nil || s.readDB == nil {
		return st, fmt.Errorf("%w: sqlite store not initialized", ErrInvalid)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return st, err
	}
	defer func() { _ = tx.Rollback() }()

	err = tx.QueryRowContext(ctx, `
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

	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM series`).Scan(&st.SeriesCount); err != nil {
		return st, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM locations`).Scan(&st.LocationsCount); err != nil {
		return st, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM scan_sessions WHERE status = 'reviewing'`).Scan(&st.PendingScans); err != nil {
		return st, err
	}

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

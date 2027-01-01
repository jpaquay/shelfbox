package db

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDBHardenR91_SQLiteBusyRetryAndEnsureWALModeEdges(t *testing.T) {
	t.Parallel()

	if isSQLiteBusyErr(nil) {
		t.Fatal("isSQLiteBusyErr(nil) = true, want false")
	}
	if isSQLiteBusyErr(errors.New("syntax error")) {
		t.Fatal("isSQLiteBusyErr(syntax error) = true, want false")
	}
	for _, msg := range []string{
		"database is locked (5) (SQLITE_BUSY)",
		"database table is locked (6)",
		"SQLITE_BUSY: retry",
	} {
		if !isSQLiteBusyErr(errors.New(msg)) {
			t.Errorf("isSQLiteBusyErr(%q) = false, want true", msg)
		}
	}

	// Succeeds after transient busy errors.
	var attempts atomic.Int32
	if err := retryOnSQLiteBusy(context.Background(), 2*time.Second, func() error {
		if attempts.Add(1) < 3 {
			return errors.New("database is locked (5) (SQLITE_BUSY)")
		}
		return nil
	}); err != nil {
		t.Fatalf("retryOnSQLiteBusy transient busy: %v", err)
	}
	if got := attempts.Load(); got != 3 {
		t.Fatalf("attempts = %d, want 3", got)
	}

	// Fails immediately on non-busy error without retrying.
	attempts.Store(0)
	sentinel := errors.New("disk full")
	if err := retryOnSQLiteBusy(context.Background(), 2*time.Second, func() error {
		attempts.Add(1)
		return sentinel
	}); !errors.Is(err, sentinel) || attempts.Load() != 1 {
		t.Fatalf("non-busy retry = (err=%v attempts=%d), want (sentinel, 1)", err, attempts.Load())
	}

	// Returns context error promptly when canceled during backoff.
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(15 * time.Millisecond)
		cancel()
	}()
	if err := retryOnSQLiteBusy(ctx, 5*time.Second, func() error {
		return errors.New("database is locked (5) (SQLITE_BUSY)")
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled retry err = %v, want context.Canceled", err)
	}

	// Returns last busy error when retry deadline expires.
	busyErr := errors.New("database is locked (5) (SQLITE_BUSY)")
	if err := retryOnSQLiteBusy(context.Background(), 20*time.Millisecond, func() error {
		return busyErr
	}); !errors.Is(err, busyErr) {
		t.Fatalf("expired deadline err = %v, want busyErr", err)
	}

	// ensureWALMode handles :memory:, fresh file DB, and already-WAL DB cleanly.
	memDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open memory sqlite: %v", err)
	}
	defer func() { _ = memDB.Close() }()
	if err := ensureWALMode(context.Background(), memDB); err != nil {
		t.Fatalf("ensureWALMode(:memory:): %v", err)
	}

	filePath := filepath.Join(t.TempDir(), "wal-check-r91.db")
	fileDB, err := sql.Open("sqlite", filePath)
	if err != nil {
		t.Fatalf("open file sqlite: %v", err)
	}
	defer func() { _ = fileDB.Close() }()
	fileDB.SetMaxOpenConns(1)
	if err := ensureWALMode(context.Background(), fileDB); err != nil {
		t.Fatalf("ensureWALMode(fresh file): %v", err)
	}
	if err := ensureWALMode(context.Background(), fileDB); err != nil {
		t.Fatalf("ensureWALMode(already WAL): %v", err)
	}
	var mode string
	if err := fileDB.QueryRowContext(context.Background(), "PRAGMA journal_mode;").Scan(&mode); err != nil || !strings.EqualFold(mode, "wal") {
		t.Fatalf("PRAGMA journal_mode = (%q, %v), want (wal, nil)", mode, err)
	}
}

func TestDBHardenR91_SQLiteMultiHandleConcurrentOpenQuotaAndCapRace(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "multi-handle-r91.db")

	const handles = 8
	stores := make([]*SQLiteStore, handles)
	var openWG sync.WaitGroup
	openWG.Add(handles)
	openStart := make(chan struct{})
	for i := 0; i < handles; i++ {
		go func(id int) {
			defer openWG.Done()
			<-openStart
			st, err := Open(ctx, dbPath)
			if err != nil {
				t.Errorf("handle %d Open fresh DB: %v", id, err)
				return
			}
			stores[id] = st
		}(i)
	}
	close(openStart)
	openWG.Wait()
	defer func() {
		for _, st := range stores {
			if st != nil {
				_ = st.Close()
			}
		}
	}()
	for i, st := range stores {
		if st == nil {
			t.Fatalf("handle %d failed to open", i)
		}
	}

	// Race separate SQLiteStore handles on read-then-write quota/daily-cap transactions.
	// With BEGIN IMMEDIATE + busy retry, SHARED->RESERVED upgrade deadlocks must never happen.
	const (
		quotaLimit = 6
		dailyLimit = 5
		opsPerH    = 4
	)
	var quotaAllowed, dailyAllowed atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i, st := range stores {
		wg.Add(1)
		go func(id int, store *SQLiteStore) {
			defer wg.Done()
			<-start
			for j := 0; j < opsPerH; j++ {
				if _, ok, err := store.IncrementQuotaIfUnderLimit(ctx, "quota_r91", quotaLimit); err != nil {
					t.Errorf("handle %d op %d IncrementQuotaIfUnderLimit: %v", id, j, err)
					return
				} else if ok {
					quotaAllowed.Add(1)
				}
				if ok, err := store.ReserveGlobalDailyCap(ctx, "daily_r91", "2027-01-01", dailyLimit); err != nil {
					t.Errorf("handle %d op %d ReserveGlobalDailyCap: %v", id, j, err)
					return
				} else if ok {
					dailyAllowed.Add(1)
				}
			}
		}(i, st)
	}
	close(start)
	wg.Wait()

	if got := quotaAllowed.Load(); got != quotaLimit {
		t.Fatalf("quotaAllowed = %d, want %d", got, quotaLimit)
	}
	if got := dailyAllowed.Load(); got != dailyLimit {
		t.Fatalf("dailyAllowed = %d, want %d", got, dailyLimit)
	}
}

func TestDBHardenR91_FirestoreAuthOrderingAndEmptyBatchGuards(t *testing.T) {
	t.Parallel()

	emptyFS := &FirestoreStore{cache: make(map[string]*fsUserSnapshot)}
	unauthCtx := context.Background()
	badTenantCtx := WithUserID(context.Background(), "bad/tenant")
	tenantCtx := WithUserID(context.Background(), "tenant-r91")

	// ConfirmScanCandidatesBatch must enforce auth/tenant/sessionID checks even on empty slice.
	if err := emptyFS.ConfirmScanCandidatesBatch(unauthCtx, "sess-ok", nil); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("unauth empty ConfirmScanCandidatesBatch err = %v, want ErrUnauthorized", err)
	}
	if err := emptyFS.ConfirmScanCandidatesBatch(badTenantCtx, "sess-ok", nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("badTenant empty ConfirmScanCandidatesBatch err = %v, want ErrInvalid", err)
	}
	if err := emptyFS.ConfirmScanCandidatesBatch(tenantCtx, "bad/sess", nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("badSession empty ConfirmScanCandidatesBatch err = %v, want ErrInvalid", err)
	}
	if err := emptyFS.ConfirmScanCandidatesBatch(tenantCtx, "sess-ok", nil); err != nil {
		t.Fatalf("valid empty ConfirmScanCandidatesBatch err = %v, want nil", err)
	}

	// IncrementQuotaIfUnderLimit rejects invalid doc keys before touching client (R76 contract),
	// and rejects unauthenticated/invalid tenants when limit <= 0.
	if _, _, err := emptyFS.IncrementQuotaIfUnderLimit(unauthCtx, "ok-key", 0); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("unauth IncrementQuotaIfUnderLimit(limit=0) err = %v, want ErrUnauthorized", err)
	}
	if _, _, err := emptyFS.IncrementQuotaIfUnderLimit(badTenantCtx, "ok-key", 0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("badTenant IncrementQuotaIfUnderLimit(limit=0) err = %v, want ErrInvalid", err)
	}
	if _, _, err := emptyFS.IncrementQuotaIfUnderLimit(tenantCtx, "bad/key", 5); !errors.Is(err, ErrInvalid) {
		t.Fatalf("badKey IncrementQuotaIfUnderLimit(limit=5) err = %v, want ErrInvalid", err)
	}
}

func TestDBHardenR91_SanitizeCatalogCacheEntryPointerIsolationRace(t *testing.T) {
	t.Parallel()

	year := 2025
	pages := 240
	src := CatalogCacheEntry{
		ISBN13:        "978-2-0000-0001-2",
		Language:      "en",
		PublishedYear: &year,
		PageCount:     &pages,
	}

	const workers = 20
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(id int) {
			defer wg.Done()
			got, key := sanitizeCatalogCacheEntry(src)
			if key != "9782000000012_en" {
				t.Errorf("worker %d key = %q, want 9782000000012_en", id, key)
				return
			}
			if got.PublishedYear == nil || got.PageCount == nil {
				t.Errorf("worker %d unexpected nil pointers", id)
				return
			}
			*got.PublishedYear = 1900 + id
			*got.PageCount = id
		}(i)
	}
	wg.Wait()

	if year != 2025 || pages != 240 {
		t.Fatalf("source pointers mutated: year=%d pages=%d, want 2025/240", year, pages)
	}
}

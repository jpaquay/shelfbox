package db

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDBHardenR139_IncrementalMigrationsAndNilStoreGuards(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Nil *SQLiteStore receiver must fail closed across methods.
	var nilStore *SQLiteStore
	if err := nilStore.Close(); err != nil {
		t.Fatalf("nilStore.Close() = %v, want nil", err)
	}
	if err := nilStore.Ping(ctx); !errors.Is(err, ErrInvalid) {
		t.Fatalf("nilStore.Ping = %v, want ErrInvalid", err)
	}
	if _, err := nilStore.GetSetting(ctx, "k"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("nilStore.GetSetting = %v, want ErrInvalid", err)
	}
	if err := nilStore.SetSetting(ctx, "k", "v"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("nilStore.SetSetting = %v, want ErrInvalid", err)
	}
	if _, err := nilStore.GetStats(ctx); !errors.Is(err, ErrInvalid) {
		t.Fatalf("nilStore.GetStats = %v, want ErrInvalid", err)
	}
	if err := nilStore.BackupTo(ctx, filepath.Join(t.TempDir(), "b.db")); !errors.Is(err, ErrInvalid) {
		t.Fatalf("nilStore.BackupTo = %v, want ErrInvalid", err)
	}
	if _, ok, err := nilStore.IncrementQuotaIfUnderLimit(ctx, "q", 5); !errors.Is(err, ErrInvalid) || ok {
		t.Fatalf("nilStore.IncrementQuotaIfUnderLimit = (%v, %v)", ok, err)
	}
	if ok, err := nilStore.ReserveGlobalDailyCap(ctx, "c", "2027-01-02", 5); !errors.Is(err, ErrInvalid) || ok {
		t.Fatalf("nilStore.ReserveGlobalDailyCap = (%v, %v)", ok, err)
	}
	if _, err := nilStore.BulkImportItems(ctx, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("nilStore.BulkImportItems = %v, want ErrInvalid", err)
	}

	// Open with canceled context must fail fast.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := Open(canceled, filepath.Join(t.TempDir(), "c.db")); !errors.Is(err, context.Canceled) {
		t.Fatalf("Open(canceled) = %v, want context.Canceled", err)
	}
	if err := StripSettingFromSQLiteFile(canceled, filepath.Join(t.TempDir(), "c.db"), "k"); !errors.Is(err, context.Canceled) {
		t.Fatalf("StripSettingFromSQLiteFile(canceled) = %v, want context.Canceled", err)
	}
	// StripSettingFromSQLiteFile with no keys is a safe no-op.
	if err := StripSettingFromSQLiteFile(ctx, "" /* empty keys */); err != nil {
		t.Fatalf("StripSettingFromSQLiteFile(no keys) = %v, want nil", err)
	}

	// Build a legacy v1 SQLite database and verify incremental upgrade to v4 preserves existing data.
	legacyPath := filepath.Join(t.TempDir(), "legacy-v1.db")
	rawDB, err := sql.Open("sqlite", legacyPath)
	if err != nil {
		t.Fatalf("sql.Open legacy: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, migration001); err != nil {
		_ = rawDB.Close()
		t.Fatalf("exec migration001: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at) VALUES (1, '2027-01-01T00:00:00Z')`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("insert v1 migration: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO settings(key, value) VALUES ('legacy_keep', 'ok-r139')`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("insert legacy setting: %v", err)
	}
	// Pre-add triage_json without recording v2 to verify idempotent ALTER guard.
	if _, err := rawDB.ExecContext(ctx, `ALTER TABLE scan_sessions ADD COLUMN triage_json TEXT NOT NULL DEFAULT ''`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("pre-add triage_json: %v", err)
	}
	_ = rawDB.Close()

	migrated, err := Open(ctx, legacyPath)
	if err != nil {
		t.Fatalf("Open legacy-v1: %v", err)
	}
	defer migrated.Close()
	if got, err := migrated.GetSetting(ctx, "legacy_keep"); err != nil || got != "ok-r139" {
		t.Fatalf("legacy setting lost after migrate: (%q, %v)", got, err)
	}
	if ok, err := migrated.ReserveGlobalDailyCap(ctx, "migrated_cap", "2027-01-02", 2); err != nil || !ok {
		t.Fatalf("global_counters missing after migrate: (%v, %v)", ok, err)
	}

	var maxVer int
	if err := migrated.readDB.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&maxVer); err != nil || maxVer != 4 {
		t.Fatalf("schema_migrations MAX(version) = (%d, %v), want 4", maxVer, err)
	}
}

func TestDBHardenR139_BusyRetryQuotaRolloverAndGetStats(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// isSQLiteBusyErr matching rules.
	if isSQLiteBusyErr(nil) {
		t.Fatal("nil error must not be busy")
	}
	if isSQLiteBusyErr(errors.New("permission denied")) {
		t.Fatal("unrelated error must not be busy")
	}
	for _, msg := range []string{"SQLITE_BUSY: locked", "database is locked", "database table is locked"} {
		if !isSQLiteBusyErr(errors.New(msg)) {
			t.Errorf("expected busy match for %q", msg)
		}
	}

	// retryOnSQLiteBusy retries transient busy errors and aborts immediately on non-busy errors.
	var attempts int
	err := retryOnSQLiteBusy(ctx, time.Second, func() error {
		attempts++
		if attempts < 3 {
			return errors.New("database is locked")
		}
		return nil
	})
	if err != nil || attempts != 3 {
		t.Fatalf("retry transient = (err=%v, attempts=%d), want (nil, 3)", err, attempts)
	}

	nonBusy := errors.New("syntax error")
	attempts = 0
	if err := retryOnSQLiteBusy(ctx, time.Second, func() error {
		attempts++
		return nonBusy
	}); !errors.Is(err, nonBusy) || attempts != 1 {
		t.Fatalf("retry non-busy = (err=%v, attempts=%d), want (syntax error, 1)", err, attempts)
	}

	// retryOnSQLiteBusy respects context cancellation while waiting on backoff.
	waitCtx, waitCancel := context.WithTimeout(ctx, 15*time.Millisecond)
	defer waitCancel()
	if err := retryOnSQLiteBusy(waitCtx, 5*time.Second, func() error {
		return errors.New("database is locked")
	}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("retry deadline = %v, want DeadlineExceeded", err)
	}

	store, err := Open(ctx, filepath.Join(t.TempDir(), "stats-r139.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	// Quota edge cases: corrupt string, whitespace-only, negative limit with corrupt value.
	if err := store.SetSetting(ctx, "q_alpha", "not-a-number"); err != nil {
		t.Fatalf("SetSetting q_alpha: %v", err)
	}
	if _, ok, err := store.IncrementQuotaIfUnderLimit(ctx, "q_alpha", 3); err == nil || ok {
		t.Fatalf("corrupt quota must fail closed: ok=%v err=%v", ok, err)
	}
	if v, ok, err := store.IncrementQuotaIfUnderLimit(ctx, "q_alpha", -2); err != nil || ok || v != 0 {
		t.Fatalf("negative limit with corrupt value = (v=%d, ok=%v, err=%v)", v, ok, err)
	}
	if err := store.SetSetting(ctx, "q_ws", "   "); err != nil {
		t.Fatalf("SetSetting q_ws: %v", err)
	}
	if v, ok, err := store.IncrementQuotaIfUnderLimit(ctx, "q_ws", 2); err != nil || !ok || v != 1 {
		t.Fatalf("whitespace quota = (v=%d, ok=%v, err=%v), want (1, true, nil)", v, ok, err)
	}

	// Global daily cap: negative counter fails closed on same day, resets on day rollover.
	if _, err := store.db.ExecContext(ctx, `INSERT INTO global_counters(key, day, count) VALUES ('cap_neg', '2027-01-02', -5)`); err != nil {
		t.Fatalf("seed negative counter: %v", err)
	}
	if ok, err := store.ReserveGlobalDailyCap(ctx, "cap_neg", "2027-01-02", 2); err == nil || ok {
		t.Fatalf("negative counter on same day must fail closed: ok=%v err=%v", ok, err)
	}
	if ok, err := store.ReserveGlobalDailyCap(ctx, "cap_neg", "2027-01-03", 2); err != nil || !ok {
		t.Fatalf("negative counter on rollover day must reset and succeed: ok=%v err=%v", ok, err)
	}

	// GetStats aggregates accurately across books, comics, manga, loans, wishlist, and pending scans.
	if _, err := store.CreateItem(ctx, ItemInput{Title: "Book One", ItemType: "book", ReadingStatus: "unread", LoanedTo: "borrower-a"}); err != nil {
		t.Fatalf("CreateItem book: %v", err)
	}
	if _, err := store.CreateItem(ctx, ItemInput{Title: "Manga One", ItemType: "manga", ReadingStatus: "read", Summary: "sum"}); err != nil {
		t.Fatalf("CreateItem manga: %v", err)
	}
	if _, err := store.CreateItem(ctx, ItemInput{Title: "Wish One", ItemType: "comic", ReadingStatus: "wishlist"}); err != nil {
		t.Fatalf("CreateItem wishlist: %v", err)
	}
	st, err := store.GetStats(ctx)
	if err != nil {
		t.Fatalf("GetStats: %v", err)
	}
	if st.TotalItems != 3 || st.BooksCount != 1 || st.ComicsCount != 1 || st.LoanedCount != 1 || st.WishlistCount != 1 || st.MissingCovers != 2 || st.MissingSummaries != 1 {
		t.Fatalf("unexpected Stats: %+v", st)
	}
}

func TestDBHardenR139_HelpersCyclesUTF8AndBulkImportRace(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// boundedSearchTerms must not leave invalid UTF-8 when truncating past 200 bytes.
	longUTF8 := strings.Repeat("é", 120) // 240 bytes
	terms := boundedSearchTerms(longUTF8 + ` "quoted" ` + "\x00\x7f")
	if len(terms) == 0 || !strings.HasPrefix(terms[0], "é") {
		t.Fatalf("boundedSearchTerms UTF-8 failed: %+v", terms)
	}
	// >4 tokens drop 1-rune tokens; <=4 tokens retain them; cap at maxSearchQueryTokens.
	if got := boundedSearchTerms("a b c d"); len(got) != 4 {
		t.Fatalf("expected 4 single-rune tokens retained, got %v", got)
	}
	if got := boundedSearchTerms("alpha beta gamma delta x"); len(got) != 4 {
		t.Fatalf("expected 1-rune token dropped when >4 fields, got %v", got)
	}
	many := "t01 t02 t03 t04 t05 t06 t07 t08 t09 t10 t11 t12 t13 t14 t15"
	if got := boundedSearchTerms(many); len(got) != maxSearchQueryTokens {
		t.Fatalf("expected %d capped tokens, got %d", maxSearchQueryTokens, len(got))
	}
	if got := sanitizeFTSQuery(`   !!!   ""  `); got != "" {
		t.Fatalf("punctuation-only FTS query = %q, want empty", got)
	}

	// buildLocationTree & collectSubtreeIDs must handle cycles and missing parents safely.
	cyclic := []Location{
		{ID: "a", Name: "Alpha", ParentID: "b", DirectCount: 2},
		{ID: "b", Name: "Beta", ParentID: "a", DirectCount: 3},
		{ID: "c", Name: "Gamma", ParentID: "missing", DirectCount: 1},
	}
	tree := buildLocationTree(cyclic)
	if len(tree) != 3 {
		t.Fatalf("buildLocationTree len = %d, want 3", len(tree))
	}
	sub, ok := collectSubtreeIDs(cyclic, "a")
	if !ok || len(sub) != 2 {
		t.Fatalf("collectSubtreeIDs(cycle) = (%v, %v), want 2 nodes", sub, ok)
	}
	if _, ok := collectSubtreeIDs(cyclic, "nope"); ok {
		t.Fatal("collectSubtreeIDs(missing) must return false")
	}

	// computeSeriesMetrics ignores NaN/Inf/fractional/oversized volumes and skips MissingVolumes above 500.
	nan := math.NaN()
	inf := math.Inf(1)
	frac := 1.5
	v1 := 1.0
	v3 := 3.0
	exp := 4
	sr := &Series{ExpectedTotal: &exp}
	computeSeriesMetrics(sr, []Item{
		{ID: "1", VolumeNumSort: &nan},
		{ID: "2", VolumeNumSort: &inf},
		{ID: "3", VolumeNumSort: &frac},
		{ID: "4", VolumeNumSort: &v1},
		{ID: "5", VolumeNumSort: &v3, ReadingStatus: "wishlist"},
	}, false)
	if len(sr.OwnedVolumes) != 1 || sr.OwnedVolumes[0] != 1 || len(sr.WishlistVolumes) != 1 || sr.WishlistVolumes[0] != 3 {
		t.Fatalf("unexpected series volumes: %+v", sr)
	}
	if len(sr.MissingVolumes) != 3 || sr.MissingVolumes[0] != 2 || sr.MissingVolumes[2] != 4 {
		t.Fatalf("unexpected missing volumes: %+v", sr.MissingVolumes)
	}
	bigExp := 501
	srBig := &Series{ExpectedTotal: &bigExp}
	computeSeriesMetrics(srBig, nil, false)
	if len(srBig.MissingVolumes) != 0 {
		t.Fatalf("expected MissingVolumes skipped when upper > 500, got len=%d", len(srBig.MissingVolumes))
	}

	// sortItems with NaN/Inf VolumeNumSort and nil PublishedYear.
	y2024 := 2024
	items := []Item{
		{ID: "i1", Title: "B", VolumeNumSort: &nan, CreatedAt: "2027-01-01", UpdatedAt: "2027-01-01"},
		{ID: "i2", Title: "A", VolumeNumSort: &v1, PublishedYear: &y2024, CreatedAt: "2027-01-02", UpdatedAt: "2027-01-02"},
		{ID: "i3", Title: "C", VolumeNumSort: &inf, CreatedAt: "2027-01-03", UpdatedAt: "2027-01-03"},
	}
	sortItems(items, "series_asc")
	sortItems(items, "year_desc")
	if items[0].ID != "i2" {
		t.Fatalf("year_desc expected i2 first, got %s", items[0].ID)
	}
	sortItems(items, "created_desc")
	if items[0].ID != "i3" {
		t.Fatalf("created_desc expected i3 first, got %s", items[0].ID)
	}

	// parseVolumeSort ignores special/omnibus keywords and ranges.
	for _, special := range []string{"HS 1", "Hors-série 2", "Spécial 3", "Intégrale 1", "Omnibus 2", "Coffret 1", "1-2", "1/2"} {
		if parseVolumeSort(special) != nil {
			t.Errorf("parseVolumeSort(%q) should return nil", special)
		}
	}

	// SQLite BulkImportItems validation, publisher backfill, fallback line/title, rating clamp, and reversed ISBN dedup.
	store, err := Open(ctx, filepath.Join(t.TempDir(), "import-r139.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	// Exceeding MaxBulkImportRows fails with ErrInvalid.
	if _, err := store.BulkImportItems(ctx, make([]ImportItemRow, MaxBulkImportRows+1)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("oversized BulkImportItems = %v, want ErrInvalid", err)
	}
	// Empty slice returns empty result cleanly.
	if emptyRes, err := store.BulkImportItems(ctx, nil); err != nil || emptyRes.Summary.Total != 0 {
		t.Fatalf("empty BulkImportItems = (%+v, %v)", emptyRes, err)
	}

	const validISBN10 = "0306406152"
	const validISBN13 = "9780306406157"
	res, err := store.BulkImportItems(ctx, []ImportItemRow{
		{Line: 0, Input: ItemInput{ISBN10: validISBN13, Title: "", SeriesName: "Saga R139", Rating: 9}},                   // reversed ISBN, blank title, fallback line=1
		{Line: 2, Input: ItemInput{ISBN13: validISBN10, Title: "Dup Reversed"}},                                           // duplicate via reversed ISBN10->ISBN13
		{Line: 3, Input: ItemInput{Title: "Series Backfill", SeriesName: "saga r139", Publisher: "Pub R139", Rating: -3}}, // backfills series publisher
		{Line: 4, Input: ItemInput{Title: "Bad Loc", LocationID: "no-such-loc"}},                                          // invalid location_id
		{Line: 5, Input: ItemInput{Title: "Bad Cand", ScanCandidateID: "no-such-cand"}},                                   // invalid scan_candidate_id
		{Line: 6, Input: ItemInput{Title: "Bad Cover", CoverSourceURL: "https:opaque"}},                                   // opaque URL rejected
		{Line: 7, Input: ItemInput{ISBN10: validISBN10, ISBN13: "9780140449136", Title: "Mismatch"}},                      // mismatched pair rejected
	})
	if err != nil {
		t.Fatalf("BulkImportItems: %v", err)
	}
	if res.Summary.Created != 2 || res.Summary.DuplicateSkipped != 1 || res.Summary.Invalid != 4 {
		t.Fatalf("unexpected bulk summary: %+v", res.Summary)
	}
	if res.Results[0].Line != 1 || res.Results[0].Title != "ISBN "+validISBN13 {
		t.Fatalf("unexpected fallback line/title: %+v", res.Results[0])
	}

	// Firestore BulkImportItems offline via snapshotLoader + bulkImportWriter.
	fs := &FirestoreStore{
		snapshotLoader: func(_ context.Context, _ string) (*fsUserSnapshot, error) {
			return &fsUserSnapshot{locations: []fsLocationDoc{{ID: "loc-1"}}}, nil
		},
		bulkImportWriter: func(_ context.Context, _ string, doc fsItemDoc) error {
			if doc.Title == "Conflict Row" {
				return ErrConflict
			}
			return nil
		},
	}
	if _, err := fs.BulkImportItems(ctx, []ImportItemRow{{Input: ItemInput{Title: "No UID"}}}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("Firestore BulkImportItems without UID = %v, want ErrUnauthorized", err)
	}
	fsCtx := WithUserID(ctx, "user-r139")
	fsRes, err := fs.BulkImportItems(fsCtx, []ImportItemRow{
		{Input: ItemInput{Title: "OK Row", LocationID: "loc-1"}},
		{Input: ItemInput{Title: "Conflict Row", LocationID: "loc-1"}},
		{Input: ItemInput{Title: "Bad Loc", LocationID: "missing"}},
	})
	if err != nil {
		t.Fatalf("Firestore BulkImportItems: %v", err)
	}
	if fsRes.Summary.Created != 1 || fsRes.Summary.DuplicateSkipped != 1 || fsRes.Summary.Invalid != 1 {
		t.Fatalf("unexpected Firestore bulk summary: %+v", fsRes.Summary)
	}

	// Concurrent -race exercise on SQLite quotas, stats, and pure helpers.
	var quotaWins atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 5 {
				if _, ok, err := store.IncrementQuotaIfUnderLimit(ctx, "r139_race_q", 5); err != nil {
					t.Errorf("concurrent quota error: %v", err)
					return
				} else if ok {
					quotaWins.Add(1)
				}
				_, _ = store.GetStats(ctx)
				_ = boundedSearchTerms(longUTF8)
				_ = buildLocationTree(append([]Location(nil), cyclic...))
				_ = sanitizeFTSQuery("alpha beta gamma delta x")
			}
		}()
	}
	wg.Wait()
	if got := quotaWins.Load(); got != 5 {
		t.Fatalf("quotaWins = %d, want 5", got)
	}
}

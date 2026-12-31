package db

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func openBenchCovSQLite(t testing.TB) *SQLiteStore {
	t.Helper()
	st, err := Open(context.Background(), filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestFirestoreBulkImportErrorAndEdgePaths(t *testing.T) {
	ctx := WithUserID(context.Background(), "u-edge")
	emptyStore := &FirestoreStore{cache: make(map[string]*fsUserSnapshot)}

	// Exceeds max rows.
	tooMany := make([]ImportItemRow, MaxBulkImportRows+1)
	if _, err := emptyStore.BulkImportItems(ctx, tooMany); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for >MaxBulkImportRows, got %v", err)
	}

	// Missing UID.
	if _, err := emptyStore.BulkImportItems(context.Background(), []ImportItemRow{{Line: 1}}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized for missing UID, got %v", err)
	}

	// Invalid tenant UID.
	badUIDCtx := WithUserID(context.Background(), "bad/uid")
	if _, err := emptyStore.BulkImportItems(badUIDCtx, []ImportItemRow{{Line: 1}}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for bad tenant UID, got %v", err)
	}

	// Empty rows short-circuits without snapshot load.
	emptyRes, err := emptyStore.BulkImportItems(ctx, nil)
	if err != nil || len(emptyRes.Results) != 0 || emptyRes.Summary.Total != 0 {
		t.Fatalf("expected empty result for nil rows, got (%+v, %v)", emptyRes, err)
	}

	// Snapshot loader error propagates.
	snapBoom := errors.New("snapshot boom")
	failSnapStore := &FirestoreStore{
		cache: make(map[string]*fsUserSnapshot),
		snapshotLoader: func(_ context.Context, _ string) (*fsUserSnapshot, error) {
			return nil, snapBoom
		},
	}
	if _, err := failSnapStore.BulkImportItems(ctx, []ImportItemRow{{Line: 1, Input: ItemInput{Title: "A"}}}); !errors.Is(err, snapBoom) {
		t.Fatalf("expected snapshot error, got %v", err)
	}

	// Pre-canceled context before loop.
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	okSnapStore := &FirestoreStore{
		cache: make(map[string]*fsUserSnapshot),
		snapshotLoader: func(_ context.Context, _ string) (*fsUserSnapshot, error) {
			return &fsUserSnapshot{
				items:     []fsItemDoc{{ID: "existing-1", ISBN13: "9780306406157"}},
				locations: []fsLocationDoc{{ID: "loc-1", Name: "Shelf"}},
				labels:    []fsLabelDoc{{ID: "lbl-1", Name: "Fav"}},
				series:    []fsSeriesDoc{{ID: "ser-1", Name: "Asterix", NameLower: "asterix"}},
				fetchedAt: time.Now(),
			}, nil
		},
		bulkImportWriter: func(_ context.Context, _ string, _ fsItemDoc) error {
			return nil
		},
	}
	if _, err := okSnapStore.BulkImportItems(cancelCtx, []ImportItemRow{{Line: 1, Input: ItemInput{Title: "A"}}}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	// All duplicate / invalid rows -> len(writes)==0 returns cleanly.
	dupOnlyRes, err := okSnapStore.BulkImportItems(ctx, []ImportItemRow{
		{Line: 1, Input: ItemInput{Title: "Dup Existing", ISBN13: "9780306406157"}},
		{Line: 2, Input: ItemInput{Title: ""}},
	})
	if err != nil {
		t.Fatalf("dup-only BulkImportItems: %v", err)
	}
	if dupOnlyRes.Summary.DuplicateSkipped != 1 || dupOnlyRes.Summary.Invalid != 1 || dupOnlyRes.Summary.Created != 0 {
		t.Fatalf("unexpected dup-only summary: %+v", dupOnlyRes.Summary)
	}

	// Intra-batch duplicate + ErrConflict from writer converted to DuplicateSkipped.
	writeCalls := 0
	conflictStore := &FirestoreStore{
		cache: make(map[string]*fsUserSnapshot),
		snapshotLoader: func(_ context.Context, _ string) (*fsUserSnapshot, error) {
			return &fsUserSnapshot{
				items:     []fsItemDoc{{ID: "existing-1", ISBN13: "9780306406157"}},
				locations: []fsLocationDoc{{ID: "loc-1", Name: "Shelf"}},
				labels:    []fsLabelDoc{{ID: "lbl-1", Name: "Fav"}},
				fetchedAt: time.Now(),
			}, nil
		},
		bulkImportWriter: func(_ context.Context, _ string, doc fsItemDoc) error {
			writeCalls++
			if doc.ISBN10 == "0306406152" || doc.Title == "Conflict Row" {
				return ErrConflict
			}
			return nil
		},
	}
	res, err := conflictStore.BulkImportItems(ctx, []ImportItemRow{
		{Line: 1, Input: ItemInput{Title: "Existing Dup", ISBN13: "9780306406157"}},
		{Line: 2, Input: ItemInput{Title: "Fresh 1", ISBN13: "9780140449136", LocationID: "loc-1", LabelIDs: []string{"lbl-1"}}},
		{Line: 3, Input: ItemInput{Title: "Batch Dup", ISBN13: "9780140449136"}},
		{Line: 4, Input: ItemInput{Title: "Conflict Row", LocationID: "loc-1"}},
	})
	if err != nil {
		t.Fatalf("conflict BulkImportItems: %v", err)
	}
	if writeCalls != 2 {
		t.Fatalf("expected 2 writer calls, got %d", writeCalls)
	}
	if res.Summary.Created != 1 || res.Summary.DuplicateSkipped != 3 {
		t.Fatalf("expected 1 created / 3 dup skipped, got %+v", res.Summary)
	}

	// Non-conflict writer error propagates.
	writeBoom := errors.New("write boom")
	errWriterStore := &FirestoreStore{
		cache: make(map[string]*fsUserSnapshot),
		snapshotLoader: func(_ context.Context, _ string) (*fsUserSnapshot, error) {
			return &fsUserSnapshot{fetchedAt: time.Now()}, nil
		},
		bulkImportWriter: func(_ context.Context, _ string, _ fsItemDoc) error {
			return writeBoom
		},
	}
	if _, err := errWriterStore.BulkImportItems(ctx, []ImportItemRow{{Line: 1, Input: ItemInput{Title: "Fail"}}}); !errors.Is(err, writeBoom) {
		t.Fatalf("expected write error, got %v", err)
	}
}

func TestSQLiteBulkImportErrorAndEdgePaths(t *testing.T) {
	ctx := context.Background()
	st := openBenchCovSQLite(t)

	// Exceeds max rows.
	if _, err := st.BulkImportItems(ctx, make([]ImportItemRow, MaxBulkImportRows+1)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for >MaxBulkImportRows, got %v", err)
	}
	// Empty input.
	if res, err := st.BulkImportItems(ctx, nil); err != nil || res.Summary.Total != 0 {
		t.Fatalf("expected empty result, got (%+v, %v)", res, err)
	}

	loc, err := st.CreateLocation(ctx, "Main Shelf", "", "")
	if err != nil {
		t.Fatalf("CreateLocation: %v", err)
	}
	lbl, err := st.CreateLabel(ctx, "Favorites", "#ff0000")
	if err != nil {
		t.Fatalf("CreateLabel: %v", err)
	}

	// First batch creates a series without publisher, plus a book with ISBN.
	res1, err := st.BulkImportItems(ctx, []ImportItemRow{
		{Line: 1, Input: ItemInput{Title: "Vol 1", SeriesName: "Tintin", VolumeNumber: "1", ISBN13: "9780306406157", LocationID: loc.ID, LabelIDs: []string{lbl.ID}}},
		{Line: 2, Input: ItemInput{Title: "Bad ScanRef", ScanCandidateID: "does-not-exist"}},
		{Line: 3, Input: ItemInput{Title: "Bad Loc", LocationID: "missing-loc"}},
		{Line: 4, Input: ItemInput{Title: "Bad Label", LabelIDs: []string{"missing-lbl"}}},
	})
	if err != nil {
		t.Fatalf("BulkImportItems batch 1: %v", err)
	}
	if res1.Summary.Created != 1 || res1.Summary.Invalid != 3 {
		t.Fatalf("unexpected batch 1 summary: %+v", res1.Summary)
	}

	// Second batch skips duplicate ISBN and backfills publisher on existing series.
	res2, err := st.BulkImportItems(ctx, []ImportItemRow{
		{Line: 1, Input: ItemInput{Title: "Vol 1 Dup", ISBN13: "9780306406157"}},
		{Line: 2, Input: ItemInput{Title: "Vol 2", SeriesName: "Tintin", VolumeNumber: "2", Publisher: "Casterman"}},
	})
	if err != nil {
		t.Fatalf("BulkImportItems batch 2: %v", err)
	}
	if res2.Summary.Created != 1 || res2.Summary.DuplicateSkipped != 1 {
		t.Fatalf("unexpected batch 2 summary: %+v", res2.Summary)
	}
	seriesList, err := st.ListSeries(ctx)
	if err != nil || len(seriesList) != 1 || seriesList[0].Publisher != "Casterman" {
		t.Fatalf("expected Tintin series publisher backfilled to Casterman, got (%+v, %v)", seriesList, err)
	}
}

func TestSQLiteBackupToAndStripErrorPaths(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	// Uninitialized store.
	var nilStore *SQLiteStore
	if err := nilStore.BackupTo(ctx, filepath.Join(tmp, "out.db")); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for nil store, got %v", err)
	}

	st := openBenchCovSQLite(t)
	if err := st.SetSetting(ctx, "secret_key", "dummy-value-not-a-secret"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	if err := st.SetSetting(ctx, "keep_key", "preserved"); err != nil {
		t.Fatalf("SetSetting keep_key: %v", err)
	}

	// Invalid destination path.
	if err := st.BackupTo(ctx, "bad\x00path.db"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for NUL path, got %v", err)
	}

	// Destination is a directory (non-regular).
	dirDest := filepath.Join(tmp, "adir")
	if err := os.Mkdir(dirDest, 0o700); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if err := st.BackupTo(ctx, dirDest); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for directory backup dest, got %v", err)
	}

	// Destination is a symlink.
	targetFile := filepath.Join(tmp, "target.db")
	if err := os.WriteFile(targetFile, nil, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	symDest := filepath.Join(tmp, "link.db")
	if err := os.Symlink(targetFile, symDest); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	if err := st.BackupTo(ctx, symDest); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for symlink backup dest, got %v", err)
	}

	// StripSettingFromSQLiteFile edge cases.
	if err := StripSettingFromSQLiteFile(ctx, targetFile); err != nil {
		t.Fatalf("expected no-op for zero keys, got %v", err)
	}
	if err := StripSettingFromSQLiteFile(ctx, "bad\x00.db", "k"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for NUL strip path, got %v", err)
	}
	if err := StripSettingFromSQLiteFile(ctx, filepath.Join(tmp, "missing.db"), "k"); err == nil {
		t.Fatal("expected error for missing strip file")
	}
	if err := StripSettingFromSQLiteFile(ctx, symDest, "k"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for symlink strip file, got %v", err)
	}
	if err := StripSettingFromSQLiteFile(ctx, dirDest, "k"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for directory strip file, got %v", err)
	}

	// Valid backup + strip round-trip.
	backupPath := filepath.Join(tmp, "backup.db")
	if err := st.BackupTo(ctx, backupPath); err != nil {
		t.Fatalf("BackupTo: %v", err)
	}
	if err := StripSettingFromSQLiteFile(ctx, backupPath, "secret_key"); err != nil {
		t.Fatalf("StripSettingFromSQLiteFile: %v", err)
	}
	reopened, err := Open(ctx, backupPath)
	if err != nil {
		t.Fatalf("Open backup: %v", err)
	}
	defer reopened.Close()
	if got, err := reopened.GetSetting(ctx, "secret_key"); err != nil || got != "" {
		t.Fatalf("expected stripped key empty, got (%q, %v)", got, err)
	}
	if got, err := reopened.GetSetting(ctx, "keep_key"); err != nil || got != "preserved" {
		t.Fatalf("expected preserved key, got (%q, %v)", got, err)
	}
}

func TestSQLiteQuotaCapAndStatsEdgePaths(t *testing.T) {
	ctx := context.Background()
	st := openBenchCovSQLite(t)

	// limit <= 0 clamps negative value to 0 and denies.
	if err := st.SetSetting(ctx, "q1", "-5"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	if v, ok, err := st.IncrementQuotaIfUnderLimit(ctx, "q1", 0); err != nil || ok || v != 0 {
		t.Fatalf("expected (0, false, nil) for limit=0 negative, got (%d, %v, %v)", v, ok, err)
	}

	// Corrupt stored quota fails closed.
	if err := st.SetSetting(ctx, "qbad", "not-a-number"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	if _, ok, err := st.IncrementQuotaIfUnderLimit(ctx, "qbad", 3); err == nil || ok {
		t.Fatalf("expected error for corrupt quota, got ok=%v err=%v", ok, err)
	}

	// Normal increment up to limit, then deny.
	if v, ok, err := st.IncrementQuotaIfUnderLimit(ctx, "q2", 2); err != nil || !ok || v != 1 {
		t.Fatalf("step 1: got (%d, %v, %v)", v, ok, err)
	}
	if v, ok, err := st.IncrementQuotaIfUnderLimit(ctx, "q2", 2); err != nil || !ok || v != 2 {
		t.Fatalf("step 2: got (%d, %v, %v)", v, ok, err)
	}
	if v, ok, err := st.IncrementQuotaIfUnderLimit(ctx, "q2", 2); err != nil || ok || v != 2 {
		t.Fatalf("step 3: got (%d, %v, %v)", v, ok, err)
	}

	// Global daily cap edge cases.
	if ok, err := st.ReserveGlobalDailyCap(ctx, "cap", "2026-12-30", 0); err != nil || ok {
		t.Fatalf("expected (false, nil) for capLimit=0, got (%v, %v)", ok, err)
	}
	if ok, err := st.ReserveGlobalDailyCap(ctx, "cap", "2026-12-30", 1); err != nil || !ok {
		t.Fatalf("expected first cap reservation ok, got (%v, %v)", ok, err)
	}
	if ok, err := st.ReserveGlobalDailyCap(ctx, "cap", "2026-12-30", 1); err != nil || ok {
		t.Fatalf("expected second same-day cap denied, got (%v, %v)", ok, err)
	}
	// Rollover to next day resets counter.
	if ok, err := st.ReserveGlobalDailyCap(ctx, "cap", "2026-12-31", 1); err != nil || !ok {
		t.Fatalf("expected next-day cap reservation ok, got (%v, %v)", ok, err)
	}
	// Negative counter on active day fails closed.
	if _, err := st.db.ExecContext(ctx, `UPDATE global_counters SET count = -2 WHERE key = 'cap'`); err != nil {
		t.Fatalf("inject negative count: %v", err)
	}
	if ok, err := st.ReserveGlobalDailyCap(ctx, "cap", "2026-12-31", 5); err == nil || ok {
		t.Fatalf("expected error for negative counter on active day, got ok=%v err=%v", ok, err)
	}

	// Stats accuracy.
	if _, err := st.CreateLocation(ctx, "Room", "", ""); err != nil {
		t.Fatalf("CreateLocation: %v", err)
	}
	if _, err := st.CreateItem(ctx, ItemInput{Title: "Novel", ItemType: "book", Summary: "Plot"}); err != nil {
		t.Fatalf("CreateItem book: %v", err)
	}
	comic, err := st.CreateItem(ctx, ItemInput{Title: "Comic", ItemType: "comic", SeriesName: "S1"})
	if err != nil {
		t.Fatalf("CreateItem comic: %v", err)
	}
	if _, err := st.LoanItem(ctx, comic.ID, "Alice", "2027-01-10"); err != nil {
		t.Fatalf("LoanItem: %v", err)
	}
	if _, err := st.CreateItem(ctx, ItemInput{Title: "Wish", ItemType: "book", ReadingStatus: "wishlist"}); err != nil {
		t.Fatalf("CreateItem wishlist: %v", err)
	}
	sess, err := st.CreateScanSession(ctx, "shelf.jpg", "image/jpeg", 800, 600, "", "test-model")
	if err != nil {
		t.Fatalf("CreateScanSession: %v", err)
	}
	if _, err := st.SaveScanResults(ctx, sess.ID, "reviewing", "", nil); err != nil {
		t.Fatalf("SaveScanResults: %v", err)
	}
	stats, err := st.GetStats(ctx)
	if err != nil {
		t.Fatalf("GetStats: %v", err)
	}
	if stats.TotalItems != 3 || stats.BooksCount != 1 || stats.ComicsCount != 1 || stats.LoanedCount != 1 ||
		stats.WishlistCount != 1 || stats.SeriesCount != 1 || stats.LocationsCount != 1 || stats.PendingScans != 1 ||
		stats.MissingCovers != 2 || stats.MissingSummaries != 1 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
}

func TestSQLiteConcurrentQuotaAndCapRace(t *testing.T) {
	ctx := context.Background()
	st := openBenchCovSQLite(t)

	const workers = 16
	const limit = 5
	var quotaGranted atomic.Int32
	var capGranted atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, ok, err := st.IncrementQuotaIfUnderLimit(ctx, "race_q", limit); err == nil && ok {
				quotaGranted.Add(1)
			}
			if ok, err := st.ReserveGlobalDailyCap(ctx, "race_cap", "2026-12-30", limit); err == nil && ok {
				capGranted.Add(1)
			}
		}()
	}
	wg.Wait()

	// Note: SQLite serializes writes; concurrent callers may hit SQLITE_BUSY if not retried,
	// so granted must never exceed the limit.
	if quotaGranted.Load() > limit {
		t.Fatalf("quota exceeded limit: got %d > %d", quotaGranted.Load(), limit)
	}
	if capGranted.Load() > limit {
		t.Fatalf("cap exceeded limit: got %d > %d", capGranted.Load(), limit)
	}
}

func TestSQLiteClosedDBErrorPaths(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "closed.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	checks := []struct {
		name string
		fn   func() error
	}{
		{"GetStats", func() error { _, err := st.GetStats(ctx); return err }},
		{"IncrementQuotaIfUnderLimit", func() error { _, _, err := st.IncrementQuotaIfUnderLimit(ctx, "q", 1); return err }},
		{"ReserveGlobalDailyCap", func() error { _, err := st.ReserveGlobalDailyCap(ctx, "c", "2026-12-30", 1); return err }},
		{"BulkImportItems", func() error {
			_, err := st.BulkImportItems(ctx, []ImportItemRow{{Line: 1, Input: ItemInput{Title: "A"}}})
			return err
		}},
		{"GetItem", func() error { _, err := st.GetItem(ctx, "id"); return err }},
		{"DeleteItem", func() error { return st.DeleteItem(ctx, "id") }},
		{"SetItemEnrichment", func() error {
			return st.SetItemEnrichment(ctx, "id", "", "", "", "", "", "", nil, nil, "pending", "")
		}},
		{"SetItemCover", func() error { return st.SetItemCover(ctx, "id", "c.jpg", "https://example.com/c.jpg") }},
		{"ClearItemCover", func() error { return st.ClearItemCover(ctx, "id") }},
		{"ReturnItem", func() error { _, err := st.ReturnItem(ctx, "id"); return err }},
		{"LoanItem", func() error { _, err := st.LoanItem(ctx, "id", "Bob", ""); return err }},
		{"UpdateItem", func() error { _, err := st.UpdateItem(ctx, "id", ItemInput{Title: "T"}); return err }},
		{"ListLabels", func() error { _, err := st.ListLabels(ctx); return err }},
		{"DeleteLabel", func() error { return st.DeleteLabel(ctx, "id") }},
		{"DeleteLocation", func() error { return st.DeleteLocation(ctx, "id") }},
		{"ListSeries", func() error { _, err := st.ListSeries(ctx); return err }},
		{"UpdateSeries", func() error { _, err := st.UpdateSeries(ctx, "id", "book", "", nil, ""); return err }},
		{"CreateScanSession", func() error {
			_, err := st.CreateScanSession(ctx, "a.jpg", "image/jpeg", 100, 100, "", "test")
			return err
		}},
		{"SetScanImagePath", func() error { return st.SetScanImagePath(ctx, "s", "a.jpg") }},
		{"SetScanTriage", func() error { return st.SetScanTriage(ctx, "s", "{}") }},
		{"SetScanProgress", func() error { return st.SetScanProgress(ctx, "s", "{}") }},
		{"SaveScanResults", func() error { _, err := st.SaveScanResults(ctx, "s", "reviewing", "", nil); return err }},
		{"AddScanCandidate", func() error { _, err := st.AddScanCandidate(ctx, "s", ScanCandidateInput{Title: "T"}); return err }},
		{"ConfirmScanCandidate", func() error { return st.ConfirmScanCandidate(ctx, "s", "c", "i", ItemInput{Title: "T"}) }},
		{"ConfirmScanCandidatesBatch", func() error {
			return st.ConfirmScanCandidatesBatch(ctx, "s", []ScanCandidateConfirm{{CandidateID: "c", ItemID: "i", Edited: ItemInput{Title: "T"}}})
		}},
		{"SetScanCandidateStatus", func() error { return st.SetScanCandidateStatus(ctx, "s", "c", "rejected") }},
		{"DeleteScanSession", func() error { _, err := st.DeleteScanSession(ctx, "s"); return err }},
		{"ListItemSignatures", func() error { _, err := st.ListItemSignatures(ctx); return err }},
	}
	for _, tc := range checks {
		if err := tc.fn(); err == nil {
			t.Errorf("%s on closed DB returned nil error", tc.name)
		}
	}
}

func TestImportHelpersEdgeCases(t *testing.T) {
	if got := firestoreImportDocID("0306406152", "9780306406157"); got != "isbn-9780306406157" {
		t.Fatalf("expected isbn13 precedence, got %q", got)
	}
	if got := firestoreImportDocID("0306406152", ""); got != "isbn-0306406152" {
		t.Fatalf("expected isbn10 id, got %q", got)
	}
	if got := firestoreImportDocID("", ""); got == "" || strings.HasPrefix(got, "isbn-") {
		t.Fatalf("expected random UUID doc id, got %q", got)
	}

	if !ValidateISBN10("080442957X") || ValidateISBN10("080442957x") || ValidateISBN10("123") || ValidateISBN10("080442957A") || ValidateISBN10("0306406153") {
		t.Fatal("unexpected ValidateISBN10 result")
	}

	for _, bad := range []string{
		"ftp://example.com/a.jpg",
		"javascript:alert(1)",
		"https://user:pass@example.com/a.jpg",
		"https://example.com/a\n.jpg",
		"https://example.com/" + strings.Repeat("a", 2050),
	} {
		if _, err := validateImportCoverURL(bad); err == nil {
			t.Fatalf("expected validateImportCoverURL(%q) to fail", bad)
		}
	}
	if got, err := validateImportCoverURL("  https://example.com/cover.jpg  "); err != nil || got != "https://example.com/cover.jpg" {
		t.Fatalf("expected trimmed valid cover URL, got (%q, %v)", got, err)
	}

	by13 := map[string]string{"9780306406157": "id-13"}
	by10 := map[string]string{"0306406152": "id-10"}
	if id, ok := findDuplicateISBN(by13, by10, "", "9780306406157"); !ok || id != "id-13" {
		t.Fatalf("expected by13 hit, got (%q, %v)", id, ok)
	}
	if id, ok := findDuplicateISBN(by13, by10, "0306406152", ""); !ok || id != "id-10" {
		t.Fatalf("expected by10 hit, got (%q, %v)", id, ok)
	}
	if _, ok := findDuplicateISBN(by13, by10, "0000000000", "9780000000002"); ok {
		t.Fatal("expected no duplicate hit")
	}
}

func BenchmarkSQLiteCreateAndGetItem(b *testing.B) {
	ctx := context.Background()
	st := openBenchCovSQLite(b)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		item, err := st.CreateItem(ctx, ItemInput{
			Title:      fmt.Sprintf("Bench Book %d", i),
			SeriesName: fmt.Sprintf("Series %d", i%10),
			ItemType:   "book",
			Authors:    "Test Author",
		})
		if err != nil {
			b.Fatalf("CreateItem: %v", err)
		}
		if _, err := st.GetItem(ctx, item.ID); err != nil {
			b.Fatalf("GetItem: %v", err)
		}
	}
}

func BenchmarkSQLiteSearchItems(b *testing.B) {
	ctx := context.Background()
	st := openBenchCovSQLite(b)
	for i := 0; i < 100; i++ {
		if _, err := st.CreateItem(ctx, ItemInput{
			Title:      fmt.Sprintf("Adventure Volume %d", i),
			SeriesName: fmt.Sprintf("Series %d", i%8),
			Authors:    fmt.Sprintf("Author %d", i%12),
			ItemType:   "comic",
		}); err != nil {
			b.Fatalf("seed CreateItem: %v", err)
		}
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, err := st.ListItems(ctx, ItemFilter{Query: "Adventure", Limit: 50}); err != nil {
			b.Fatalf("ListItems: %v", err)
		}
	}
}

func BenchmarkSQLiteGetStats(b *testing.B) {
	ctx := context.Background()
	st := openBenchCovSQLite(b)
	for i := 0; i < 50; i++ {
		if _, err := st.CreateItem(ctx, ItemInput{
			Title:    fmt.Sprintf("Stats Book %d", i),
			ItemType: "book",
		}); err != nil {
			b.Fatalf("seed CreateItem: %v", err)
		}
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := st.GetStats(ctx); err != nil {
			b.Fatalf("GetStats: %v", err)
		}
	}
}

func BenchmarkFirestoreBulkImportValidation(b *testing.B) {
	ctx := WithUserID(context.Background(), "u-bench")
	fsStore := &FirestoreStore{
		cache: make(map[string]*fsUserSnapshot),
		snapshotLoader: func(_ context.Context, _ string) (*fsUserSnapshot, error) {
			return &fsUserSnapshot{
				locations: []fsLocationDoc{{ID: "loc-1", Name: "Shelf"}},
				labels:    []fsLabelDoc{{ID: "lbl-1", Name: "Fav"}},
				fetchedAt: time.Now(),
			}, nil
		},
		bulkImportWriter: func(_ context.Context, _ string, _ fsItemDoc) error {
			return nil
		},
	}
	rows := make([]ImportItemRow, 50)
	for i := range rows {
		rows[i] = ImportItemRow{
			Line: i + 1,
			Input: ItemInput{
				Title:      fmt.Sprintf("Book %d", i),
				LocationID: "loc-1",
				LabelIDs:   []string{"lbl-1"},
			},
		}
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := fsStore.BulkImportItems(ctx, rows); err != nil {
			b.Fatalf("BulkImportItems: %v", err)
		}
	}
}

func BenchmarkValidateISBN(b *testing.B) {
	for i := 0; i < b.N; i++ {
		_ = ValidateISBN13("9780306406157")
		_ = ValidateISBN10("080442957X")
	}
}

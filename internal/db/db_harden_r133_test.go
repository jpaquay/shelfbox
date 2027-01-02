package db

import (
	"context"
	"database/sql"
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

func TestDBHardenR133_LegacyV1MigrationAndSpecialPathOpen(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Create a real legacy v1 database containing only migration001 (no triage_json, progress_json, or global_counters).
	legacyPath := filepath.Join(t.TempDir(), "legacy-v1-r133.db")
	rawDB, err := sql.Open("sqlite", legacyPath)
	if err != nil {
		t.Fatalf("sql.Open legacy: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, migration001); err != nil {
		_ = rawDB.Close()
		t.Fatalf("apply migration001: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at) VALUES (1, ?)`, nowRFC3339()); err != nil {
		_ = rawDB.Close()
		t.Fatalf("insert v1 marker: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO scan_sessions(id, image_path, image_mime, image_width, image_height, status, model_used, created_at, updated_at)
		VALUES ('scan-legacy-r133', 'legacy.jpg', 'image/jpeg', 100, 100, 'analyzing', 'dummy-model', ?, ?)
	`, nowRFC3339(), nowRFC3339()); err != nil {
		_ = rawDB.Close()
		t.Fatalf("insert legacy scan: %v", err)
	}
	_ = rawDB.Close()

	// Re-open through Open() to trigger v1 -> v2 -> v3 -> v4 upgrade path.
	st, err := Open(ctx, legacyPath)
	if err != nil {
		t.Fatalf("Open legacy upgrade: %v", err)
	}
	var migCount int
	if err := st.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version IN (1,2,3,4)`).Scan(&migCount); err != nil || migCount != 4 {
		_ = st.Close()
		t.Fatalf("schema_migrations count = %d (err=%v), want 4", migCount, err)
	}
	if err := st.SetScanTriage(ctx, "scan-legacy-r133", `{"mode":"single_shelf"}`); err != nil {
		_ = st.Close()
		t.Fatalf("SetScanTriage after upgrade: %v", err)
	}
	if err := st.SetScanProgress(ctx, "scan-legacy-r133", `{"done":1}`); err != nil {
		_ = st.Close()
		t.Fatalf("SetScanProgress after upgrade: %v", err)
	}
	if allowed, err := st.ReserveGlobalDailyCap(ctx, "cap_r133", "2027-01-02", 2); err != nil || !allowed {
		_ = st.Close()
		t.Fatalf("ReserveGlobalDailyCap after upgrade = (%v, %v)", allowed, err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close upgraded store: %v", err)
	}

	// Re-opening upgraded DB must be idempotent.
	st2, err := Open(ctx, legacyPath)
	if err != nil {
		t.Fatalf("re-Open upgraded DB: %v", err)
	}
	if ss, err := st2.GetScanSession(ctx, "scan-legacy-r133"); err != nil || len(ss.Triage) == 0 || len(ss.Progress) == 0 {
		_ = st2.Close()
		t.Fatalf("GetScanSession after re-open = (%+v, %v)", ss, err)
	}
	_ = st2.Close()

	// File path containing URI meta-characters skips separate roDB pool and still operates safely.
	specialPath := filepath.Join(t.TempDir(), "shelf#100%.db")
	sp, err := Open(ctx, specialPath)
	if err != nil {
		t.Fatalf("Open specialPath: %v", err)
	}
	defer sp.Close()
	if sp.readDB != sp.db {
		t.Fatal("expected special URI meta-char db path to reuse single db handle instead of roDB URI")
	}
	if err := sp.Ping(ctx); err != nil {
		t.Fatalf("Ping specialPath: %v", err)
	}
	if err := sp.SetSetting(ctx, "k_r133", "v_r133"); err != nil {
		t.Fatalf("SetSetting specialPath: %v", err)
	}
	if got, err := sp.GetSetting(ctx, "k_r133"); err != nil || got != "v_r133" {
		t.Fatalf("GetSetting specialPath = (%q, %v)", got, err)
	}

	// Canceled context fails immediately without creating directory/file.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := Open(canceledCtx, filepath.Join(t.TempDir(), "never.db")); !errors.Is(err, context.Canceled) {
		t.Fatalf("Open(canceled) err = %v, want context.Canceled", err)
	}

	// Parent path that is a regular file returns an error cleanly.
	blockingFile := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blockingFile, []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, err := Open(ctx, filepath.Join(blockingFile, "sub.db")); err == nil {
		t.Fatal("expected Open under regular file parent to fail")
	}
}

func TestDBHardenR133_BackupGuardsLocationCyclesAndItemEdges(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmpDir := t.TempDir()

	dbPath := filepath.Join(tmpDir, "active-r133.db")
	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// BackupTo guards: directory, symlink, symlink-to-active, canceled ctx.
	dirTarget := filepath.Join(tmpDir, "dir-target")
	if err := os.MkdirAll(dirTarget, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := st.BackupTo(ctx, dirTarget); !errors.Is(err, ErrInvalid) {
		t.Fatalf("BackupTo(dir) err = %v, want ErrInvalid", err)
	}
	symTarget := filepath.Join(tmpDir, "sym-active.db")
	if err := os.Symlink(dbPath, symTarget); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	if err := st.BackupTo(ctx, symTarget); !errors.Is(err, ErrInvalid) {
		t.Fatalf("BackupTo(sym-active) err = %v, want ErrInvalid", err)
	}
	otherFile := filepath.Join(tmpDir, "other.db")
	if err := os.WriteFile(otherFile, []byte("dummy"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	symOther := filepath.Join(tmpDir, "sym-other.db")
	if err := os.Symlink(otherFile, symOther); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	if err := st.BackupTo(ctx, symOther); !errors.Is(err, ErrInvalid) {
		t.Fatalf("BackupTo(sym-other) err = %v, want ErrInvalid", err)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := st.BackupTo(canceledCtx, filepath.Join(tmpDir, "canceled.db")); !errors.Is(err, context.Canceled) {
		t.Fatalf("BackupTo(canceled) err = %v, want context.Canceled", err)
	}

	// Valid BackupTo + StripSettingFromSQLiteFile.
	if err := st.SetSetting(ctx, "dummy_sensitive_r133", "drop-me"); err != nil {
		t.Fatalf("SetSetting sensitive: %v", err)
	}
	if err := st.SetSetting(ctx, "keep_r133", "stay"); err != nil {
		t.Fatalf("SetSetting keep: %v", err)
	}
	backupPath := filepath.Join(tmpDir, "backup-r133.db")
	if err := st.BackupTo(ctx, backupPath); err != nil {
		t.Fatalf("BackupTo valid: %v", err)
	}
	info, err := os.Stat(backupPath)
	if err != nil {
		t.Fatalf("Stat backup: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("backup perms = %o, want 600", info.Mode().Perm())
	}
	if err := StripSettingFromSQLiteFile(ctx, backupPath); err != nil {
		t.Fatalf("StripSettingFromSQLiteFile(empty keys): %v", err)
	}
	if err := StripSettingFromSQLiteFile(ctx, symOther, "dummy_sensitive_r133"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("StripSettingFromSQLiteFile(symlink) err = %v, want ErrInvalid", err)
	}
	if err := StripSettingFromSQLiteFile(canceledCtx, backupPath, "dummy_sensitive_r133"); !errors.Is(err, context.Canceled) {
		t.Fatalf("StripSettingFromSQLiteFile(canceled) err = %v, want context.Canceled", err)
	}
	if err := StripSettingFromSQLiteFile(ctx, backupPath, "dummy_sensitive_r133"); err != nil {
		t.Fatalf("StripSettingFromSQLiteFile: %v", err)
	}
	bStore, err := Open(ctx, backupPath)
	if err != nil {
		t.Fatalf("Open backup: %v", err)
	}
	if got, _ := bStore.GetSetting(ctx, "dummy_sensitive_r133"); got != "" {
		_ = bStore.Close()
		t.Fatalf("expected stripped setting to be empty, got %q", got)
	}
	if got, _ := bStore.GetSetting(ctx, "keep_r133"); got != "stay" {
		_ = bStore.Close()
		t.Fatalf("expected non-stripped setting 'stay', got %q", got)
	}
	_ = bStore.Close()

	// Location cycle prevention and orphan behavior on parent delete.
	gp, err := st.CreateLocation(ctx, "Room A", "", "")
	if err != nil {
		t.Fatalf("CreateLocation gp: %v", err)
	}
	parent, err := st.CreateLocation(ctx, "Shelf 1", "", gp.ID)
	if err != nil {
		t.Fatalf("CreateLocation parent: %v", err)
	}
	child, err := st.CreateLocation(ctx, "Bin 2", "", parent.ID)
	if err != nil {
		t.Fatalf("CreateLocation child: %v", err)
	}
	if _, err := st.UpdateLocation(ctx, gp.ID, "Room A", "", gp.ID); !errors.Is(err, ErrInvalid) {
		t.Fatalf("self-parent err = %v, want ErrInvalid", err)
	}
	if _, err := st.UpdateLocation(ctx, gp.ID, "Room A", "", child.ID); !errors.Is(err, ErrInvalid) {
		t.Fatalf("deep cycle err = %v, want ErrInvalid", err)
	}
	if _, err := st.UpdateLocation(ctx, gp.ID, "Room A", "", "missing-parent"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("missing parent err = %v, want ErrInvalid", err)
	}
	if _, err := st.UpdateLocation(ctx, "missing-id", "Ghost", "", gp.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing location err = %v, want ErrNotFound", err)
	}
	if err := st.DeleteLocation(ctx, parent.ID); err != nil {
		t.Fatalf("DeleteLocation parent: %v", err)
	}
	reloadedChild, err := st.GetLocation(ctx, child.ID)
	if err != nil || reloadedChild.ParentID != "" {
		t.Fatalf("expected orphaned child after parent delete, got (%+v, %v)", reloadedChild, err)
	}

	// Label validation, normalization, and conflict checks.
	if err := ValidateLabelName("   "); !errors.Is(err, ErrInvalid) {
		t.Fatalf("blank label err = %v, want ErrInvalid", err)
	}
	if err := ValidateLabelName(strings.Repeat("é", maxLabelNameRunes+1)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("101-rune label err = %v, want ErrInvalid", err)
	}
	if err := ValidateLabelName(strings.Repeat("é", maxLabelNameRunes)); err != nil {
		t.Fatalf("100-rune label err = %v, want nil", err)
	}
	if got := normalizeHexColor(" #AbCdEf "); got != "#abcdef" {
		t.Fatalf("normalizeHexColor valid = %q", got)
	}
	for _, bad := range []string{"", "abcdef", "#12345", "#12345g"} {
		if got := normalizeHexColor(bad); got != "#4f6d7a" {
			t.Fatalf("normalizeHexColor(%q) = %q, want #4f6d7a", bad, got)
		}
	}
	lb1, err := st.CreateLabel(ctx, "Sci-Fi", "#112233")
	if err != nil {
		t.Fatalf("CreateLabel lb1: %v", err)
	}
	lb2, err := st.CreateLabel(ctx, "Fantasy", "#445566")
	if err != nil {
		t.Fatalf("CreateLabel lb2: %v", err)
	}
	if _, err := st.CreateLabel(ctx, "sci-fi", "#000000"); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate CreateLabel err = %v, want ErrConflict", err)
	}
	if _, err := st.UpdateLabel(ctx, lb2.ID, "Sci-Fi", "#000000"); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate UpdateLabel err = %v, want ErrConflict", err)
	}
	if _, err := st.UpdateLabel(ctx, "missing", "Other", "#000000"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing UpdateLabel err = %v, want ErrNotFound", err)
	}
	if err := st.DeleteLabel(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing DeleteLabel err = %v, want ErrNotFound", err)
	}

	// Item enrichment preservation, cover lifecycle, and loan/return edges.
	year1, year2 := 2020, 2025
	pages1, pages2 := 300, 400
	item, err := st.CreateItem(ctx, ItemInput{
		Title:         "Dune Edge R133",
		Summary:       "Existing summary",
		ISBN13:        "9780441172719",
		PublishedYear: &year1,
		LabelIDs:      []string{lb1.ID, lb1.ID, "  "},
	})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}
	if err := st.SetItemEnrichment(ctx, item.ID, "shared:abc123456789.jpg", "https://covers.example.test/1", "Should not overwrite", "0441172719", "9999999999999", "Pub R133", &year2, &pages1, "enriched", ""); err != nil {
		t.Fatalf("SetItemEnrichment: %v", err)
	}
	gotItem, err := st.GetItem(ctx, item.ID)
	if err != nil {
		t.Fatalf("GetItem: %v", err)
	}
	if gotItem.Summary != "Existing summary" || gotItem.ISBN13 != "9780441172719" || gotItem.ISBN10 != "0441172719" ||
		gotItem.Publisher != "Pub R133" || *gotItem.PublishedYear != year1 || *gotItem.PageCount != pages1 {
		t.Fatalf("unexpected enrichment merge: %+v", gotItem)
	}
	// Updating cover with empty source URL preserves existing source URL.
	if err := st.SetItemCover(ctx, item.ID, "shared:def123456789.jpg", ""); err != nil {
		t.Fatalf("SetItemCover: %v", err)
	}
	gotItem, _ = st.GetItem(ctx, item.ID)
	if gotItem.CoverSourceURL != "https://covers.example.test/1" {
		t.Fatalf("expected CoverSourceURL preserved, got %q", gotItem.CoverSourceURL)
	}
	if err := st.ClearItemCover(ctx, item.ID); err != nil {
		t.Fatalf("ClearItemCover: %v", err)
	}
	gotItem, _ = st.GetItem(ctx, item.ID)
	if gotItem.CoverPath != "" || gotItem.CoverSourceURL != "" {
		t.Fatalf("expected cover fields cleared, got %+v", gotItem)
	}
	// Enrichment should also fail cleanly for missing ID.
	if err := st.SetItemEnrichment(ctx, "missing", "", "", "", "", "", "", nil, &pages2, "failed", "err"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing SetItemEnrichment err = %v, want ErrNotFound", err)
	}
	if _, err := st.LoanItem(ctx, item.ID, "   ", "2027-02-01"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("blank LoanItem err = %v, want ErrInvalid", err)
	}
	if _, err := st.LoanItem(ctx, item.ID, "Borrower One", "2027-02-01"); err != nil {
		t.Fatalf("LoanItem: %v", err)
	}
	returned, err := st.ReturnItem(ctx, item.ID)
	if err != nil || returned.LoanedTo != "" || returned.LoanedAt != "" || returned.LoanDueAt != "" {
		t.Fatalf("ReturnItem = (%+v, %v)", returned, err)
	}

	// retryOnSQLiteBusy and isSQLiteBusyErr edges.
	if isSQLiteBusyErr(nil) || isSQLiteBusyErr(errors.New("constraint failed")) {
		t.Fatal("non-busy error misclassified as busy")
	}
	if !isSQLiteBusyErr(errors.New("SQLITE_BUSY: database is locked")) || !isSQLiteBusyErr(errors.New("database table is locked")) {
		t.Fatal("busy error string not recognized")
	}
	attempts := 0
	if err := retryOnSQLiteBusy(ctx, time.Second, func() error {
		attempts++
		if attempts < 3 {
			return errors.New("database is locked")
		}
		return nil
	}); err != nil || attempts != 3 {
		t.Fatalf("retryOnSQLiteBusy = (attempts=%d err=%v), want (3, nil)", attempts, err)
	}
	nonBusyAttempts := 0
	sentinel := errors.New("fatal non-busy")
	if err := retryOnSQLiteBusy(ctx, time.Second, func() error {
		nonBusyAttempts++
		return sentinel
	}); !errors.Is(err, sentinel) || nonBusyAttempts != 1 {
		t.Fatalf("retryOnSQLiteBusy non-busy = (attempts=%d err=%v), want (1, sentinel)", nonBusyAttempts, err)
	}
	if err := retryOnSQLiteBusy(canceledCtx, time.Second, func() error { return errors.New("database is locked") }); !errors.Is(err, context.Canceled) {
		t.Fatalf("retryOnSQLiteBusy canceled = %v, want context.Canceled", err)
	}
}

func TestDBHardenR133_ConcurrentItemsLabelsLocationsAndBackupRace(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmpDir := t.TempDir()

	st, err := Open(ctx, filepath.Join(tmpDir, "race-r133.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	root, err := st.CreateLocation(ctx, "Main Library", "", "")
	if err != nil {
		t.Fatalf("CreateLocation root: %v", err)
	}
	sub, err := st.CreateLocation(ctx, "Top Shelf", "", root.ID)
	if err != nil {
		t.Fatalf("CreateLocation sub: %v", err)
	}
	lb, err := st.CreateLabel(ctx, "Favorites", "#224466")
	if err != nil {
		t.Fatalf("CreateLabel: %v", err)
	}

	var capAllowed atomic.Int64
	var wg sync.WaitGroup
	for g := 0; g < 10; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 8; i++ {
				switch (id + i) % 5 {
				case 0:
					_, cErr := st.CreateItem(ctx, ItemInput{
						Title:        "Concurrent Book R133",
						SeriesName:   "Series R133",
						VolumeNumber: "1",
						LocationID:   sub.ID,
						LabelIDs:     []string{lb.ID},
					})
					if cErr != nil {
						t.Errorf("CreateItem: %v", cErr)
					}
				case 1:
					if _, _, lErr := st.ListItems(ctx, ItemFilter{Query: "Concurrent", LocationID: root.ID, Sort: "series_asc"}); lErr != nil {
						t.Errorf("ListItems: %v", lErr)
					}
				case 2:
					if _, sErr := st.ListSeries(ctx); sErr != nil {
						t.Errorf("ListSeries: %v", sErr)
					}
					if _, stErr := st.GetStats(ctx); stErr != nil {
						t.Errorf("GetStats: %v", stErr)
					}
				case 3:
					ok, rErr := st.ReserveGlobalDailyCap(ctx, "race_cap_r133", "2027-01-02", 5)
					if rErr != nil {
						t.Errorf("ReserveGlobalDailyCap: %v", rErr)
					}
					if ok {
						capAllowed.Add(1)
					}
				default:
					bPath := filepath.Join(tmpDir, fmt.Sprintf("snap-%d-%d.db", id, i))
					if bErr := st.BackupTo(ctx, bPath); bErr != nil {
						t.Errorf("BackupTo(%s): %v", bPath, bErr)
					}
				}
			}
		}(g)
	}
	wg.Wait()

	if capAllowed.Load() != 5 {
		t.Fatalf("ReserveGlobalDailyCap allowed = %d, want exactly 5", capAllowed.Load())
	}

	// Offline FirestoreStore guard checks (no network or emulator required).
	fsStore := &FirestoreStore{}
	unauthCtx := context.Background()
	tenantCtx := WithUserID(context.Background(), "tenant-r133")
	if err := fsStore.SetScanImagePath(unauthCtx, "scan-1", "a.jpg"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("SetScanImagePath(unauth) = %v, want ErrUnauthorized", err)
	}
	if err := fsStore.SetScanTriage(tenantCtx, "bad/id", `{}`); !errors.Is(err, ErrInvalid) {
		t.Fatalf("SetScanTriage(bad id) = %v, want ErrInvalid", err)
	}
	if err := fsStore.SetScanProgress(tenantCtx, "..", `{}`); !errors.Is(err, ErrInvalid) {
		t.Fatalf("SetScanProgress(..) = %v, want ErrInvalid", err)
	}
	if err := fsStore.ConfirmScanCandidate(tenantCtx, "bad/id", "c1", "i1", ItemInput{}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("ConfirmScanCandidate(bad id) = %v, want ErrInvalid", err)
	}
	if err := fsStore.ConfirmScanCandidatesBatch(tenantCtx, "bad/id", nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("ConfirmScanCandidatesBatch(bad id) = %v, want ErrInvalid", err)
	}
	if got, err := fsStore.GetCatalogCache(tenantCtx, "9780441172719", "en"); got != nil || err != nil {
		t.Fatalf("nil-client GetCatalogCache = (%+v, %v), want (nil, nil)", got, err)
	}
	if err := fsStore.PutCatalogCache(tenantCtx, CatalogCacheEntry{ISBN13: "9780441172719", Language: "en"}); err != nil {
		t.Fatalf("nil-client PutCatalogCache = %v, want nil", err)
	}

	// sanitizeCatalogCacheEntry strips non-shared cover paths and clones numeric pointers.
	yr := 2024
	pg := 320
	san, key := sanitizeCatalogCacheEntry(CatalogCacheEntry{
		ISBN13:         "978-0-441-17271-9",
		Language:       "bad/lang",
		CoverPath:      "private/local.jpg",
		CoverSourceURL: "https://private.example.test/cover.jpg",
		PublishedYear:  &yr,
		PageCount:      &pg,
	})
	yr = 1999
	pg = 1
	if key == "" || san.Language != "any" || san.CoverPath != "" || san.CoverSourceURL != "" {
		t.Fatalf("unexpected sanitizeCatalogCacheEntry result: key=%q san=%+v", key, san)
	}
	if san.PublishedYear == nil || *san.PublishedYear != 2024 || san.PageCount == nil || *san.PageCount != 320 {
		t.Fatalf("expected cloned pointers to remain unchanged, got yr=%v pg=%v", san.PublishedYear, san.PageCount)
	}
}

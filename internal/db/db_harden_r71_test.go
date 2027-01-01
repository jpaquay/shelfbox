package db

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestDBHardenR71_SQLiteCloseAndQuotaZeroLimitContract(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	if err := st.SetSetting(ctx, "q_valid_r71", "3"); err != nil {
		t.Fatalf("SetSetting valid: %v", err)
	}
	if v, ok, err := st.IncrementQuotaIfUnderLimit(ctx, "q_valid_r71", 0); err != nil || ok || v != 3 {
		t.Fatalf("IncrementQuotaIfUnderLimit(limit=0, val=3) = (%d, %v, %v), want (3, false, nil)", v, ok, err)
	}
	if err := st.SetSetting(ctx, "q_neg_r71", "-5"); err != nil {
		t.Fatalf("SetSetting negative: %v", err)
	}
	if v, ok, err := st.IncrementQuotaIfUnderLimit(ctx, "q_neg_r71", 0); err != nil || ok || v != 0 {
		t.Fatalf("IncrementQuotaIfUnderLimit(limit=0, val=-5) = (%d, %v, %v), want (0, false, nil)", v, ok, err)
	}
	// Closing a store backed by an already-closed readDB returns a joined error without panicking.
	tmpDB := filepath.Join(t.TempDir(), "close-r71.db")
	fileStore, err := Open(ctx, tmpDB)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if fileStore.readDB != fileStore.db {
		_ = fileStore.readDB.Close()
	}
	if err := fileStore.Close(); err != nil {
		t.Fatalf("Close after pre-closed readDB: %v", err)
	}
}

func TestDBHardenR71_BackupToActiveFileURIAndSymlinkParent(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	realDir := filepath.Join(tmp, "real")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	linkDir := filepath.Join(tmp, "link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	dbPath := filepath.Join(realDir, "live-r71.db")
	dsn := "file:" + dbPath + "?cache=shared"
	st, err := Open(ctx, dsn)
	if err != nil {
		t.Fatalf("Open(%q): %v", dsn, err)
	}
	defer func() { _ = st.Close() }()

	if _, err := st.CreateItem(ctx, ItemInput{Title: "Item R71"}); err != nil {
		t.Fatalf("CreateItem: %v", err)
	}

	for _, target := range []string{
		dbPath,
		dbPath + "-wal",
		dbPath + "-shm",
		dbPath + "-journal",
		filepath.Join(linkDir, "live-r71.db"),
		filepath.Join(linkDir, "live-r71.db-wal"),
		filepath.Join(linkDir, "live-r71.db-journal"),
	} {
		if err := st.BackupTo(ctx, target); !errors.Is(err, ErrInvalid) {
			t.Errorf("BackupTo(%q) err = %v, want ErrInvalid", target, err)
		}
	}

	// Valid backup in a separate path must still succeed.
	validDest := filepath.Join(tmp, "backup-r71.db")
	if err := st.BackupTo(ctx, validDest); err != nil {
		t.Fatalf("BackupTo(validDest): %v", err)
	}

	// Memory URIs must not be flagged as active file paths.
	if isActiveSQLitePath("file::memory:?cache=shared", validDest) {
		t.Fatal("expected file::memory: URI not to be treated as active file path")
	}
	if isActiveSQLitePath("file:memdb1?mode=memory&cache=shared", validDest) {
		t.Fatal("expected mode=memory URI not to be treated as active file path")
	}
}

func TestDBHardenR71_SanitizeCatalogCacheEntryBlocksLocalCoverLeak(t *testing.T) {
	// Non-shared cover path must be stripped before writing to global cross-tenant catalog_cache.
	local, key := sanitizeCatalogCacheEntry(CatalogCacheEntry{
		ISBN13:         "978-2-0000-0001-2",
		Language:       "bad/lang?x=1",
		CoverPath:      "tenant-a/private-cover.jpg",
		CoverSourceURL: "https://example.invalid/private.jpg",
		Summary:        "Public summary",
	})
	if key != "9782000000012_any" {
		t.Fatalf("key = %q, want 9782000000012_any", key)
	}
	if local.Language != "any" {
		t.Fatalf("Language = %q, want any", local.Language)
	}
	if local.CoverPath != "" || local.CoverSourceURL != "" {
		t.Fatalf("expected non-shared cover fields cleared, got path=%q url=%q", local.CoverPath, local.CoverSourceURL)
	}
	if local.Summary != "Public summary" {
		t.Fatalf("Summary = %q, want Public summary", local.Summary)
	}

	// Content-addressed shared cover must be preserved.
	shared, sKey := sanitizeCatalogCacheEntry(CatalogCacheEntry{
		ISBN13:         "978-2-0000-0001-2",
		Language:       " FR ",
		CoverPath:      "shared:abcdef123456.jpg",
		CoverSourceURL: "https://example.invalid/cover.jpg",
	})
	if sKey != "9782000000012_fr" || shared.Language != "fr" {
		t.Fatalf("unexpected shared key/lang: key=%q lang=%q", sKey, shared.Language)
	}
	if shared.CoverPath != "shared:abcdef123456.jpg" || shared.CoverSourceURL != "https://example.invalid/cover.jpg" {
		t.Fatalf("expected shared cover preserved, got %+v", shared)
	}
}

func TestDBHardenR71_FirestoreSnapshotPointerIsolationRace(t *testing.T) {
	vol := 1.0
	year := 2024
	pages := 120
	expected := 12
	snap := &fsUserSnapshot{
		series: []fsSeriesDoc{
			{ID: "s-r71", Name: "Series R71", ExpectedTotal: &expected},
		},
		items: []fsItemDoc{
			{
				ID:            "i-r71",
				Title:         "Item R71",
				ItemType:      "comic",
				SeriesID:      "s-r71",
				SeriesName:    "Series R71",
				VolumeNumSort: &vol,
				PublishedYear: &year,
				PageCount:     &pages,
				ReadingStatus: "read",
				UpdatedAt:     "2027-01-01T00:00:00Z",
			},
		},
		fetchedAt: time.Now(),
	}

	fsStore := &FirestoreStore{
		cache: map[string]*fsUserSnapshot{"tenant-r71": snap},
	}
	ctx := WithUserID(context.Background(), "tenant-r71")

	const workers = 20
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(id int) {
			defer wg.Done()
			items, total, err := fsStore.ListItems(ctx, ItemFilter{Limit: 10})
			if err != nil || total != 1 || len(items) != 1 {
				t.Errorf("worker %d ListItems = (len=%d total=%d err=%v)", id, len(items), total, err)
				return
			}
			// Mutating returned pointer fields must not race with or corrupt cached snapshot.
			*items[0].VolumeNumSort = float64(id + 10)
			*items[0].PublishedYear = 1990 + id
			*items[0].PageCount = 300 + id

			series, err := fsStore.ListSeries(ctx)
			if err != nil || len(series) != 1 {
				t.Errorf("worker %d ListSeries = (len=%d err=%v)", id, len(series), err)
				return
			}
			*series[0].ExpectedTotal = id + 50
			if series[0].Name == "" {
				t.Errorf("worker %d empty series name", id)
			}
		}(i)
	}
	wg.Wait()

	if vol != 1.0 || year != 2024 || pages != 120 || expected != 12 {
		t.Fatalf("shared snapshot mutated: vol=%v year=%d pages=%d expected=%d", vol, year, pages, expected)
	}
}

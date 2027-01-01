package db

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestDBHardenR86_SQLiteConcurrentOpenFreshDBMigrationsRace(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "fresh-open-r86.db")

	const workers = 10
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(id int) {
			defer wg.Done()
			st, err := Open(ctx, dbPath)
			if err != nil {
				t.Errorf("worker %d Open fresh DB: %v", id, err)
				return
			}
			defer func() { _ = st.Close() }()
			if err := st.Ping(ctx); err != nil {
				t.Errorf("worker %d Ping: %v", id, err)
				return
			}
			var maxVer int
			if err := st.db.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&maxVer); err != nil {
				t.Errorf("worker %d query schema_migrations: %v", id, err)
				return
			}
			if maxVer != 4 {
				t.Errorf("worker %d max schema version = %d, want 4", id, maxVer)
			}
		}(i)
	}
	wg.Wait()
}

func TestDBHardenR86_SQLiteOpenV1ConcurrentUpgradeRace(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "v1-upgrade-r86.db")

	seed, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("seed Open: %v", err)
	}
	// Reset DB back to v1 schema without triage_json/progress_json columns so concurrent
	// Open() calls race directly into migrateV2Conn / migrateV3Conn ALTER TABLE ADD COLUMN.
	if _, err := seed.db.ExecContext(ctx, `
		DROP TABLE IF EXISTS global_counters;
		DELETE FROM schema_migrations WHERE version >= 2;
		DROP TABLE scan_candidates;
		DROP TABLE scan_sessions;
		CREATE TABLE scan_sessions (
			id TEXT PRIMARY KEY,
			image_path TEXT NOT NULL,
			image_mime TEXT NOT NULL DEFAULT 'image/jpeg',
			image_width INTEGER NOT NULL DEFAULT 0,
			image_height INTEGER NOT NULL DEFAULT 0,
			default_location_id TEXT REFERENCES locations(id) ON DELETE SET NULL,
			status TEXT NOT NULL DEFAULT 'analyzing',
			error_message TEXT NOT NULL DEFAULT '',
			model_used TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL
		);
		CREATE TABLE scan_candidates (
			id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL REFERENCES scan_sessions(id) ON DELETE CASCADE,
			position INTEGER NOT NULL DEFAULT 0,
			box_ymin INTEGER NOT NULL DEFAULT 0,
			box_xmin INTEGER NOT NULL DEFAULT 0,
			box_ymax INTEGER NOT NULL DEFAULT 0,
			box_xmax INTEGER NOT NULL DEFAULT 0,
			raw_spine_text TEXT NOT NULL DEFAULT '',
			title TEXT NOT NULL DEFAULT '',
			subtitle TEXT NOT NULL DEFAULT '',
			series_name TEXT NOT NULL DEFAULT '',
			volume_number TEXT NOT NULL DEFAULT '',
			authors TEXT NOT NULL DEFAULT '',
			illustrators TEXT NOT NULL DEFAULT '',
			publisher TEXT NOT NULL DEFAULT '',
			item_type TEXT NOT NULL DEFAULT 'book',
			language TEXT NOT NULL DEFAULT '',
			isbn TEXT NOT NULL DEFAULT '',
			confidence TEXT NOT NULL DEFAULT 'medium',
			status TEXT NOT NULL DEFAULT 'pending',
			confirmed_item_id TEXT REFERENCES items(id) ON DELETE SET NULL,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL
		);
	`); err != nil {
		_ = seed.Close()
		t.Fatalf("reset to v1 schema: %v", err)
	}
	if err := seed.Close(); err != nil {
		t.Fatalf("seed Close: %v", err)
	}

	const workers = 8
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(id int) {
			defer wg.Done()
			st, err := Open(ctx, dbPath)
			if err != nil {
				t.Errorf("worker %d Open v1 upgrade: %v", id, err)
				return
			}
			defer func() { _ = st.Close() }()
			var maxVer int
			if err := st.db.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&maxVer); err != nil || maxVer != 4 {
				t.Errorf("worker %d schema version = (%d, %v), want (4, nil)", id, maxVer, err)
			}
		}(i)
	}
	wg.Wait()
}

func TestDBHardenR86_SQLiteListItemsLocationSubtreeSnapshotRace(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "loc-snapshot-r86.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	root, err := st.CreateLocation(ctx, "Room A", "", "")
	if err != nil {
		t.Fatalf("CreateLocation root: %v", err)
	}

	var done atomic.Bool
	var wg sync.WaitGroup
	errCh := make(chan error, 32)

	wg.Add(1)
	go func() {
		defer wg.Done()
		defer done.Store(true)
		for i := 1; i <= 30; i++ {
			shelf, err := st.CreateLocation(ctx, fmt.Sprintf("Shelf %d", i), "", root.ID)
			if err != nil {
				errCh <- fmt.Errorf("CreateLocation %d: %w", i, err)
				return
			}
			if _, err := st.CreateItem(ctx, ItemInput{
				Title:      fmt.Sprintf("Book %d", i),
				LocationID: shelf.ID,
			}); err != nil {
				errCh <- fmt.Errorf("CreateItem %d: %w", i, err)
				return
			}
		}
	}()

	for r := 0; r < 6; r++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for !done.Load() {
				items, total, err := st.ListItems(ctx, ItemFilter{LocationID: root.ID, Limit: 200})
				if err != nil {
					errCh <- fmt.Errorf("reader %d ListItems: %w", id, err)
					return
				}
				if total != len(items) {
					errCh <- fmt.Errorf("reader %d snapshot skew: total=%d len(items)=%d", id, total, len(items))
					return
				}
			}
		}(r)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}

	items, total, err := st.ListItems(ctx, ItemFilter{LocationID: root.ID, Limit: 200})
	if err != nil || total != 30 || len(items) != 30 {
		t.Fatalf("final subtree ListItems = (len=%d total=%d err=%v), want 30", len(items), total, err)
	}
}

func TestDBHardenR86_FirestoreOpenCanceledAndNilContextGuard(t *testing.T) {
	t.Parallel()

	//nolint:staticcheck // intentionally testing nil context guard
	if _, err := OpenFirestore(nil, "", "default"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("OpenFirestore(nil, empty project) err = %v, want ErrInvalid", err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := OpenFirestore(canceledCtx, "proj-r86", "default"); !errors.Is(err, context.Canceled) {
		t.Fatalf("OpenFirestore(canceled) err = %v, want context.Canceled", err)
	}
}

func TestDBHardenR86_FirestoreDocKeyAndTenantGuardsAllMethods(t *testing.T) {
	t.Parallel()

	emptyFS := &FirestoreStore{cache: make(map[string]*fsUserSnapshot)}
	unauthCtx := context.Background()
	badTenantCtx := WithUserID(context.Background(), "bad/tenant")
	tenantCtx := WithUserID(context.Background(), "tenant-r86")
	badKeys := []string{"", ".", "..", "a/b", `a\b`, "a\x00b", "a\nb", strings.Repeat("x", 257)}

	checkUnauth := func(name string, err error) {
		t.Helper()
		if !errors.Is(err, ErrUnauthorized) {
			t.Errorf("unauth %s err = %v, want ErrUnauthorized", name, err)
		}
	}
	checkInvalid := func(name string, err error) {
		t.Helper()
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("invalid %s err = %v, want ErrInvalid", name, err)
		}
	}

	// Unauthenticated callers must get ErrUnauthorized even on malformed doc keys.
	_, err := emptyFS.GetItem(unauthCtx, "a/b")
	checkUnauth("GetItem", err)
	_, err = emptyFS.UpdateItem(unauthCtx, "a/b", ItemInput{Title: "Book"})
	checkUnauth("UpdateItem", err)
	checkUnauth("DeleteItem", emptyFS.DeleteItem(unauthCtx, "a/b"))
	checkUnauth("SetItemEnrichment", emptyFS.SetItemEnrichment(unauthCtx, "a/b", "", "", "", "", "", "", nil, nil, "done", ""))
	checkUnauth("SetItemCover", emptyFS.SetItemCover(unauthCtx, "a/b", "c", ""))
	checkUnauth("ClearItemCover", emptyFS.ClearItemCover(unauthCtx, "a/b"))
	_, err = emptyFS.LoanItem(unauthCtx, "a/b", "reader-1", "")
	checkUnauth("LoanItem", err)
	_, err = emptyFS.ReturnItem(unauthCtx, "a/b")
	checkUnauth("ReturnItem", err)
	_, err = emptyFS.GetSeries(unauthCtx, "a/b")
	checkUnauth("GetSeries", err)
	_, err = emptyFS.UpdateSeries(unauthCtx, "a/b", "book", "pub", nil, "")
	checkUnauth("UpdateSeries", err)
	_, err = emptyFS.UpdateLocation(unauthCtx, "a/b", "Shelf", "", "")
	checkUnauth("UpdateLocation", err)
	checkUnauth("DeleteLocation", emptyFS.DeleteLocation(unauthCtx, "a/b"))
	_, err = emptyFS.UpdateLabel(unauthCtx, "a/b", "Tag", "#112233")
	checkUnauth("UpdateLabel", err)
	checkUnauth("DeleteLabel", emptyFS.DeleteLabel(unauthCtx, "a/b"))
	checkUnauth("SetScanImagePath", emptyFS.SetScanImagePath(unauthCtx, "a/b", "img.jpg"))
	checkUnauth("SetScanTriage", emptyFS.SetScanTriage(unauthCtx, "a/b", "{}"))
	checkUnauth("SetScanProgress", emptyFS.SetScanProgress(unauthCtx, "a/b", "{}"))
	_, err = emptyFS.SaveScanResults(unauthCtx, "a/b", "reviewing", "", nil)
	checkUnauth("SaveScanResults", err)
	_, err = emptyFS.AddScanCandidate(unauthCtx, "a/b", ScanCandidateInput{Title: "Book"})
	checkUnauth("AddScanCandidate", err)
	_, err = emptyFS.GetScanSession(unauthCtx, "a/b")
	checkUnauth("GetScanSession", err)
	_, err = emptyFS.GetScanCandidate(unauthCtx, "a/b", "c1")
	checkUnauth("GetScanCandidate", err)
	checkUnauth("ConfirmScanCandidate", emptyFS.ConfirmScanCandidate(unauthCtx, "a/b", "c1", "i1", ItemInput{}))
	checkUnauth("SetScanCandidateStatus", emptyFS.SetScanCandidateStatus(unauthCtx, "a/b", "c1", "skipped"))
	_, err = emptyFS.DeleteScanSession(unauthCtx, "a/b")
	checkUnauth("DeleteScanSession", err)

	// Invalid tenant UID returns ErrInvalid.
	_, err = emptyFS.GetItem(badTenantCtx, "ok-id")
	checkInvalid("badTenant GetItem", err)
	_, err = emptyFS.GetScanSession(badTenantCtx, "ok-id")
	checkInvalid("badTenant GetScanSession", err)
	_, err = emptyFS.GetSeries(badTenantCtx, "ok-id")
	checkInvalid("badTenant GetSeries", err)

	// Valid tenant with malformed document keys returns ErrInvalid before touching client.
	for _, k := range badKeys {
		if _, err := emptyFS.GetItem(tenantCtx, k); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "invalid item ID") {
			t.Errorf("GetItem(%q) = %v, want invalid item ID", k, err)
		}
		if _, err := emptyFS.UpdateItem(tenantCtx, k, ItemInput{Title: "Book"}); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "invalid item ID") {
			t.Errorf("UpdateItem(%q) = %v, want invalid item ID", k, err)
		}
		if err := emptyFS.DeleteItem(tenantCtx, k); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "invalid item ID") {
			t.Errorf("DeleteItem(%q) = %v, want invalid item ID", k, err)
		}
		if err := emptyFS.SetItemEnrichment(tenantCtx, k, "", "", "", "", "", "", nil, nil, "done", ""); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "invalid item ID") {
			t.Errorf("SetItemEnrichment(%q) = %v, want invalid item ID", k, err)
		}
		if err := emptyFS.SetItemCover(tenantCtx, k, "c", ""); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "invalid item ID") {
			t.Errorf("SetItemCover(%q) = %v, want invalid item ID", k, err)
		}
		if err := emptyFS.ClearItemCover(tenantCtx, k); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "invalid item ID") {
			t.Errorf("ClearItemCover(%q) = %v, want invalid item ID", k, err)
		}
		if _, err := emptyFS.LoanItem(tenantCtx, k, "reader-1", ""); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "invalid item ID") {
			t.Errorf("LoanItem(%q) = %v, want invalid item ID", k, err)
		}
		if _, err := emptyFS.ReturnItem(tenantCtx, k); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "invalid item ID") {
			t.Errorf("ReturnItem(%q) = %v, want invalid item ID", k, err)
		}
		if _, err := emptyFS.GetSeries(tenantCtx, k); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "invalid series ID") {
			t.Errorf("GetSeries(%q) = %v, want invalid series ID", k, err)
		}
		if _, err := emptyFS.UpdateSeries(tenantCtx, k, "book", "pub", nil, ""); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "invalid series ID") {
			t.Errorf("UpdateSeries(%q) = %v, want invalid series ID", k, err)
		}
		if _, err := emptyFS.UpdateLocation(tenantCtx, k, "Shelf", "", ""); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "invalid location ID") {
			t.Errorf("UpdateLocation(id=%q) = %v, want invalid location ID", k, err)
		}
		if k != "" {
			if _, err := emptyFS.UpdateLocation(tenantCtx, "loc-ok", "Shelf", "", k); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "invalid parent location ID") {
				t.Errorf("UpdateLocation(parent=%q) = %v, want invalid parent location ID", k, err)
			}
		}
		if err := emptyFS.DeleteLocation(tenantCtx, k); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "invalid location ID") {
			t.Errorf("DeleteLocation(%q) = %v, want invalid location ID", k, err)
		}
		if _, err := emptyFS.UpdateLabel(tenantCtx, k, "Tag", "#112233"); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "invalid label ID") {
			t.Errorf("UpdateLabel(%q) = %v, want invalid label ID", k, err)
		}
		if err := emptyFS.DeleteLabel(tenantCtx, k); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "invalid label ID") {
			t.Errorf("DeleteLabel(%q) = %v, want invalid label ID", k, err)
		}
		if err := emptyFS.SetScanImagePath(tenantCtx, k, "img.jpg"); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "invalid scan session ID") {
			t.Errorf("SetScanImagePath(%q) = %v, want invalid scan session ID", k, err)
		}
		if err := emptyFS.SetScanTriage(tenantCtx, k, "{}"); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "invalid scan session ID") {
			t.Errorf("SetScanTriage(%q) = %v, want invalid scan session ID", k, err)
		}
		if err := emptyFS.SetScanProgress(tenantCtx, k, "{}"); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "invalid scan session ID") {
			t.Errorf("SetScanProgress(%q) = %v, want invalid scan session ID", k, err)
		}
		if _, err := emptyFS.SaveScanResults(tenantCtx, k, "reviewing", "", nil); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "invalid scan session ID") {
			t.Errorf("SaveScanResults(%q) = %v, want invalid scan session ID", k, err)
		}
		if _, err := emptyFS.AddScanCandidate(tenantCtx, k, ScanCandidateInput{Title: "Book"}); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "invalid scan session ID") {
			t.Errorf("AddScanCandidate(%q) = %v, want invalid scan session ID", k, err)
		}
		if _, err := emptyFS.GetScanSession(tenantCtx, k); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "invalid scan session ID") {
			t.Errorf("GetScanSession(%q) = %v, want invalid scan session ID", k, err)
		}
		if _, err := emptyFS.GetScanCandidate(tenantCtx, k, "c-ok"); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "invalid scan session ID") {
			t.Errorf("GetScanCandidate(sess=%q) = %v, want invalid scan session ID", k, err)
		}
		if _, err := emptyFS.GetScanCandidate(tenantCtx, "s-ok", k); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "invalid scan candidate ID") {
			t.Errorf("GetScanCandidate(cand=%q) = %v, want invalid scan candidate ID", k, err)
		}
		if err := emptyFS.ConfirmScanCandidate(tenantCtx, k, "c-ok", "i-ok", ItemInput{}); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "invalid scan session ID") {
			t.Errorf("ConfirmScanCandidate(sess=%q) = %v, want invalid scan session ID", k, err)
		}
		if err := emptyFS.ConfirmScanCandidate(tenantCtx, "s-ok", k, "i-ok", ItemInput{}); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "invalid scan candidate ID") {
			t.Errorf("ConfirmScanCandidate(cand=%q) = %v, want invalid scan candidate ID", k, err)
		}
		if err := emptyFS.SetScanCandidateStatus(tenantCtx, k, "c-ok", "skipped"); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "invalid scan session ID") {
			t.Errorf("SetScanCandidateStatus(sess=%q) = %v, want invalid scan session ID", k, err)
		}
		if err := emptyFS.SetScanCandidateStatus(tenantCtx, "s-ok", k, "skipped"); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "invalid scan candidate ID") {
			t.Errorf("SetScanCandidateStatus(cand=%q) = %v, want invalid scan candidate ID", k, err)
		}
		if _, err := emptyFS.DeleteScanSession(tenantCtx, k); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "invalid scan session ID") {
			t.Errorf("DeleteScanSession(%q) = %v, want invalid scan session ID", k, err)
		}
	}
}

func TestDBHardenR86_FirestoreBulkImportPointerIsolationRace(t *testing.T) {
	t.Parallel()

	year := 2024
	pages := 120
	var capturedYear, capturedPages int
	var mu sync.Mutex

	fsStore := &FirestoreStore{
		cache: make(map[string]*fsUserSnapshot),
		snapshotLoader: func(_ context.Context, _ string) (*fsUserSnapshot, error) {
			return &fsUserSnapshot{}, nil
		},
		bulkImportWriter: func(_ context.Context, _ string, doc fsItemDoc) error {
			mu.Lock()
			if doc.PublishedYear != nil {
				capturedYear = *doc.PublishedYear
				*doc.PublishedYear = 1999
			}
			if doc.PageCount != nil {
				capturedPages = *doc.PageCount
				*doc.PageCount = 1
			}
			mu.Unlock()
			return nil
		},
	}

	const workers = 16
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(id int) {
			defer wg.Done()
			ctx := WithUserID(context.Background(), fmt.Sprintf("tenant-r86-%d", id))
			res, err := fsStore.BulkImportItems(ctx, []ImportItemRow{
				{
					Line: 1,
					Input: ItemInput{
						Title:         fmt.Sprintf("Import Item %d", id),
						PublishedYear: &year,
						PageCount:     &pages,
					},
				},
			})
			if err != nil {
				t.Errorf("worker %d BulkImportItems err: %v", id, err)
				return
			}
			if res.Summary.Created != 1 {
				t.Errorf("worker %d created = %d, want 1", id, res.Summary.Created)
			}
		}(i)
	}
	wg.Wait()

	if year != 2024 || pages != 120 {
		t.Fatalf("caller pointers mutated: year=%d pages=%d, want 2024/120", year, pages)
	}
	if capturedYear != 2024 || capturedPages != 120 {
		t.Fatalf("captured values unexpected: year=%d pages=%d, want 2024/120", capturedYear, capturedPages)
	}
}

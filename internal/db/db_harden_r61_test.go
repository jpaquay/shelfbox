package db

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
)

func TestDBHardenR61_SQLiteNilGuardsAndStripNilCtx(t *testing.T) {
	ctx := context.Background()

	// Nil SQLiteStore.BulkImportItems must fail cleanly with ErrInvalid instead of panicking.
	var nilStore *SQLiteStore
	if _, err := nilStore.BulkImportItems(ctx, []ImportItemRow{{Line: 1, Input: ItemInput{Title: "Item R61"}}}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("nil BulkImportItems err = %v, want ErrInvalid", err)
	}

	st, err := Open(ctx, filepath.Join(t.TempDir(), "r61.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	if err := st.SetSetting(ctx, "api_key_r61", "dummy-value-r61"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}

	// Nil context guards on quota/daily cap and BulkImportItems.
	//nolint:staticcheck // intentionally testing nil context guard
	if v, ok, err := st.IncrementQuotaIfUnderLimit(nil, "q_r61", 2); err != nil || !ok || v != 1 {
		t.Fatalf("IncrementQuotaIfUnderLimit(nil) = (%d, %v, %v), want (1, true, nil)", v, ok, err)
	}
	//nolint:staticcheck // intentionally testing nil context guard
	if ok, err := st.ReserveGlobalDailyCap(nil, "cap_r61", "2027-02-01", 2); err != nil || !ok {
		t.Fatalf("ReserveGlobalDailyCap(nil) = (%v, %v), want (true, nil)", ok, err)
	}
	//nolint:staticcheck // intentionally testing nil context guard
	if res, err := st.BulkImportItems(nil, []ImportItemRow{{Line: 1, Input: ItemInput{Title: "NilCtx Item R61"}}}); err != nil || res.Summary.Created != 1 {
		t.Fatalf("BulkImportItems(nil) = (%+v, %v), want 1 created", res, err)
	}

	// Backup and StripSettingFromSQLiteFile with nil context.
	backupPath := filepath.Join(t.TempDir(), "r61-backup.db")
	if err := st.BackupTo(ctx, backupPath); err != nil {
		t.Fatalf("BackupTo: %v", err)
	}
	//nolint:staticcheck // intentionally testing nil context guard
	if err := StripSettingFromSQLiteFile(nil, backupPath, "api_key_r61"); err != nil {
		t.Fatalf("StripSettingFromSQLiteFile(nil): %v", err)
	}

	reopened, err := Open(ctx, backupPath)
	if err != nil {
		t.Fatalf("Open backup: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	got, err := reopened.GetSetting(ctx, "api_key_r61")
	if err != nil || got != "" {
		t.Fatalf("expected stripped setting to be empty, got (%q, %v)", got, err)
	}
}

func TestDBHardenR61_SQLiteBulkImportCanceledStopsEarly(t *testing.T) {
	st := openTestStore(t)

	// Even when all rows are invalid, a canceled context must abort immediately.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	rows := []ImportItemRow{
		{Line: 1, Input: ItemInput{Title: ""}},
		{Line: 2, Input: ItemInput{Title: ""}},
	}
	if _, err := st.BulkImportItems(canceled, rows); !errors.Is(err, context.Canceled) {
		t.Fatalf("BulkImportItems(canceled) err = %v, want context.Canceled", err)
	}
}

func TestDBHardenR61_FirestoreNilAndTenantIsolationGuards(t *testing.T) {
	ctx := WithUserID(context.Background(), "tenant-r61")
	badCtx := WithUserID(context.Background(), "tenant/../escape")
	unauthCtx := context.Background()

	var nilFS *FirestoreStore
	if _, err := nilFS.userDoc(unauthCtx); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("nil userDoc(unauth) err = %v, want ErrUnauthorized", err)
	}
	if _, err := nilFS.userDoc(badCtx); !errors.Is(err, ErrInvalid) {
		t.Fatalf("nil userDoc(bad) err = %v, want ErrInvalid", err)
	}
	if _, err := nilFS.userDoc(ctx); !errors.Is(err, ErrInvalid) {
		t.Fatalf("nil userDoc(valid) err = %v, want ErrInvalid", err)
	}
	if _, err := nilFS.GetCatalogCache(ctx, "9782000000012", "en"); err != nil {
		t.Fatalf("nil GetCatalogCache err = %v, want nil", err)
	}
	if err := nilFS.PutCatalogCache(ctx, CatalogCacheEntry{ISBN13: "9782000000012"}); err != nil {
		t.Fatalf("nil PutCatalogCache err = %v, want nil", err)
	}
	if _, _, err := nilFS.IncrementQuotaIfUnderLimit(ctx, "q_r61", 1); err == nil {
		t.Fatal("expected error from nil IncrementQuotaIfUnderLimit")
	}
	if _, err := nilFS.ReserveGlobalDailyCap(ctx, "cap_r61", "2027-02-01", 1); err == nil {
		t.Fatal("expected error from nil ReserveGlobalDailyCap")
	}
	if _, err := nilFS.BulkImportItems(ctx, []ImportItemRow{{Line: 1, Input: ItemInput{Title: "Item R61"}}}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("nil BulkImportItems err = %v, want ErrInvalid", err)
	}

	// Nil-client FirestoreStore methods must return ErrInvalid instead of panicking.
	emptyFS := &FirestoreStore{cache: make(map[string]*fsUserSnapshot)}
	if _, err := emptyFS.GetSetting(ctx, "k"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty GetSetting err = %v, want ErrInvalid", err)
	}
	if err := emptyFS.SetSetting(ctx, "k", "v"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty SetSetting err = %v, want ErrInvalid", err)
	}
	if _, err := emptyFS.GetItem(ctx, "i1"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty GetItem err = %v, want ErrInvalid", err)
	}
	if _, err := emptyFS.UpdateItem(ctx, "i1", ItemInput{Title: "Valid Title", SeriesName: "Series R61"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty UpdateItem err = %v, want ErrInvalid", err)
	}
	if err := emptyFS.refreshScanSessionStatus(ctx, "s1"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty refreshScanSessionStatus err = %v, want ErrInvalid", err)
	}

	// hydrateSingleDoc must reject malformed tenant UIDs before cache lookup.
	if _, err := emptyFS.hydrateSingleDoc(badCtx, fsItemDoc{ID: "i1", Title: "Item R61"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("hydrateSingleDoc(badCtx) err = %v, want ErrInvalid", err)
	}

	// Concurrent nil-receiver/nil-client checks must stay race-free.
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			if id%2 == 0 {
				_, _ = nilFS.userDoc(ctx)
				_, _ = emptyFS.hydrateSingleDoc(badCtx, fsItemDoc{ID: "i1"})
			} else {
				_, _ = emptyFS.GetSetting(ctx, "k")
				_, _ = nilFS.BulkImportItems(ctx, []ImportItemRow{{Line: 1, Input: ItemInput{Title: "T"}}})
			}
		}(i)
	}
	wg.Wait()
}

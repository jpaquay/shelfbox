package db

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

func TestDBHardenR50_SQLiteNilGuardsAndNilContextOpen(t *testing.T) {
	var nilStore *SQLiteStore
	ctx := context.Background()

	if _, err := nilStore.GetSetting(ctx, "k"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("nil GetSetting err = %v, want ErrInvalid", err)
	}
	if err := nilStore.SetSetting(ctx, "k", "v"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("nil SetSetting err = %v, want ErrInvalid", err)
	}
	if _, err := nilStore.GetStats(ctx); !errors.Is(err, ErrInvalid) {
		t.Fatalf("nil GetStats err = %v, want ErrInvalid", err)
	}
	if _, _, err := nilStore.IncrementQuotaIfUnderLimit(ctx, "k", 1); !errors.Is(err, ErrInvalid) {
		t.Fatalf("nil IncrementQuotaIfUnderLimit err = %v, want ErrInvalid", err)
	}
	if _, err := nilStore.ReserveGlobalDailyCap(ctx, "k", "2027-01-01", 1); !errors.Is(err, ErrInvalid) {
		t.Fatalf("nil ReserveGlobalDailyCap err = %v, want ErrInvalid", err)
	}

	// Open with nil context and a path containing URI meta-characters (?, #, %).
	metaDir := filepath.Join(t.TempDir(), "sub?dir#1%20")
	dbPath := filepath.Join(metaDir, "shelfbox.db")
	st, err := Open(nil, dbPath) //nolint:staticcheck
	if err != nil {
		t.Fatalf("Open with nil ctx and URI meta-chars: %v", err)
	}
	defer func() { _ = st.Close() }()

	if err := st.SetSetting(ctx, "probe", "dummy-key-r50"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	got, err := st.GetSetting(ctx, "probe")
	if err != nil || got != "dummy-key-r50" {
		t.Fatalf("GetSetting = (%q, %v), want (dummy-key-r50, nil)", got, err)
	}
	if st.readDB != st.db {
		t.Fatalf("expected URI meta-char path to reuse primary db handle instead of building ?mode=ro URI")
	}
}

func TestDBHardenR50_SQLiteAndHelpersCrossLayerInvariants(t *testing.T) {
	// CoverURLForItem must sanitize backslash-separated shared cover paths.
	gotURL := CoverURLForItem("item-1", `shared:..\..\secret\abcdef1234567890.jpg`)
	wantURL := "/api/items/item-1/cover?v=abcdef123456"
	if gotURL != wantURL {
		t.Fatalf("CoverURLForItem(backslash) = %q, want %q", gotURL, wantURL)
	}
	if u := CoverURLForItem("item-1", `shared:..\..\`); u != "/api/items/item-1/cover" {
		t.Fatalf("CoverURLForItem(trailing backslash) = %q, want base URL", u)
	}

	// boundedSearchTerms must cleanly drop partial trailing 4-byte UTF-8 rune.
	longEmoji := strings.Repeat("a", maxSearchQueryBytes-2) + "😀"
	terms := boundedSearchTerms(longEmoji)
	if len(terms) != 1 || !utf8.ValidString(terms[0]) || len(terms[0]) != maxSearchQueryBytes-2 {
		t.Fatalf("boundedSearchTerms(4-byte) = %v, want single valid ASCII prefix", terms)
	}

	// Deterministic location ordering tie-break by ID for identical paths.
	locs := buildLocationTree([]Location{
		{ID: "loc-b", Name: "Shelf"},
		{ID: "loc-a", Name: "shelf"},
		{ID: "loc-c", Name: "SHELF"},
	})
	gotIDs := []string{locs[0].ID, locs[1].ID, locs[2].ID}
	wantIDs := []string{"loc-a", "loc-b", "loc-c"}
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("buildLocationTree tie-break order = %v, want %v", gotIDs, wantIDs)
	}

	// SQLite ListLocations must use the same deterministic ordering.
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "r50-locs.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	if _, err := st.CreateLocation(ctx, "Room", "", ""); err != nil {
		t.Fatalf("CreateLocation 1: %v", err)
	}
	if _, err := st.CreateLocation(ctx, "room", "", ""); err != nil {
		t.Fatalf("CreateLocation 2: %v", err)
	}
	listed, err := st.ListLocations(ctx)
	if err != nil || len(listed) != 2 {
		t.Fatalf("ListLocations: len=%d err=%v", len(listed), err)
	}
	if listed[0].ID >= listed[1].ID {
		t.Fatalf("SQLite ListLocations tie-break not sorted by ID: %q >= %q", listed[0].ID, listed[1].ID)
	}

	// AddScanCandidate on a missing session must return ErrNotFound.
	if _, err := st.AddScanCandidate(ctx, "missing-session-r50", ScanCandidateInput{Title: "Item"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("AddScanCandidate(missing) err = %v, want ErrNotFound", err)
	}
}

func TestDBHardenR50_SQLiteSeriesMetricsLimitAndRace(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "r50-series.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Seed 505 items via BulkImportItems (3 batches of <=200) to confirm GetSeries no longer caps at 500.
	const totalVols = 505
	var seriesID string
	for start := 1; start <= totalVols; start += MaxBulkImportRows {
		end := min(start+MaxBulkImportRows-1, totalVols)
		rows := make([]ImportItemRow, 0, end-start+1)
		for v := start; v <= end; v++ {
			rows = append(rows, ImportItemRow{
				Line: v,
				Input: ItemInput{
					Title:        fmt.Sprintf("Volume %d", v),
					SeriesName:   "Long Series R50",
					VolumeNumber: fmt.Sprintf("%d", v),
					ItemType:     "comic",
				},
			})
		}
		if _, err := st.BulkImportItems(ctx, rows); err != nil {
			t.Fatalf("BulkImportItems %d-%d: %v", start, end, err)
		}
	}

	seriesList, err := st.ListSeries(ctx)
	if err != nil || len(seriesList) != 1 {
		t.Fatalf("ListSeries: len=%d err=%v", len(seriesList), err)
	}
	seriesID = seriesList[0].ID

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sr, err := st.GetSeries(ctx, seriesID)
			if err != nil {
				t.Errorf("GetSeries err: %v", err)
				return
			}
			if sr.OwnedCount != totalVols || len(sr.Items) != totalVols {
				t.Errorf("GetSeries owned=%d items=%d, want %d (must not truncate at 500)", sr.OwnedCount, len(sr.Items), totalVols)
			}
		}()
	}
	wg.Wait()
}

func TestDBHardenR50_FirestoreNilSnapshotAndInvalidTenantGuards(t *testing.T) {
	ctx := WithUserID(context.Background(), "tenant-r50")
	fsStore := &FirestoreStore{
		cache: make(map[string]*fsUserSnapshot),
		snapshotLoader: func(_ context.Context, _ string) (*fsUserSnapshot, error) {
			return nil, nil
		},
	}

	// nil snapshot from loader must return an explicit error instead of panicking callers.
	if _, err := fsStore.GetStats(ctx); err == nil {
		t.Fatal("expected error from GetStats when snapshotLoader returns nil snapshot")
	}

	// ensureSeries must reject traversal/invalid tenant UIDs with ErrInvalid.
	badCtx := WithUserID(context.Background(), "bad/uid")
	if _, err := fsStore.ensureSeries(badCtx, "Series R50", "book", "Pub"); err == nil {
		t.Fatal("expected error from ensureSeries with invalid tenant UID")
	}
}

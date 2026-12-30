package db

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func TestISBNNormalizationAndSwappedPairHardening(t *testing.T) {
	// NormalizeISBN strips invisible/unicode formatting separators without dropping invalid letters.
	cases := []struct {
		raw  string
		want string
	}{
		{"\ufeff978\u00ad0\u2212306\u200b40615\u200c7\r\n", "9780306406157"},
		{"  0\u200d306\t40615\u00a02  ", "0306406152"},
		{"978030640615A", "978030640615A"},
	}
	for _, tc := range cases {
		if got := NormalizeISBN(tc.raw); got != tc.want {
			t.Fatalf("NormalizeISBN(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	// Both fields populated but reversed should swap cleanly in NormalizeAndValidateISBNs and normalizeISBNPair.
	got10, got13, err := NormalizeAndValidateISBNs("978-0-306-40615-7", "0-306-40615-2")
	if err != nil {
		t.Fatalf("swapped valid pair unexpected error: %v", err)
	}
	if got10 != "0306406152" || got13 != "9780306406157" {
		t.Fatalf("swapped valid pair = (%q, %q), want (0306406152, 9780306406157)", got10, got13)
	}
	p10, p13 := normalizeISBNPair("978-0-306-40615-7", "0-306-40615-2")
	if p10 != "0306406152" || p13 != "9780306406157" {
		t.Fatalf("normalizeISBNPair swapped = (%q, %q), want (0306406152, 9780306406157)", p10, p13)
	}

	// Mismatched reversed pair still fails.
	if _, _, err := NormalizeAndValidateISBNs("978-2-87764-246-0", "0-306-40615-2"); err == nil {
		t.Fatal("expected error for mismatched reversed ISBN pair")
	}

	// Invisible formatting chars inside valid ISBN-13 validate cleanly.
	_, inv13, err := NormalizeAndValidateISBNs("", "\ufeff978\u00ad0\u200b306\u221240615\u200d7")
	if err != nil || inv13 != "9780306406157" {
		t.Fatalf("invisible chars ISBN-13 = (%q, %v), want (9780306406157, nil)", inv13, err)
	}

	// Legacy swapped records are indexed properly for duplicate detection.
	by13 := make(map[string]string)
	by10 := make(map[string]string)
	indexExistingISBNs(by13, by10, "legacy-1", "978-0-306-40615-7", "")
	if dupID, ok := findDuplicateISBN(by13, by10, "0306406152", "9780306406157"); !ok || dupID != "legacy-1" {
		t.Fatalf("legacy swapped isbn10=isbn13 not detected: ok=%v dupID=%q", ok, dupID)
	}
	indexExistingISBNs(by13, by10, "legacy-2", "", "0-201-63361-2")
	if dupID, ok := findDuplicateISBN(by13, by10, "0201633612", "9780201633610"); !ok || dupID != "legacy-2" {
		t.Fatalf("legacy swapped isbn13=isbn10 not detected: ok=%v dupID=%q", ok, dupID)
	}
	indexExistingISBNs(by13, by10, "legacy-3", "978-2-87764-246-0", "2-87764-246-9")
	if dupID, ok := findDuplicateISBN(by13, by10, "", "9782877642460"); !ok || dupID != "legacy-3" {
		t.Fatalf("legacy swapped both-populated not detected: ok=%v dupID=%q", ok, dupID)
	}
}

func TestSQLiteFilterNormalizationPaginationAndBounds(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	loc, err := st.CreateLocation(ctx, "Main Shelf", "", "")
	if err != nil {
		t.Fatalf("CreateLocation: %v", err)
	}
	lbl, err := st.CreateLabel(ctx, "SciFi", "#112233")
	if err != nil {
		t.Fatalf("CreateLabel: %v", err)
	}

	// Bulk import trims LocationID and catches invisible-char duplicate ISBNs.
	impRes, err := st.BulkImportItems(ctx, []ImportItemRow{
		{Line: 1, Input: ItemInput{
			Title:         "Dune",
			ItemType:      "BOOK",
			ReadingStatus: "READ",
			ISBN10:        "0-306-40615-2",
			LocationID:    "  " + loc.ID + "  ",
			LabelIDs:      []string{"  " + lbl.ID + "  ", lbl.ID, ""},
		}},
		{Line: 2, Input: ItemInput{
			Title:  "Dune Dup",
			ISBN13: "\ufeff978\u00ad0\u200b306\u221240615-7",
		}},
	})
	if err != nil {
		t.Fatalf("BulkImportItems: %v", err)
	}
	if impRes.Summary.Created != 1 || impRes.Summary.DuplicateSkipped != 1 {
		t.Fatalf("unexpected import summary: %+v", impRes.Summary)
	}

	created, err := st.GetItem(ctx, impRes.Results[0].ItemID)
	if err != nil {
		t.Fatalf("GetItem: %v", err)
	}
	if created.LocationID != loc.ID {
		t.Fatalf("LocationID = %q, want trimmed %q", created.LocationID, loc.ID)
	}
	if err := st.SetItemCover(ctx, created.ID, "dune.jpg", ""); err != nil {
		t.Fatalf("SetItemCover: %v", err)
	}

	// Mixed-case & whitespace-padded filters and sort normalize consistently.
	items, total, err := st.ListItems(ctx, ItemFilter{
		ItemType:      "  BOOK ",
		ReadingStatus: " READ\t",
		CoverStatus:   " WITH_COVER ",
		LabelID:       " " + lbl.ID + " ",
		LocationID:    " " + loc.ID + " ",
		Sort:          " TITLE_ASC ",
		Limit:         MaxListItemsLimit + 500, // clamped to MaxListItemsLimit
		Offset:        -10,                     // clamped to 0
	})
	if err != nil {
		t.Fatalf("ListItems normalized filters: %v", err)
	}
	if total != 1 || len(items) != 1 || items[0].ID != created.ID {
		t.Fatalf("ListItems normalized filters = total:%d len:%d, want 1", total, len(items))
	}

	// MaxInt offset returns empty slice with accurate total.
	empty, total, err := st.ListItems(ctx, ItemFilter{Offset: math.MaxInt, Limit: 10})
	if err != nil {
		t.Fatalf("ListItems MaxInt offset: %v", err)
	}
	if total != 1 || len(empty) != 0 || empty == nil {
		t.Fatalf("ListItems MaxInt offset = total:%d len:%d nil:%v", total, len(empty), empty == nil)
	}

	// Pagination helper bounds: limit > MaxListItemsLimit clamps to MaxListItemsLimit (not 200).
	if got := normalizeListLimit(0); got != DefaultListItemsLimit {
		t.Fatalf("normalizeListLimit(0) = %d, want %d", got, DefaultListItemsLimit)
	}
	if got := normalizeListLimit(-5); got != DefaultListItemsLimit {
		t.Fatalf("normalizeListLimit(-5) = %d, want %d", got, DefaultListItemsLimit)
	}
	if got := normalizeListLimit(MaxListItemsLimit + 1); got != MaxListItemsLimit {
		t.Fatalf("normalizeListLimit(max+1) = %d, want %d", got, MaxListItemsLimit)
	}
	if got := normalizeListOffset(-3); got != 0 {
		t.Fatalf("normalizeListOffset(-3) = %d, want 0", got)
	}

	// Label max length rejected.
	tooLong := strings.Repeat("a", maxLabelNameRunes+1)
	if _, err := st.CreateLabel(ctx, tooLong, "#112233"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("CreateLabel oversized expected ErrInvalid, got %v", err)
	}
	if _, err := st.UpdateLabel(ctx, lbl.ID, tooLong, "#112233"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("UpdateLabel oversized expected ErrInvalid, got %v", err)
	}

	// ListItemsNeedingEnrichment and ListScanSessions clamp oversized limits cleanly.
	if _, err := st.ListItemsNeedingEnrichment(ctx, MaxListItemsLimit+1000); err != nil {
		t.Fatalf("ListItemsNeedingEnrichment oversized limit: %v", err)
	}
	if _, err := st.ListScanSessions(ctx, MaxListScanSessionsLimit+1000); err != nil {
		t.Fatalf("ListScanSessions oversized limit: %v", err)
	}
}

func TestFirestoreFilterNormalizationAndLabelSortHardening(t *testing.T) {
	fsStore := &FirestoreStore{
		cache: make(map[string]*fsUserSnapshot),
		snapshotLoader: func(_ context.Context, _ string) (*fsUserSnapshot, error) {
			return &fsUserSnapshot{
				labels: []fsLabelDoc{
					{ID: "l3", Name: "zebra", Color: "#000000"},
					{ID: "l1", Name: "Alpha", Color: "#111111"},
					{ID: "l2", Name: "beta", Color: "#222222"},
				},
				items: []fsItemDoc{
					{ID: "i1", Title: "One", ItemType: "Comic", ReadingStatus: "READ", CoverPath: "1.jpg", LabelIDs: []string{"l1"}, UpdatedAt: "2026-01-01T00:00:00Z"},
					{ID: "i2", Title: "Two", ItemType: "book", ReadingStatus: "unread", UpdatedAt: "2026-01-02T00:00:00Z"},
				},
			}, nil
		},
	}
	ctx := WithUserID(context.Background(), "harden-user")

	// Labels sorted case-insensitively ascending, matching SQLite.
	labels, err := fsStore.ListLabels(ctx)
	if err != nil {
		t.Fatalf("ListLabels: %v", err)
	}
	gotNames := []string{labels[0].Name, labels[1].Name, labels[2].Name}
	wantNames := []string{"Alpha", "beta", "zebra"}
	if !reflect.DeepEqual(gotNames, wantNames) {
		t.Fatalf("ListLabels order = %v, want %v", gotNames, wantNames)
	}

	// Mixed-case item_type/reading_status/cover_status/sort filters match legacy docs.
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			items, total, err := fsStore.ListItems(ctx, ItemFilter{
				ItemType:      "  COMIC ",
				ReadingStatus: " read ",
				CoverStatus:   " WITH_COVER ",
				LabelID:       " l1 ",
				Sort:          " TITLE_ASC ",
				Limit:         MaxListItemsLimit + 999,
				Offset:        -4,
			})
			if err != nil {
				errs <- err
				return
			}
			if total != 1 || len(items) != 1 || items[0].ID != "i1" {
				errs <- fmt.Errorf("unexpected result: total=%d items=%+v", total, items)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	// CreateLabel/UpdateLabel enforce maxLabelNameRunes.
	if _, err := fsStore.CreateLabel(ctx, strings.Repeat("é", maxLabelNameRunes+1), "#112233"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("Firestore CreateLabel oversized expected ErrInvalid, got %v", err)
	}
	if _, err := fsStore.UpdateLabel(ctx, "l1", strings.Repeat("é", maxLabelNameRunes+1), "#112233"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("Firestore UpdateLabel oversized expected ErrInvalid, got %v", err)
	}
}

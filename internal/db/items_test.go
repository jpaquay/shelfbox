package db

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

func intPtr(v int) *int    { return &v }
func boolPtr(v bool) *bool { return &v }

func TestItemsCRUDLifecycleAndRelations(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	// Missing/empty ID on GetItem
	for _, badID := range []string{"", "non-existent-item-id"} {
		if _, err := st.GetItem(ctx, badID); !errors.Is(err, ErrNotFound) {
			t.Errorf("GetItem(%q) expected ErrNotFound, got %v", badID, err)
		}
	}

	loc, err := st.CreateLocation(ctx, "Office", "", "")
	if err != nil {
		t.Fatalf("CreateLocation: %v", err)
	}
	lbZ, err := st.CreateLabel(ctx, "Zeta", "#111111")
	if err != nil {
		t.Fatalf("CreateLabel zeta: %v", err)
	}
	lbA, err := st.CreateLabel(ctx, "Alpha", "#222222")
	if err != nil {
		t.Fatalf("CreateLabel alpha: %v", err)
	}

	// CreateItem with all fields populated + duplicate/blank label IDs
	created, err := st.CreateItem(ctx, ItemInput{
		Title:          "  The Hobbit  ",
		Subtitle:       "There and Back Again",
		ItemType:       "BOOK",
		SeriesName:     "Middle-earth",
		VolumeNumber:   "1",
		Authors:        "J.R.R. Tolkien",
		Illustrators:   "Alan Lee",
		Publisher:      "Allen & Unwin",
		PublishedYear:  intPtr(1937),
		ISBN10:         "0-04-823188-6",
		ISBN13:         "978-0-04-823188-2",
		Language:       "EN",
		PageCount:      intPtr(310),
		Summary:        "A hobbit goes on an adventure.",
		Notes:          "First shelf copy",
		LocationID:     loc.ID,
		ReadingStatus:  "READ",
		Rating:         5,
		LoanedTo:       "Sam",
		LoanedAt:       "2026-01-01T00:00:00Z",
		LoanDueAt:      "2026-02-01",
		CoverSourceURL: "https://example.invalid/hobbit.jpg",
		LabelIDs:       []string{lbZ.ID, "", "   ", lbA.ID, lbZ.ID},
	})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}

	if created.Title != "The Hobbit" || created.ItemType != "book" || created.ReadingStatus != "read" {
		t.Fatalf("unexpected core fields: %+v", created)
	}
	if created.Language != "en" {
		t.Errorf("Language = %q, want %q", created.Language, "en")
	}
	if created.EnrichStatus != "pending" {
		t.Errorf("default EnrichStatus = %q, want %q", created.EnrichStatus, "pending")
	}
	if created.PublishedYear == nil || *created.PublishedYear != 1937 {
		t.Errorf("PublishedYear = %v, want 1937", created.PublishedYear)
	}
	if created.PageCount == nil || *created.PageCount != 310 {
		t.Errorf("PageCount = %v, want 310", created.PageCount)
	}
	if created.VolumeNumSort == nil || *created.VolumeNumSort != 1 {
		t.Errorf("VolumeNumSort = %v, want 1", created.VolumeNumSort)
	}
	if created.SeriesID == "" || created.LocationPath != "Office" {
		t.Errorf("SeriesID=%q LocationPath=%q, want non-empty/'Office'", created.SeriesID, created.LocationPath)
	}
	if created.CoverURL != "" {
		t.Errorf("CoverURL = %q, want empty when CoverPath is empty", created.CoverURL)
	}
	// Labels deduplicated and sorted case-insensitively
	if len(created.Labels) != 2 || created.Labels[0].ID != lbA.ID || created.Labels[1].ID != lbZ.ID {
		t.Fatalf("Labels = %+v, want [Alpha, Zeta]", created.Labels)
	}

	// UpdateItem with LabelIDs == nil preserves existing labels and empty CoverSourceURL preserves cover URL
	updated, err := st.UpdateItem(ctx, created.ID, ItemInput{
		Title:        "The Hobbit (Illustrated)",
		ItemType:     "book",
		SeriesName:   "Middle-earth",
		VolumeNumber: "1",
		LabelIDs:     nil,
	})
	if err != nil {
		t.Fatalf("UpdateItem preserve labels: %v", err)
	}
	if updated.EnrichStatus != "manual" {
		t.Errorf("UpdateItem default EnrichStatus = %q, want %q", updated.EnrichStatus, "manual")
	}
	if updated.CoverSourceURL != "https://example.invalid/hobbit.jpg" {
		t.Errorf("CoverSourceURL = %q, want preserved URL", updated.CoverSourceURL)
	}
	if len(updated.Labels) != 2 {
		t.Errorf("expected preserved labels (2), got %d", len(updated.Labels))
	}

	// UpdateItem with LabelIDs == []string{} clears all labels, overwrites CoverSourceURL, clears SeriesName
	cleared, err := st.UpdateItem(ctx, created.ID, ItemInput{
		Title:          "The Hobbit (Standalone)",
		CoverSourceURL: "https://example.invalid/new.jpg",
		LabelIDs:       []string{},
	})
	if err != nil {
		t.Fatalf("UpdateItem clear labels: %v", err)
	}
	if len(cleared.Labels) != 0 {
		t.Errorf("expected cleared labels (0), got %+v", cleared.Labels)
	}
	if cleared.CoverSourceURL != "https://example.invalid/new.jpg" {
		t.Errorf("CoverSourceURL = %q, want new URL", cleared.CoverSourceURL)
	}
	if cleared.SeriesID != "" {
		t.Errorf("SeriesID = %q, want empty after clearing series name", cleared.SeriesID)
	}

	// Re-attach label then DeleteItem cascades item_labels and removes from FTS
	if _, err := st.UpdateItem(ctx, created.ID, ItemInput{
		Title:    "The Hobbit (Standalone)",
		LabelIDs: []string{lbA.ID},
	}); err != nil {
		t.Fatalf("UpdateItem re-attach label: %v", err)
	}
	if err := st.DeleteItem(ctx, created.ID); err != nil {
		t.Fatalf("DeleteItem: %v", err)
	}
	if _, err := st.GetItem(ctx, created.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("GetItem after delete expected ErrNotFound, got %v", err)
	}
	gotLbA, err := st.GetLabel(ctx, lbA.ID)
	if err != nil {
		t.Fatalf("GetLabel after item delete: %v", err)
	}
	if gotLbA.ItemCount != 0 {
		t.Errorf("lbA.ItemCount = %d, want 0 after item delete", gotLbA.ItemCount)
	}
	found, total, err := st.ListItems(ctx, ItemFilter{Query: "Hobbit"})
	if err != nil {
		t.Fatalf("ListItems FTS after delete: %v", err)
	}
	if total != 0 || len(found) != 0 {
		t.Errorf("expected deleted item absent from FTS, got total=%d len=%d", total, len(found))
	}
}

func TestItemsFieldTruncationAndInvalidLocationFK(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	longTitle := strings.Repeat("a", maxItemTitleRunes+50)
	longLang := strings.Repeat("fr", 20)
	longVol := strings.Repeat("9", 100)

	it, err := st.CreateItem(ctx, ItemInput{
		Title:        longTitle,
		Language:     longLang,
		VolumeNumber: longVol,
	})
	if err != nil {
		t.Fatalf("CreateItem long fields: %v", err)
	}
	if utf8.RuneCountInString(it.Title) != maxItemTitleRunes {
		t.Errorf("Title rune len = %d, want %d", utf8.RuneCountInString(it.Title), maxItemTitleRunes)
	}
	if utf8.RuneCountInString(it.Language) != 16 {
		t.Errorf("Language rune len = %d, want 16", utf8.RuneCountInString(it.Language))
	}
	if utf8.RuneCountInString(it.VolumeNumber) != 64 {
		t.Errorf("VolumeNumber rune len = %d, want 64", utf8.RuneCountInString(it.VolumeNumber))
	}

	// Non-existent location_id violates foreign key constraint
	if _, err := st.CreateItem(ctx, ItemInput{
		Title:      "Bad FK Item",
		LocationID: "does-not-exist",
	}); err == nil {
		t.Fatal("expected foreign key error for non-existent LocationID, got nil")
	}
}

func TestItemsCoverEnrichmentAndNeedingEnrichment(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	it, err := st.CreateItem(ctx, ItemInput{
		Title:     "Enrich Me",
		Publisher: "Original Pub",
		ISBN13:    "9780000000001",
	})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}

	// SetItemEnrichment fills empty fields without overwriting existing Publisher/ISBN13
	if err := st.SetItemEnrichment(
		ctx, it.ID,
		"shared:abcdef1234567890.jpg", "https://example.invalid/cover.jpg",
		"Fetched summary",
		"0000000001", "9789999999999",
		"New Pub",
		intPtr(2020), intPtr(240),
		"done", "",
	); err != nil {
		t.Fatalf("SetItemEnrichment: %v", err)
	}

	got, err := st.GetItem(ctx, it.ID)
	if err != nil {
		t.Fatalf("GetItem after enrich: %v", err)
	}
	if got.Publisher != "Original Pub" {
		t.Errorf("Publisher overwritten: got %q, want %q", got.Publisher, "Original Pub")
	}
	if got.ISBN13 != "9780000000001" {
		t.Errorf("ISBN13 overwritten: got %q, want %q", got.ISBN13, "9780000000001")
	}
	if got.ISBN10 != "0000000001" || got.Summary != "Fetched summary" {
		t.Errorf("expected empty fields populated, got isbn10=%q summary=%q", got.ISBN10, got.Summary)
	}
	if got.PublishedYear == nil || *got.PublishedYear != 2020 || got.PageCount == nil || *got.PageCount != 240 {
		t.Errorf("expected year=2020 pages=240, got %v/%v", got.PublishedYear, got.PageCount)
	}
	if got.EnrichStatus != "done" || got.CoverPath != "shared:abcdef1234567890.jpg" {
		t.Errorf("unexpected cover/enrich state: %+v", got)
	}
	wantURL := "/api/items/" + it.ID + "/cover?v=abcdef123456"
	if got.CoverURL != wantURL {
		t.Errorf("CoverURL = %q, want %q", got.CoverURL, wantURL)
	}

	// Empty cover/source params preserve existing values
	if err := st.SetItemEnrichment(ctx, it.ID, "", "", "Ignored", "", "", "", nil, nil, "done", "warn"); err != nil {
		t.Fatalf("second SetItemEnrichment: %v", err)
	}
	got2, err := st.GetItem(ctx, it.ID)
	if err != nil {
		t.Fatalf("GetItem after second enrich: %v", err)
	}
	if got2.CoverPath != "shared:abcdef1234567890.jpg" || got2.CoverSourceURL != "https://example.invalid/cover.jpg" {
		t.Errorf("empty params should preserve cover fields, got %q / %q", got2.CoverPath, got2.CoverSourceURL)
	}
	if got2.Summary != "Fetched summary" || got2.EnrichError != "warn" {
		t.Errorf("summary=%q enrich_error=%q", got2.Summary, got2.EnrichError)
	}

	// SetItemCover replaces cover_path while preserving source URL when blank
	if err := st.SetItemCover(ctx, it.ID, "covers/manual.jpg", ""); err != nil {
		t.Fatalf("SetItemCover: %v", err)
	}
	got3, err := st.GetItem(ctx, it.ID)
	if err != nil {
		t.Fatalf("GetItem after SetItemCover: %v", err)
	}
	if got3.CoverPath != "covers/manual.jpg" || got3.CoverSourceURL != "https://example.invalid/cover.jpg" {
		t.Errorf("unexpected cover fields after SetItemCover: %q / %q", got3.CoverPath, got3.CoverSourceURL)
	}

	// ClearItemCover clears cover_path, cover_source_url, CoverURL; missing ID -> ErrNotFound
	if err := st.ClearItemCover(ctx, "missing-id"); !errors.Is(err, ErrNotFound) {
		t.Errorf("ClearItemCover missing expected ErrNotFound, got %v", err)
	}
	if err := st.ClearItemCover(ctx, it.ID); err != nil {
		t.Fatalf("ClearItemCover: %v", err)
	}
	got4, err := st.GetItem(ctx, it.ID)
	if err != nil {
		t.Fatalf("GetItem after ClearItemCover: %v", err)
	}
	if got4.CoverPath != "" || got4.CoverSourceURL != "" || got4.CoverURL != "" {
		t.Errorf("expected all cover fields cleared, got %q / %q / %q", got4.CoverPath, got4.CoverSourceURL, got4.CoverURL)
	}

	// ListItemsNeedingEnrichment: prioritizes ISBN items, skips wishlist and failed, respects limit
	noISBN, err := st.CreateItem(ctx, ItemInput{Title: "No ISBN"})
	if err != nil {
		t.Fatalf("CreateItem noISBN: %v", err)
	}
	if _, err := st.CreateItem(ctx, ItemInput{Title: "Wish", ReadingStatus: "wishlist"}); err != nil {
		t.Fatalf("CreateItem wish: %v", err)
	}
	if _, err := st.CreateItem(ctx, ItemInput{Title: "Failed", EnrichStatus: "failed"}); err != nil {
		t.Fatalf("CreateItem failed: %v", err)
	}
	complete, err := st.CreateItem(ctx, ItemInput{Title: "Complete", Summary: "Has summary"})
	if err != nil {
		t.Fatalf("CreateItem complete: %v", err)
	}
	if err := st.SetItemCover(ctx, complete.ID, "covers/complete.jpg", ""); err != nil {
		t.Fatalf("SetItemCover complete: %v", err)
	}

	ids, err := st.ListItemsNeedingEnrichment(ctx, 0)
	if err != nil {
		t.Fatalf("ListItemsNeedingEnrichment: %v", err)
	}
	if len(ids) != 2 || ids[0] != it.ID || ids[1] != noISBN.ID {
		t.Fatalf("ListItemsNeedingEnrichment = %v, want [%s %s]", ids, it.ID, noISBN.ID)
	}
	limited, err := st.ListItemsNeedingEnrichment(ctx, 1)
	if err != nil {
		t.Fatalf("ListItemsNeedingEnrichment limit 1: %v", err)
	}
	if len(limited) != 1 || limited[0] != it.ID {
		t.Fatalf("ListItemsNeedingEnrichment(1) = %v, want [%s]", limited, it.ID)
	}
}

func TestItemsListSortingPaginationAndFilters(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	loc, err := st.CreateLocation(ctx, "Room", "", "")
	if err != nil {
		t.Fatalf("CreateLocation: %v", err)
	}
	lb, err := st.CreateLabel(ctx, "Picked", "#445566")
	if err != nil {
		t.Fatalf("CreateLabel: %v", err)
	}

	a, err := st.CreateItem(ctx, ItemInput{
		Title:         "charlie",
		ItemType:      "comic",
		SeriesName:    "Tintin",
		VolumeNumber:  "2",
		PublishedYear: intPtr(1932),
		LocationID:    loc.ID,
		ReadingStatus: "read",
		LabelIDs:      []string{lb.ID},
	})
	if err != nil {
		t.Fatalf("CreateItem a: %v", err)
	}
	b, err := st.CreateItem(ctx, ItemInput{
		Title:         "Alpha",
		ItemType:      "comic",
		SeriesName:    "Tintin",
		VolumeNumber:  "1",
		PublishedYear: intPtr(1930),
		LoanedTo:      "Friend",
		ReadingStatus: "unread",
	})
	if err != nil {
		t.Fatalf("CreateItem b: %v", err)
	}
	c, err := st.CreateItem(ctx, ItemInput{
		Title:         "Bravo",
		ItemType:      "book",
		PublishedYear: nil,
		ReadingStatus: "reading",
	})
	if err != nil {
		t.Fatalf("CreateItem c: %v", err)
	}
	if err := st.SetItemCover(ctx, a.ID, "covers/a.jpg", ""); err != nil {
		t.Fatalf("SetItemCover a: %v", err)
	}

	// Deterministic timestamps for created_desc and default updated_desc
	for _, row := range []struct {
		id, created, updated string
	}{
		{a.ID, "2026-01-01T00:00:00Z", "2026-01-03T00:00:00Z"},
		{b.ID, "2026-01-02T00:00:00Z", "2026-01-01T00:00:00Z"},
		{c.ID, "2026-01-03T00:00:00Z", "2026-01-02T00:00:00Z"},
	} {
		if _, err := st.db.ExecContext(ctx, `UPDATE items SET created_at = ?, updated_at = ? WHERE id = ?`, row.created, row.updated, row.id); err != nil {
			t.Fatalf("update timestamps: %v", err)
		}
	}

	checkOrder := func(name string, f ItemFilter, want []string) {
		t.Helper()
		items, total, err := st.ListItems(ctx, f)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if total != 3 {
			t.Fatalf("%s total = %d, want 3", name, total)
		}
		if len(items) != len(want) {
			t.Fatalf("%s len = %d, want %d", name, len(items), len(want))
		}
		for i, id := range want {
			if items[i].ID != id {
				t.Errorf("%s[%d] = %s, want %s", name, i, items[i].ID, id)
			}
		}
	}

	checkOrder("default updated_desc", ItemFilter{}, []string{a.ID, c.ID, b.ID})
	checkOrder("title_asc", ItemFilter{Sort: "title_asc"}, []string{b.ID, c.ID, a.ID})
	checkOrder("series_asc", ItemFilter{Sort: "series_asc"}, []string{b.ID, a.ID, c.ID})
	checkOrder("year_desc", ItemFilter{Sort: "year_desc"}, []string{a.ID, b.ID, c.ID})
	checkOrder("created_desc", ItemFilter{Sort: "created_desc"}, []string{c.ID, b.ID, a.ID})

	// Pagination with Limit/Offset and negative offset clamped to 0
	page, total, err := st.ListItems(ctx, ItemFilter{Sort: "title_asc", Limit: 2, Offset: 1})
	if err != nil {
		t.Fatalf("ListItems page: %v", err)
	}
	if total != 3 || len(page) != 2 || page[0].ID != c.ID || page[1].ID != a.ID {
		t.Fatalf("unexpected page: total=%d ids=[%s,%s]", total, page[0].ID, page[1].ID)
	}
	negOff, total, err := st.ListItems(ctx, ItemFilter{Sort: "title_asc", Limit: 1, Offset: -5})
	if err != nil {
		t.Fatalf("ListItems negative offset: %v", err)
	}
	if total != 3 || len(negOff) != 1 || negOff[0].ID != b.ID {
		t.Fatalf("unexpected negative offset result: total=%d len=%d", total, len(negOff))
	}
	pastEnd, total, err := st.ListItems(ctx, ItemFilter{Sort: "title_asc", Limit: 2, Offset: 99})
	if err != nil {
		t.Fatalf("ListItems past end: %v", err)
	}
	if total != 3 || len(pastEnd) != 0 {
		t.Fatalf("expected empty slice past end with total=3, got total=%d len=%d", total, len(pastEnd))
	}

	// Filters: missing LocationID, CoverStatus, Loaned, ItemType, ReadingStatus, SeriesID, LabelID
	missingLoc, total, err := st.ListItems(ctx, ItemFilter{LocationID: "no-such-loc"})
	if err != nil || total != 0 || len(missingLoc) != 0 {
		t.Fatalf("missing location filter: err=%v total=%d len=%d", err, total, len(missingLoc))
	}
	withCover, total, err := st.ListItems(ctx, ItemFilter{CoverStatus: "with_cover"})
	if err != nil || total != 1 || withCover[0].ID != a.ID {
		t.Fatalf("with_cover filter: err=%v total=%d", err, total)
	}
	missingCover, total, err := st.ListItems(ctx, ItemFilter{CoverStatus: "missing_cover"})
	if err != nil || total != 2 || len(missingCover) != 2 {
		t.Fatalf("missing_cover filter: err=%v total=%d", err, total)
	}
	loanedTrue, total, err := st.ListItems(ctx, ItemFilter{Loaned: boolPtr(true)})
	if err != nil || total != 1 || loanedTrue[0].ID != b.ID {
		t.Fatalf("loaned=true filter: err=%v total=%d", err, total)
	}
	loanedFalse, total, err := st.ListItems(ctx, ItemFilter{Loaned: boolPtr(false)})
	if err != nil || total != 2 || len(loanedFalse) != 2 {
		t.Fatalf("loaned=false filter: err=%v total=%d", err, total)
	}
	combined, total, err := st.ListItems(ctx, ItemFilter{
		LocationID:    loc.ID,
		LabelID:       lb.ID,
		ItemType:      "comic",
		ReadingStatus: "read",
		SeriesID:      a.SeriesID,
		CoverStatus:   "with_cover",
		Loaned:        boolPtr(false),
	})
	if err != nil || total != 1 || combined[0].ID != a.ID {
		t.Fatalf("combined filter: err=%v total=%d", err, total)
	}
}

func TestSeriesCRUDAndCaseInsensitiveReuse(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	empty, err := st.ListSeries(ctx)
	if err != nil {
		t.Fatalf("ListSeries empty: %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("expected 0 series initially, got %d", len(empty))
	}
	if _, err := st.GetSeries(ctx, "missing-series"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetSeries missing expected ErrNotFound, got %v", err)
	}
	if _, err := st.UpdateSeries(ctx, "missing-series", "comic", "Pub", nil, "notes"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpdateSeries missing expected ErrNotFound, got %v", err)
	}

	// First item creates series with empty publisher; second item (different case) reuses it and backfills publisher
	it1, err := st.CreateItem(ctx, ItemInput{
		Title:        "Vol 1",
		SeriesName:   "Corto Maltese",
		VolumeNumber: "1",
		ItemType:     "comic",
	})
	if err != nil {
		t.Fatalf("CreateItem 1: %v", err)
	}
	it2, err := st.CreateItem(ctx, ItemInput{
		Title:        "Vol 3",
		SeriesName:   "corto maltese",
		VolumeNumber: "3",
		ItemType:     "comic",
		Publisher:    "Casterman",
	})
	if err != nil {
		t.Fatalf("CreateItem 2: %v", err)
	}
	if it1.SeriesID == "" || it1.SeriesID != it2.SeriesID {
		t.Fatalf("expected case-insensitive series reuse, got %q and %q", it1.SeriesID, it2.SeriesID)
	}

	sr, err := st.GetSeries(ctx, it1.SeriesID)
	if err != nil {
		t.Fatalf("GetSeries: %v", err)
	}
	if sr.Publisher != "Casterman" {
		t.Errorf("Publisher = %q, want backfilled %q", sr.Publisher, "Casterman")
	}
	if len(sr.Items) != 2 || len(sr.MissingVolumes) != 1 || sr.MissingVolumes[0] != 2 {
		t.Errorf("unexpected series metrics: items=%d missing=%v", len(sr.Items), sr.MissingVolumes)
	}

	// UpdateSeries: negative expected_total normalized to nil, blank item_type preserves existing
	neg := -3
	upd, err := st.UpdateSeries(ctx, sr.ID, "", "  Casterman Updated  ", &neg, "  Great series  ")
	if err != nil {
		t.Fatalf("UpdateSeries neg expected_total: %v", err)
	}
	if upd.ItemType != "comic" || upd.Publisher != "Casterman Updated" || upd.ExpectedTotal != nil || upd.Notes != "Great series" {
		t.Errorf("unexpected updated series: %+v", upd)
	}
	upd2, err := st.UpdateSeries(ctx, sr.ID, "graphic_novel", "Casterman Updated", intPtr(5), "Great series")
	if err != nil {
		t.Fatalf("UpdateSeries expected_total=5: %v", err)
	}
	if upd2.ItemType != "graphic_novel" || upd2.ExpectedTotal == nil || *upd2.ExpectedTotal != 5 {
		t.Errorf("unexpected updated series 2: %+v", upd2)
	}
	if len(upd2.MissingVolumes) != 3 {
		t.Errorf("MissingVolumes = %v, want [2 4 5]", upd2.MissingVolumes)
	}
}

func TestItemsConcurrentAccess(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	loc, err := st.CreateLocation(ctx, "Main Shelf", "", "")
	if err != nil {
		t.Fatalf("CreateLocation: %v", err)
	}
	lb, err := st.CreateLabel(ctx, "Concurrent", "#556677")
	if err != nil {
		t.Fatalf("CreateLabel: %v", err)
	}

	const workers = 12
	var wg sync.WaitGroup
	errCh := make(chan error, workers*6)
	idsCh := make(chan string, workers)

	// Concurrent creates all targeting the same new series + concurrent ListItems/ListSeries
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			it, err := st.CreateItem(ctx, ItemInput{
				Title:        fmt.Sprintf("Race Volume %02d", n),
				SeriesName:   "Shared Race Series",
				VolumeNumber: fmt.Sprintf("%d", n+1),
				ItemType:     "manga",
				LocationID:   loc.ID,
				LabelIDs:     []string{lb.ID},
			})
			if err != nil {
				errCh <- fmt.Errorf("create %d: %w", n, err)
				return
			}
			idsCh <- it.ID
			if _, _, err := st.ListItems(ctx, ItemFilter{Query: "Race"}); err != nil {
				errCh <- fmt.Errorf("list items %d: %w", n, err)
			}
			if _, err := st.ListSeries(ctx); err != nil {
				errCh <- fmt.Errorf("list series %d: %w", n, err)
			}
		}(i)
	}
	wg.Wait()
	close(idsCh)

	var ids []string
	for id := range idsCh {
		ids = append(ids, id)
	}

	// Verify all workers reused the single series
	series, err := st.ListSeries(ctx)
	if err != nil {
		t.Fatalf("ListSeries after concurrent creates: %v", err)
	}
	if len(series) != 1 {
		t.Fatalf("expected 1 shared series, got %d", len(series))
	}

	// Concurrent read, loan/return, cover set/clear, update, delete
	for i, id := range ids {
		wg.Add(3)
		go func(idx int, iid string) {
			defer wg.Done()
			if _, err := st.GetItem(ctx, iid); err != nil && !errors.Is(err, ErrNotFound) {
				errCh <- fmt.Errorf("get %s: %w", iid, err)
			}
			if _, err := st.LoanItem(ctx, iid, fmt.Sprintf("Reader-%d", idx), "2027-01-01"); err != nil && !errors.Is(err, ErrNotFound) {
				errCh <- fmt.Errorf("loan %s: %w", iid, err)
			}
			if _, err := st.ReturnItem(ctx, iid); err != nil && !errors.Is(err, ErrNotFound) {
				errCh <- fmt.Errorf("return %s: %w", iid, err)
			}
		}(i, id)
		go func(idx int, iid string) {
			defer wg.Done()
			if err := st.SetItemCover(ctx, iid, fmt.Sprintf("covers/%d.jpg", idx), "https://example.invalid/c.jpg"); err != nil && !errors.Is(err, ErrNotFound) {
				errCh <- fmt.Errorf("set cover %s: %w", iid, err)
			}
			if err := st.ClearItemCover(ctx, iid); err != nil && !errors.Is(err, ErrNotFound) {
				errCh <- fmt.Errorf("clear cover %s: %w", iid, err)
			}
		}(i, id)
		go func(idx int, iid string) {
			defer wg.Done()
			if idx%2 == 0 {
				if err := st.DeleteItem(ctx, iid); err != nil && !errors.Is(err, ErrNotFound) {
					errCh <- fmt.Errorf("delete %s: %w", iid, err)
				}
			} else {
				if _, err := st.UpdateItem(ctx, iid, ItemInput{
					Title:    fmt.Sprintf("Race Volume %02d Updated", idx),
					ItemType: "manga",
				}); err != nil && !errors.Is(err, ErrNotFound) {
					errCh <- fmt.Errorf("update %s: %w", iid, err)
				}
			}
		}(i, id)
	}
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Error(err)
	}
}

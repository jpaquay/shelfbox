package db

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestFirestorePureHelpersAndGuards(t *testing.T) {
	if _, err := OpenFirestore(context.Background(), "   ", ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for empty projectID, got %v", err)
	}

	fsStore := &FirestoreStore{cache: make(map[string]*fsUserSnapshot)}
	if err := fsStore.Close(); err != nil {
		t.Fatalf("expected nil err closing nil client, got %v", err)
	}

	if _, err := fsStore.col(context.Background(), "items"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized without UID, got %v", err)
	}
	if _, err := fsStore.col(WithUserID(context.Background(), "../bad"), "items"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for traversal UID, got %v", err)
	}

	for _, bad := range []string{"", "..", ".", "a b", "a\tb", "a\x00b", "a/b", "a\\b", string(make([]byte, 129))} {
		if isValidTenantUID(bad) {
			t.Fatalf("expected isValidTenantUID(%q) == false", bad)
		}
	}

	// dedupCleanLabelIDs
	gotLabels := dedupCleanLabelIDs([]string{" lb1 ", "", "lb2", "lb1", "  ", "lb2"})
	if !reflect.DeepEqual(gotLabels, []string{"lb1", "lb2"}) {
		t.Fatalf("unexpected dedupCleanLabelIDs: %v", gotLabels)
	}

	// catalogCacheDocID
	if got := catalogCacheDocID("", "en"); got != "" {
		t.Fatalf("expected empty doc id for empty isbn, got %q", got)
	}
	if got := catalogCacheDocID("978-2-0000-0001-2", ""); got != "9782000000012_any" {
		t.Fatalf("unexpected catalogCacheDocID default lang: %q", got)
	}
	if got := catalogCacheDocID("978-2-0000-0001-2", " FR "); got != "9782000000012_fr" {
		t.Fatalf("unexpected catalogCacheDocID fr: %q", got)
	}

	// Nil-client safe guards
	if ent, err := fsStore.GetCatalogCache(context.Background(), "9782000000012", "fr"); err != nil || ent != nil {
		t.Fatalf("expected nil, nil from GetCatalogCache with nil client, got %v, %v", ent, err)
	}
	if err := fsStore.PutCatalogCache(context.Background(), CatalogCacheEntry{ISBN13: "9782000000012"}); err != nil {
		t.Fatalf("expected nil err from PutCatalogCache with nil client, got %v", err)
	}
	if _, _, err := fsStore.IncrementQuotaIfUnderLimit(context.Background(), "q", 5); err == nil {
		t.Fatal("expected error from IncrementQuotaIfUnderLimit with nil client")
	}
	if _, err := fsStore.ReserveGlobalDailyCap(context.Background(), "q", "2026-01-01", 5); err == nil {
		t.Fatal("expected error from ReserveGlobalDailyCap with nil client")
	}

	// fsDocToItem & fsDocToCandidate conversions
	it := fsDocToItem(fsItemDoc{ID: "i1", Title: "Tintin", CoverPath: "i1.jpg"})
	if it.CoverURL != "/api/items/i1/cover" || it.Labels == nil || len(it.Labels) != 0 {
		t.Fatalf("unexpected fsDocToItem: %+v", it)
	}
	cand := fsDocToCandidate(fsScanCandidateDoc{ID: "c1", SessionID: "s1", Title: "Spine", Position: 3})
	if cand.ID != "c1" || cand.SessionID != "s1" || cand.Position != 3 {
		t.Fatalf("unexpected fsDocToCandidate: %+v", cand)
	}
	ss := fsSessionDocToScanSession(fsScanSessionDoc{ID: "s1", TriageJSON: `{"a":1}`, ProgressJSON: `{"b":2}`})
	if string(ss.Triage) != `{"a":1}` || string(ss.Progress) != `{"b":2}` {
		t.Fatalf("unexpected fsSessionDocToScanSession: %+v", ss)
	}

	// Input validation guards executed before any Firestore client call
	ctx := WithUserID(context.Background(), "u1")
	if _, err := fsStore.CreateItem(ctx, ItemInput{Title: "   "}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("CreateItem blank title: %v", err)
	}
	if _, err := fsStore.UpdateItem(ctx, "i1", ItemInput{Title: "   "}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("UpdateItem blank title: %v", err)
	}
	if _, err := fsStore.LoanItem(ctx, "i1", "   ", ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("LoanItem blank borrower: %v", err)
	}
	if _, err := fsStore.CreateLocation(ctx, "   ", "", ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("CreateLocation blank name: %v", err)
	}
	if _, err := fsStore.UpdateLocation(ctx, "l1", "   ", "", ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("UpdateLocation blank name: %v", err)
	}
	if _, err := fsStore.UpdateLocation(ctx, "l1", "Shelf", "", "l1"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("UpdateLocation self-parent: %v", err)
	}
	if _, err := fsStore.CreateLabel(ctx, "   ", "#112233"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("CreateLabel blank name: %v", err)
	}
	if _, err := fsStore.UpdateLabel(ctx, "lb1", "   ", "#112233"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("UpdateLabel blank name: %v", err)
	}
	if err := fsStore.SetScanCandidateStatus(ctx, "s1", "c1", "bogus"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("SetScanCandidateStatus invalid: %v", err)
	}
	if err := fsStore.ConfirmScanCandidatesBatch(ctx, "s1", nil); err != nil {
		t.Fatalf("ConfirmScanCandidatesBatch empty: %v", err)
	}
}

func TestFirestoreSnapshotBackedReadsAndHydration(t *testing.T) {
	v1, v2 := 1.0, 2.0
	y2022, y2024 := 2022, 2024
	snap := &fsUserSnapshot{
		locations: []fsLocationDoc{
			{ID: "room", Name: "Living Room"},
			{ID: "shelf", Name: "Top Shelf", ParentID: "room"},
		},
		labels: []fsLabelDoc{
			{ID: "lb-fav", Name: "Favorite", Color: "#112233"},
			{ID: "lb-signed", Name: "Signed", Color: "#445566"},
		},
		series: []fsSeriesDoc{
			{ID: "ser1", Name: "Astérix", ItemType: "comic"},
		},
		items: []fsItemDoc{
			{
				ID: "i1", Title: "Astérix le Gaulois", ItemType: "comic", SeriesID: "ser1", SeriesName: "Astérix",
				VolumeNumber: "1", VolumeNumSort: &v1, PublishedYear: &y2022, LocationID: "shelf",
				ReadingStatus: "read", CoverPath: "i1.jpg", LoanedTo: "Alice", LabelIDs: []string{"lb-fav", "missing-lb"},
				UpdatedAt: "2024-01-01",
			},
			{
				ID: "i2", Title: "La Serpe d'or", ItemType: "comic", SeriesID: "ser1", SeriesName: "Astérix",
				VolumeNumber: "2", VolumeNumSort: &v2, PublishedYear: &y2024, LocationID: "room",
				ReadingStatus: "unread", CoverPath: "", LabelIDs: []string{"lb-signed"},
				UpdatedAt: "2024-01-02",
			},
			{
				ID: "i3", Title: "Dune", ItemType: "book", LocationID: "",
				ReadingStatus: "wishlist", CoverPath: "",
				UpdatedAt: "2024-01-03",
			},
		},
		fetchedAt: time.Now(),
	}

	fsStore := &FirestoreStore{
		cache: map[string]*fsUserSnapshot{"u-snap": snap},
	}
	ctx := WithUserID(context.Background(), "u-snap")

	// hydrateFromSnapshot empty docs
	if got := hydrateFromSnapshot(snap, nil); len(got) != 0 {
		t.Fatalf("expected empty slice, got %d", len(got))
	}

	// hydrateSingleDoc paths: unauthorized, warm cache hit, cold cache with nil client
	if _, err := fsStore.hydrateSingleDoc(context.Background(), snap.items[0]); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized, got %v", err)
	}
	hydrated, err := fsStore.hydrateSingleDoc(ctx, snap.items[0])
	if err != nil || hydrated.LocationPath != "Living Room › Top Shelf" || len(hydrated.Labels) != 1 || hydrated.Labels[0].ID != "lb-fav" {
		t.Fatalf("unexpected warm hydrateSingleDoc: %+v err=%v", hydrated, err)
	}
	coldCtx := WithUserID(context.Background(), "u-cold")
	coldHydrated, err := fsStore.hydrateSingleDoc(coldCtx, snap.items[2])
	if err != nil || coldHydrated.ID != "i3" {
		t.Fatalf("unexpected cold hydrateSingleDoc: %+v err=%v", coldHydrated, err)
	}

	// ListItems filters: missing location, subtree location, label, item_type, reading_status, cover_status, loaned, series, query, pagination
	if items, total, err := fsStore.ListItems(ctx, ItemFilter{LocationID: "nope"}); err != nil || total != 0 || len(items) != 0 {
		t.Fatalf("expected empty for missing location, got total=%d len=%d err=%v", total, len(items), err)
	}
	loanedTrue := true
	items, total, err := fsStore.ListItems(ctx, ItemFilter{
		LocationID:    "room",
		LabelID:       "lb-fav",
		ItemType:      "comic",
		ReadingStatus: "read",
		CoverStatus:   "with_cover",
		Loaned:        &loanedTrue,
		SeriesID:      "ser1",
		Query:         "asterix",
		Sort:          "title_asc",
		Limit:         10,
	})
	if err != nil || total != 1 || len(items) != 1 || items[0].ID != "i1" {
		t.Fatalf("unexpected full filter ListItems: total=%d items=%+v err=%v", total, items, err)
	}
	loanedFalse := false
	items, total, err = fsStore.ListItems(ctx, ItemFilter{
		CoverStatus: "missing_cover",
		Loaned:      &loanedFalse,
		Offset:      -5,
		Limit:       0,
	})
	if err != nil || total != 2 || len(items) != 2 {
		t.Fatalf("expected 2 missing_cover unloaned items, got total=%d len=%d err=%v", total, len(items), err)
	}
	if items, total, err := fsStore.ListItems(ctx, ItemFilter{Offset: 100, Limit: 10}); err != nil || total != 3 || len(items) != 0 {
		t.Fatalf("expected empty page for offset>=total, got total=%d len=%d err=%v", total, len(items), err)
	}

	// Non-matching filter branches
	if _, total, err := fsStore.ListItems(ctx, ItemFilter{ItemType: "magazine"}); err != nil || total != 0 {
		t.Fatalf("expected 0 for magazine item_type filter, got total=%d err=%v", total, err)
	}
	if _, total, err := fsStore.ListItems(ctx, ItemFilter{ReadingStatus: "reading"}); err != nil || total != 0 {
		t.Fatalf("expected 0 for reading status filter, got total=%d err=%v", total, err)
	}
	if _, total, err := fsStore.ListItems(ctx, ItemFilter{LabelID: "missing-label"}); err != nil || total != 0 {
		t.Fatalf("expected 0 for missing label filter, got total=%d err=%v", total, err)
	}
	if _, total, err := fsStore.ListItems(ctx, ItemFilter{SeriesID: "other"}); err != nil || total != 0 {
		t.Fatalf("expected 0 for other series filter, got total=%d err=%v", total, err)
	}
	if _, total, err := fsStore.ListItems(ctx, ItemFilter{Query: "zzzz-no-match"}); err != nil || total != 0 {
		t.Fatalf("expected 0 for unmatched query, got total=%d err=%v", total, err)
	}

	// Pagination cap (end > total handled)
	if items, total, err := fsStore.ListItems(ctx, ItemFilter{Offset: 1, Limit: 10}); err != nil || total != 3 || len(items) != 2 {
		t.Fatalf("expected 2 items from offset 1, got total=%d len=%d err=%v", total, len(items), err)
	}

	// ListItemsNeedingEnrichment with limit<=0 default and bounded limit
	if ids, err := fsStore.ListItemsNeedingEnrichment(ctx, 0); err != nil || !reflect.DeepEqual(ids, []string{"i1", "i2"}) {
		t.Fatalf("expected [i1 i2] needing enrichment, got %v err=%v", ids, err)
	}
	if ids, err := fsStore.ListItemsNeedingEnrichment(ctx, 1); err != nil || !reflect.DeepEqual(ids, []string{"i1"}) {
		t.Fatalf("expected [i1] with limit 1, got %v err=%v", ids, err)
	}

	// ListItemSignatures excludes wishlist
	sigs, err := fsStore.ListItemSignatures(ctx)
	if err != nil || len(sigs) != 2 {
		t.Fatalf("expected 2 signatures, got %+v err=%v", sigs, err)
	}

	// ListSeries computes metrics
	series, err := fsStore.ListSeries(ctx)
	if err != nil || len(series) != 1 || series[0].OwnedCount != 2 || !reflect.DeepEqual(series[0].OwnedVolumes, []int{1, 2}) {
		t.Fatalf("unexpected ListSeries: %+v err=%v", series, err)
	}

	// ListLabels & GetLabel
	labels, err := fsStore.ListLabels(ctx)
	if err != nil || len(labels) != 2 || labels[0].ItemCount != 1 {
		t.Fatalf("unexpected ListLabels: %+v err=%v", labels, err)
	}
	lb, err := fsStore.GetLabel(ctx, "lb-signed")
	if err != nil || lb.Name != "Signed" {
		t.Fatalf("unexpected GetLabel: %+v err=%v", lb, err)
	}
	if _, err := fsStore.GetLabel(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound from GetLabel, got %v", err)
	}

	// GetLocation hit & miss
	loc, err := fsStore.GetLocation(ctx, "shelf")
	if err != nil || loc.Path != "Living Room › Top Shelf" {
		t.Fatalf("unexpected GetLocation: %+v err=%v", loc, err)
	}
	if _, err := fsStore.GetLocation(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound from GetLocation, got %v", err)
	}

	// setCachedSnapshotIfGen stale generation is ignored
	fsStore.invalidateUser(ctx)
	fsStore.cacheMu.RLock()
	curGen := fsStore.cacheGen["u-snap"]
	fsStore.cacheMu.RUnlock()
	fsStore.setCachedSnapshotIfGen("u-snap", snap, curGen-1)
	fsStore.cacheMu.RLock()
	_, readded := fsStore.cache["u-snap"]
	fsStore.cacheMu.RUnlock()
	if readded {
		t.Fatal("expected stale generation snapshot to be ignored")
	}

	// Loader errors propagate cleanly from getUserSnapshot & read methods
	errBoom := errors.New("boom")
	errStore := &FirestoreStore{
		cache: make(map[string]*fsUserSnapshot),
		snapshotLoader: func(_ context.Context, _ string) (*fsUserSnapshot, error) {
			return nil, errBoom
		},
	}
	errCtx := WithUserID(context.Background(), "u-err")
	if _, err := errStore.GetStats(errCtx); !errors.Is(err, errBoom) {
		t.Fatalf("expected errBoom from GetStats, got %v", err)
	}
	if _, _, err := errStore.ListItems(errCtx, ItemFilter{}); !errors.Is(err, errBoom) {
		t.Fatalf("expected errBoom from ListItems, got %v", err)
	}
	if _, err := errStore.ListItemsNeedingEnrichment(errCtx, 10); !errors.Is(err, errBoom) {
		t.Fatalf("expected errBoom from ListItemsNeedingEnrichment, got %v", err)
	}
	if _, err := errStore.ListItemSignatures(errCtx); !errors.Is(err, errBoom) {
		t.Fatalf("expected errBoom from ListItemSignatures, got %v", err)
	}
	if _, err := errStore.ListSeries(errCtx); !errors.Is(err, errBoom) {
		t.Fatalf("expected errBoom from ListSeries, got %v", err)
	}
	if _, err := errStore.ListLocations(errCtx); !errors.Is(err, errBoom) {
		t.Fatalf("expected errBoom from ListLocations, got %v", err)
	}
	if _, err := errStore.ListLabels(errCtx); !errors.Is(err, errBoom) {
		t.Fatalf("expected errBoom from ListLabels, got %v", err)
	}
	if _, err := errStore.GetLocation(errCtx, "x"); !errors.Is(err, errBoom) {
		t.Fatalf("expected errBoom from GetLocation, got %v", err)
	}
	if _, err := errStore.GetLabel(errCtx, "x"); !errors.Is(err, errBoom) {
		t.Fatalf("expected errBoom from GetLabel, got %v", err)
	}
}

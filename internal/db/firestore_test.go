package db

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestTenantContextAndFirestoreGuard(t *testing.T) {
	if got := UserIDFromContext(context.Background()); got != "" {
		t.Fatalf("expected empty user id, got %q", got)
	}
	ctx := WithUserID(context.Background(), "  user-42  ")
	if got := UserIDFromContext(ctx); got != "user-42" {
		t.Fatalf("expected user-42, got %q", got)
	}

	fsStore := &FirestoreStore{cache: make(map[string]*fsUserSnapshot)}
	if fsStore.Backend() != "firestore" {
		t.Fatalf("unexpected backend: %s", fsStore.Backend())
	}
	if _, err := fsStore.GetStats(context.Background()); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized without user context, got %v", err)
	}
	if err := fsStore.BackupTo(ctx, "/tmp/x.db"); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported for BackupTo, got %v", err)
	}

	// Verify in-memory snapshot cache hit & invalidation without a live Firestore client
	fsStore.cache["user-42"] = &fsUserSnapshot{
		items:     []fsItemDoc{{ID: "i1", Title: "Tintin", ItemType: "comic", ReadingStatus: "read"}},
		locations: []fsLocationDoc{{ID: "l1", Name: "Shelf A"}},
		labels:    []fsLabelDoc{{ID: "lb1", Name: "Signed", Color: "#c2410c"}},
		fetchedAt: time.Now(),
	}
	st, err := fsStore.GetStats(ctx)
	if err != nil || st.TotalItems != 1 || st.ComicsCount != 1 || st.LocationsCount != 1 {
		t.Fatalf("expected cached stats hit, got st=%+v err=%v", st, err)
	}
	locs, err := fsStore.ListLocations(ctx)
	if err != nil || len(locs) != 1 || locs[0].Name != "Shelf A" {
		t.Fatalf("expected cached locations hit, got locs=%+v err=%v", locs, err)
	}
	fsStore.invalidateUser(ctx)
	if _, ok := fsStore.cache["user-42"]; ok {
		t.Fatal("expected invalidateUser to clear cached snapshot")
	}
}

func TestSharedHelpersLocationSeriesSearchSort(t *testing.T) {
	locs := buildLocationTree([]Location{
		{ID: "shelf1", Name: "Shelf 1", ParentID: "case1", DirectCount: 2},
		{ID: "room1", Name: "Living Room", DirectCount: 0},
		{ID: "case1", Name: "Oak Bookcase", ParentID: "room1", DirectCount: 1},
	})
	if len(locs) != 3 {
		t.Fatalf("expected 3 locations, got %d", len(locs))
	}
	if locs[0].Path != "Living Room" || locs[0].TotalCount != 3 {
		t.Fatalf("unexpected root location: %+v", locs[0])
	}
	if locs[2].Path != "Living Room › Oak Bookcase › Shelf 1" {
		t.Fatalf("unexpected leaf path: %q", locs[2].Path)
	}

	sub, ok := collectSubtreeIDs(locs, "room1")
	if !ok || len(sub) != 3 {
		t.Fatalf("expected 3 subtree IDs, got %v (ok=%v)", sub, ok)
	}

	v1, v2, v4 := 1.0, 2.0, 4.0
	sr := Series{ID: "s1", Name: "Astérix"}
	items := []Item{
		{ID: "a", Title: "Vol 4", SeriesName: "Astérix", VolumeNumSort: &v4, ReadingStatus: "unread"},
		{ID: "b", Title: "Vol 1", SeriesName: "Astérix", VolumeNumSort: &v1, ReadingStatus: "read", CoverPath: "b.jpg", CoverURL: "/api/items/b/cover"},
		{ID: "c", Title: "Vol 2", SeriesName: "Astérix", VolumeNumSort: &v2, ReadingStatus: "wishlist"},
	}
	computeSeriesMetrics(&sr, items, true)
	if !reflect.DeepEqual(sr.OwnedVolumes, []int{1, 4}) {
		t.Fatalf("unexpected owned volumes: %v", sr.OwnedVolumes)
	}
	if !reflect.DeepEqual(sr.WishlistVolumes, []int{2}) {
		t.Fatalf("unexpected wishlist volumes: %v", sr.WishlistVolumes)
	}
	if !reflect.DeepEqual(sr.MissingVolumes, []int{2, 3}) {
		t.Fatalf("unexpected missing volumes: %v", sr.MissingVolumes)
	}
	if sr.CoverItemID != "b" {
		t.Fatalf("expected cover item b, got %q", sr.CoverItemID)
	}

	if !matchesSearchTokens(Item{Title: "La Magicienne trahie", Authors: "Jean Van Hamme"}, "magicienne hamme") {
		t.Fatal("expected multi-token search match")
	}
	if !matchesSearchTokens(Item{Title: "Astérix le Gaulois"}, "asterix - gaulois") {
		t.Fatal("expected accent-folded + punctuation-tolerant search match")
	}
	if matchesSearchTokens(Item{Title: "La Magicienne trahie"}, "asterix") {
		t.Fatal("unexpected search match")
	}
}

func TestFirestoreCacheBoundedEvictionAndEnrichSkipFailed(t *testing.T) {
	now := time.Now()
	fsStore := &FirestoreStore{
		cache:           make(map[string]*fsUserSnapshot),
		maxCacheEntries: 3,
	}

	fsStore.setCachedSnapshot("u-oldest", &fsUserSnapshot{fetchedAt: now.Add(-10 * time.Second)})
	fsStore.setCachedSnapshot("u-mid", &fsUserSnapshot{fetchedAt: now.Add(-5 * time.Second)})
	fsStore.setCachedSnapshot("u-new", &fsUserSnapshot{fetchedAt: now.Add(-1 * time.Second)})
	fsStore.setCachedSnapshot("u-fourth", &fsUserSnapshot{fetchedAt: now})

	if len(fsStore.cache) != 3 {
		t.Fatalf("expected bounded cache size 3, got %d", len(fsStore.cache))
	}
	if _, ok := fsStore.cache["u-oldest"]; ok {
		t.Fatal("expected oldest snapshot u-oldest to be evicted")
	}
	if _, ok := fsStore.cache["u-fourth"]; !ok {
		t.Fatal("expected newest snapshot u-fourth to be present")
	}

	// Verify ListItemsNeedingEnrichment skips permanently failed and wishlist items
	fsStore.setCachedSnapshot("u-enrich", &fsUserSnapshot{
		items: []fsItemDoc{
			{ID: "i-pending", Title: "A", ReadingStatus: "unread", EnrichStatus: "pending"},
			{ID: "i-failed", Title: "B", ReadingStatus: "unread", EnrichStatus: "failed"},
			{ID: "i-wish", Title: "C", ReadingStatus: "wishlist", EnrichStatus: "pending"},
			{ID: "i-done", Title: "D", ReadingStatus: "read", EnrichStatus: "done", CoverPath: "d.jpg", Summary: "ok"},
		},
		fetchedAt: time.Now(),
	})
	ids, err := fsStore.ListItemsNeedingEnrichment(WithUserID(context.Background(), "u-enrich"), 50)
	if err != nil {
		t.Fatalf("ListItemsNeedingEnrichment: %v", err)
	}
	if !reflect.DeepEqual(ids, []string{"i-pending"}) {
		t.Fatalf("expected only [i-pending], got %v", ids)
	}
}

func TestFirestoreDenormalizedScanSessionCounts(t *testing.T) {
	ss := fsSessionDocToScanSession(fsScanSessionDoc{
		ID:              "sess-1",
		Status:          "reviewing",
		TriageJSON:      `{"route":"fast"}`,
		TotalCandidates: 5,
		PendingCount:    2,
		ConfirmedCount:  2,
		SkippedCount:    1,
	})
	if ss.ImageURL != "/api/scans/sess-1/image" ||
		ss.TotalCandidates != 5 || ss.PendingCount != 2 || ss.ConfirmedCount != 2 || ss.SkippedCount != 1 ||
		string(ss.Triage) != `{"route":"fast"}` {
		t.Fatalf("unexpected denormalized ScanSession: %+v", ss)
	}
}

func TestFirestoreSingleflightAndEpochInvalidation(t *testing.T) {
	ctx := WithUserID(context.Background(), "user-sf")

	// 1. Concurrent cold-cache reads collapse into 1 loader call via singleflight.
	var loads atomic.Int32
	gate := make(chan struct{})
	fsStore := &FirestoreStore{
		cache: make(map[string]*fsUserSnapshot),
		snapshotLoader: func(_ context.Context, _ string) (*fsUserSnapshot, error) {
			loads.Add(1)
			<-gate
			return &fsUserSnapshot{
				items: []fsItemDoc{{ID: "i1", Title: "Thorgal", ItemType: "comic"}},
			}, nil
		},
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			st, err := fsStore.GetStats(ctx)
			if err != nil || st.TotalItems != 1 {
				t.Errorf("unexpected GetStats result: st=%+v err=%v", st, err)
			}
		}()
	}
	time.Sleep(25 * time.Millisecond)
	close(gate)
	wg.Wait()

	if got := loads.Load(); got != 1 {
		t.Fatalf("expected singleflight to collapse 8 concurrent loads into 1, got %d", got)
	}

	// 2. If invalidateUser runs while a snapshot load is in flight, stale data must not poison cache.
	fsStore.invalidateUser(ctx)
	started := make(chan struct{})
	finish := make(chan struct{})
	fsStore.snapshotLoader = func(_ context.Context, _ string) (*fsUserSnapshot, error) {
		close(started)
		<-finish
		return &fsUserSnapshot{
			items: []fsItemDoc{{ID: "stale", Title: "Stale"}},
		}, nil
	}

	done := make(chan error, 1)
	go func() {
		_, err := fsStore.getUserSnapshot(ctx)
		done <- err
	}()
	<-started
	fsStore.invalidateUser(ctx)
	close(finish)
	if err := <-done; err != nil {
		t.Fatalf("unexpected getUserSnapshot err: %v", err)
	}

	fsStore.cacheMu.RLock()
	_, poisoned := fsStore.cache["user-sf"]
	fsStore.cacheMu.RUnlock()
	if poisoned {
		t.Fatal("stale in-flight snapshot poisoned cache after invalidateUser")
	}

	// 3. CoverURLForItem appends ?v= hash for shared covers only.
	if got := CoverURLForItem("id1", "shared:abcdef0123456789.jpg"); got != "/api/items/id1/cover?v=abcdef012345" {
		t.Fatalf("unexpected shared CoverURL: %q", got)
	}
	if got := CoverURLForItem("id1", "id1.jpg"); got != "/api/items/id1/cover" {
		t.Fatalf("unexpected private CoverURL: %q", got)
	}

	// 4. Tenant UID validation rejects path traversal characters.
	for _, badUID := range []string{"../other", "a/b", "a\\b", ".."} {
		if isValidTenantUID(badUID) {
			t.Fatalf("expected isValidTenantUID(%q) == false", badUID)
		}
	}
	if !isValidTenantUID("firebaseUid123_abc") {
		t.Fatal("expected valid Firebase UID accepted")
	}

	// 5. Total cached item limit evicts older user snapshots cleanly.
	boundedStore := &FirestoreStore{cache: make(map[string]*fsUserSnapshot), maxCacheEntries: 128}
	manyItems := make([]fsItemDoc, 15000)
	boundedStore.setCachedSnapshot("u1", &fsUserSnapshot{items: manyItems, fetchedAt: time.Now().Add(-10 * time.Second)})
	boundedStore.setCachedSnapshot("u2", &fsUserSnapshot{items: manyItems, fetchedAt: time.Now()})
	boundedStore.cacheMu.RLock()
	_, u1StillCached := boundedStore.cache["u1"]
	_, u2Cached := boundedStore.cache["u2"]
	boundedStore.cacheMu.RUnlock()
	if u1StillCached || !u2Cached {
		t.Fatalf("expected u1 evicted under total item bound and u2 kept (u1=%v u2=%v)", u1StillCached, u2Cached)
	}
}

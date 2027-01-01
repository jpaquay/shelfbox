package db

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDBHardenR28_SQLiteErrorPathsAndHelpers(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	// Nil store BackupTo and Open on directory path.
	var nilStore *SQLiteStore
	if err := nilStore.BackupTo(ctx, filepath.Join(tmp, "out.db")); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for nil store BackupTo, got %v", err)
	}
	if _, err := Open(ctx, tmp); err == nil {
		t.Fatal("expected error opening directory as sqlite database")
	}

	// StripSettingFromSQLiteFile edge cases.
	if err := StripSettingFromSQLiteFile(ctx, filepath.Join(tmp, "missing.db")); err != nil {
		t.Fatalf("expected nil err when stripping zero keys, got %v", err)
	}
	if err := StripSettingFromSQLiteFile(ctx, filepath.Join(tmp, "missing.db"), "k1"); err == nil {
		t.Fatal("expected error stripping missing sqlite file")
	}
	if err := StripSettingFromSQLiteFile(ctx, tmp, "k1"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid stripping directory path, got %v", err)
	}
	dbFile := filepath.Join(tmp, "strip.db")
	st, err := Open(ctx, dbFile)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	linkPath := filepath.Join(tmp, "strip-link.db")
	if err := os.Symlink(dbFile, linkPath); err == nil {
		if err := StripSettingFromSQLiteFile(ctx, linkPath, "k1"); !errors.Is(err, ErrInvalid) {
			t.Fatalf("expected ErrInvalid stripping symlink, got %v", err)
		}
		if err := st.BackupTo(ctx, linkPath); !errors.Is(err, ErrInvalid) {
			t.Fatalf("expected ErrInvalid backing up to symlink, got %v", err)
		}
	}
	if err := st.BackupTo(ctx, tmp); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid backing up to directory, got %v", err)
	}

	// Double close is safe; subsequent operations fail cleanly without panicking.
	if err := st.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	_ = st.Close()

	closedOps := []struct {
		name string
		fn   func() error
	}{
		{"GetStats", func() error { _, err := st.GetStats(ctx); return err }},
		{"ListLocations", func() error { _, err := st.ListLocations(ctx); return err }},
		{"GetLocation", func() error { _, err := st.GetLocation(ctx, "loc1"); return err }},
		{"CreateLocation", func() error { _, err := st.CreateLocation(ctx, "Shelf", "", ""); return err }},
		{"UpdateLocation", func() error { _, err := st.UpdateLocation(ctx, "loc1", "Shelf", "", ""); return err }},
		{"DeleteLocation", func() error { return st.DeleteLocation(ctx, "loc1") }},
		{"ListLabels", func() error { _, err := st.ListLabels(ctx); return err }},
		{"GetLabel", func() error { _, err := st.GetLabel(ctx, "lbl1"); return err }},
		{"CreateLabel", func() error { _, err := st.CreateLabel(ctx, "Tag", "#112233"); return err }},
		{"UpdateLabel", func() error { _, err := st.UpdateLabel(ctx, "lbl1", "Tag", "#112233"); return err }},
		{"DeleteLabel", func() error { return st.DeleteLabel(ctx, "lbl1") }},
		{"CreateItem", func() error { _, err := st.CreateItem(ctx, ItemInput{Title: "Book"}); return err }},
		{"UpdateItem", func() error { _, err := st.UpdateItem(ctx, "i1", ItemInput{Title: "Book"}); return err }},
		{"DeleteItem", func() error { return st.DeleteItem(ctx, "i1") }},
		{"SetItemEnrichment", func() error {
			return st.SetItemEnrichment(ctx, "i1", "", "", "", "", "", "", nil, nil, "pending", "")
		}},
		{"SetItemCover", func() error { return st.SetItemCover(ctx, "i1", "c.jpg", "") }},
		{"ClearItemCover", func() error { return st.ClearItemCover(ctx, "i1") }},
		{"LoanItem", func() error { _, err := st.LoanItem(ctx, "i1", "reader@example.com", ""); return err }},
		{"ReturnItem", func() error { _, err := st.ReturnItem(ctx, "i1"); return err }},
		{"ListItemsNeedingEnrichment", func() error { _, err := st.ListItemsNeedingEnrichment(ctx, 5); return err }},
		{"ListSeries", func() error { _, err := st.ListSeries(ctx); return err }},
		{"GetSeries", func() error { _, err := st.GetSeries(ctx, "s1"); return err }},
		{"UpdateSeries", func() error { _, err := st.UpdateSeries(ctx, "s1", "book", "", nil, ""); return err }},
		{"SetScanImagePath", func() error { return st.SetScanImagePath(ctx, "sc1", "img.jpg") }},
		{"SetScanTriage", func() error { return st.SetScanTriage(ctx, "sc1", `{}`) }},
		{"SetScanProgress", func() error { return st.SetScanProgress(ctx, "sc1", `{}`) }},
		{"SaveScanResults", func() error { _, err := st.SaveScanResults(ctx, "sc1", "done", "", nil); return err }},
		{"AddScanCandidate", func() error { _, err := st.AddScanCandidate(ctx, "sc1", ScanCandidateInput{Title: "T"}); return err }},
		{"ListScanSessions", func() error { _, err := st.ListScanSessions(ctx, 5); return err }},
		{"GetScanSession", func() error { _, err := st.GetScanSession(ctx, "sc1"); return err }},
		{"GetScanCandidate", func() error { _, err := st.GetScanCandidate(ctx, "sc1", "c1"); return err }},
		{"ConfirmScanCandidate", func() error {
			return st.ConfirmScanCandidate(ctx, "sc1", "c1", "i1", ItemInput{Title: "T"})
		}},
		{"ConfirmScanCandidatesBatch", func() error {
			return st.ConfirmScanCandidatesBatch(ctx, "sc1", []ScanCandidateConfirm{{CandidateID: "c1", ItemID: "i1", Edited: ItemInput{Title: "T"}}})
		}},
		{"SetScanCandidateStatus", func() error { return st.SetScanCandidateStatus(ctx, "sc1", "c1", "dismissed") }},
		{"DeleteScanSession", func() error { _, err := st.DeleteScanSession(ctx, "sc1"); return err }},
		{"ListItemSignatures", func() error { _, err := st.ListItemSignatures(ctx); return err }},
	}
	for _, tc := range closedOps {
		if err := tc.fn(); err == nil {
			t.Errorf("%s: expected error on closed sqlite store", tc.name)
		}
	}

	// parseVolumeSort edge cases.
	if got := parseVolumeSort("1e999"); got != nil {
		t.Fatalf("expected nil for overflow volume, got %v", *got)
	}
	if got := parseVolumeSort("HS 2"); got != nil {
		t.Fatalf("expected nil for HS volume, got %v", *got)
	}
	if got := parseVolumeSort("1-2"); got != nil {
		t.Fatalf("expected nil for multi-volume range, got %v", *got)
	}
	if got := parseVolumeSort("12.5"); got == nil || *got != 12.5 {
		t.Fatalf("expected 12.5, got %v", got)
	}

	// boundedSearchTerms trims trailing incomplete UTF-8 sequences cleanly.
	longUTF8 := strings.Repeat("a", maxSearchQueryBytes-1) + "é"
	terms := boundedSearchTerms(longUTF8)
	if len(terms) == 0 {
		t.Fatal("expected non-empty terms from boundedSearchTerms")
	}

	// buildLocationTree terminates cleanly on cyclic parent links.
	tree := buildLocationTree([]Location{
		{ID: "a", Name: "A", ParentID: "b", DirectCount: 1},
		{ID: "b", Name: "B", ParentID: "a", DirectCount: 2},
	})
	_ = tree

	// matchesSearchTokens ignores punctuation-only tokens.
	if !matchesSearchTokens(Item{Title: "Dune"}, "dune --- !!!") {
		t.Fatal("expected punctuation-only tokens to be skipped")
	}
}

func TestDBHardenR28_FirestoreCacheEvictionGenAndSignaturesRace(t *testing.T) {
	// parseDailyCapValue edge cases.
	if got, err := parseDailyCapValue("k", "2026-01-02", "2026-01-01", 99); err != nil || got != 0 {
		t.Fatalf("expected day rollover to reset cap to 0, got %d err=%v", got, err)
	}
	if _, err := parseDailyCapValue("k", "2026-01-02", "2026-01-02", -3); err == nil {
		t.Fatal("expected error for negative daily cap counter")
	}
	if got, err := parseDailyCapValue("k", "2026-01-02", "2026-01-02", 7); err != nil || got != 7 {
		t.Fatalf("expected 7, got %d err=%v", got, err)
	}

	// validateLocationParent edge cases.
	locs := []Location{
		{ID: "room", Name: "Room"},
		{ID: "shelf", Name: "Shelf", ParentID: "room"},
		{ID: "bin", Name: "Bin", ParentID: "shelf"},
	}
	if err := validateLocationParent(locs, "shelf", ""); err != nil {
		t.Fatalf("empty parent should succeed: %v", err)
	}
	if err := validateLocationParent(locs, "unknown", "room"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for unknown location, got %v", err)
	}
	if err := validateLocationParent(locs, "room", "bin"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for circular parent, got %v", err)
	}
	if err := validateLocationParent(locs, "bin", "missing"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for missing parent, got %v", err)
	}
	if err := validateLocationParent(locs, "bin", "room"); err != nil {
		t.Fatalf("expected valid reparent, got %v", err)
	}

	// Nil-store & empty-uid guards on cache helpers.
	var nilFS *FirestoreStore
	nilFS.invalidateUser(WithUserID(context.Background(), "u1"))
	nilFS.setCachedSnapshot("u1", &fsUserSnapshot{})
	if nilFS.setCachedSnapshotIfGen("u1", &fsUserSnapshot{}, 0) {
		t.Fatal("expected false for nil store setCachedSnapshotIfGen")
	}

	fs := &FirestoreStore{
		maxCacheEntries: 2,
	}
	fs.invalidateUser(context.Background()) // empty uid
	fs.setCachedSnapshot("", &fsUserSnapshot{})
	fs.setCachedSnapshot("u1", nil)
	if fs.setCachedSnapshotIfGen("u1", nil, 0) {
		t.Fatal("expected false for nil snapshot")
	}

	// Evict expired entry and oldest entry when over maxCacheEntries.
	fs.cache = map[string]*fsUserSnapshot{
		"expired": {fetchedAt: time.Now().Add(-userCacheTTL - time.Second)},
		"nilent":  nil,
		"fresh":   {fetchedAt: time.Now()},
	}
	fs.setCachedSnapshot("newcomer", &fsUserSnapshot{fetchedAt: time.Now()})
	if _, ok := fs.cache["newcomer"]; !ok {
		t.Fatal("expected newcomer to be cached")
	}
	if _, ok := fs.cache["expired"]; ok {
		t.Fatal("expected expired entry to be evicted")
	}

	// Generation check rejects stale population after invalidation.
	ctxU := WithUserID(context.Background(), "u-gen")
	fs.invalidateUser(ctxU)
	genBefore := fs.cacheGen["u-gen"]
	fs.invalidateUser(ctxU)
	if fs.setCachedSnapshotIfGen("u-gen", &fsUserSnapshot{fetchedAt: time.Now()}, genBefore) {
		t.Fatal("expected stale generation cache write to be rejected")
	}
	if !fs.setCachedSnapshotIfGen("u-gen", &fsUserSnapshot{fetchedAt: time.Now()}, genBefore+1) {
		t.Fatal("expected matching generation cache write to succeed")
	}

	// ListItemSignatures error guards and cold snapshotLoader path.
	if _, err := fs.ListItemSignatures(context.Background()); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized, got %v", err)
	}
	if _, err := fs.ListItemSignatures(WithUserID(context.Background(), "../bad")); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid, got %v", err)
	}
	wantErr := errors.New("synthetic loader failure")
	fsLoaderErr := &FirestoreStore{
		snapshotLoader: func(ctx context.Context, uid string) (*fsUserSnapshot, error) {
			return nil, wantErr
		},
	}
	if _, err := fsLoaderErr.ListItemSignatures(WithUserID(context.Background(), "u-err")); !errors.Is(err, wantErr) {
		t.Fatalf("expected loader error, got %v", err)
	}
	fsLoaderOK := &FirestoreStore{
		snapshotLoader: func(ctx context.Context, uid string) (*fsUserSnapshot, error) {
			return &fsUserSnapshot{
				items: []fsItemDoc{
					{Title: "Keep Me", ReadingStatus: "unread"},
					{Title: "Skip Wishlist", ReadingStatus: "wishlist"},
				},
				fetchedAt: time.Now(),
			}, nil
		},
	}
	sigs, err := fsLoaderOK.ListItemSignatures(WithUserID(context.Background(), "u-load"))
	if err != nil || len(sigs) != 1 || sigs[0].Title != "Keep Me" {
		t.Fatalf("unexpected cold snapshotLoader signatures: %+v err=%v", sigs, err)
	}

	// Concurrent cache eviction, invalidation, gen-guarded writes, and signature reads under -race.
	raceFS := &FirestoreStore{
		maxCacheEntries: 3,
		snapshotLoader: func(ctx context.Context, uid string) (*fsUserSnapshot, error) {
			return &fsUserSnapshot{
				items:     []fsItemDoc{{Title: "Book " + uid, ReadingStatus: "unread"}},
				fetchedAt: time.Now(),
			}, nil
		},
	}
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			uid := fmt.Sprintf("user-%d", id%5)
			wctx := WithUserID(context.Background(), uid)
			for i := 0; i < 20; i++ {
				if i%4 == 0 {
					raceFS.invalidateUser(wctx)
				}
				raceFS.setCachedSnapshotIfGen(uid, &fsUserSnapshot{
					items:     []fsItemDoc{{Title: fmt.Sprintf("Gen-%d-%d", id, i)}},
					fetchedAt: time.Now(),
				}, uint64(i%3))
				if _, err := raceFS.ListItemSignatures(wctx); err != nil {
					t.Errorf("ListItemSignatures(%s): %v", uid, err)
				}
			}
		}(w)
	}
	wg.Wait()
}

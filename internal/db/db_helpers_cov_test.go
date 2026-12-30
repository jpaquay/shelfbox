package db

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestSQLiteBasicsStatsAndNoOps(t *testing.T) {
	ctx := context.Background()

	// Exercise :memory: Open path
	mem, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open :memory: failed: %v", err)
	}
	if got := mem.Backend(); got != "sqlite" {
		t.Fatalf("expected backend sqlite, got %q", got)
	}
	if err := mem.Ping(ctx); err != nil {
		t.Fatalf("Ping failed: %v", err)
	}
	if ent, err := mem.GetCatalogCache(ctx, "9781234567890", "en"); err != nil || ent != nil {
		t.Fatalf("expected nil catalog cache on sqlite, got ent=%v err=%v", ent, err)
	}
	if err := mem.PutCatalogCache(ctx, CatalogCacheEntry{ISBN13: "9781234567890"}); err != nil {
		t.Fatalf("expected nil err from PutCatalogCache, got %v", err)
	}
	if err := mem.Close(); err != nil {
		t.Fatalf("mem.Close failed: %v", err)
	}

	// File-backed DB: reopen to exercise migrate hitting existing schema v1-v4
	dbPath := filepath.Join(t.TempDir(), "reopen.db")
	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("initial Open failed: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("initial Close failed: %v", err)
	}
	st, err = Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("reopen Open failed: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	if val, err := st.GetSetting(ctx, "nonexistent"); err != nil || val != "" {
		t.Fatalf("expected empty missing setting, got val=%q err=%v", val, err)
	}

	loc, err := st.CreateLocation(ctx, "Study", "", "")
	if err != nil {
		t.Fatalf("CreateLocation: %v", err)
	}
	book, err := st.CreateItem(ctx, ItemInput{
		Title:         "Dune",
		ItemType:      "book",
		SeriesName:    "Dune",
		VolumeNumber:  "1",
		LocationID:    loc.ID,
		ReadingStatus: "read",
		Summary:       "Arrakis",
	})
	if err != nil {
		t.Fatalf("CreateItem book: %v", err)
	}
	if err := st.SetItemCover(ctx, book.ID, "dune.jpg", "https://example.com/dune.jpg"); err != nil {
		t.Fatalf("SetItemCover: %v", err)
	}
	comic, err := st.CreateItem(ctx, ItemInput{
		Title:         "Watchmen",
		ItemType:      "comic",
		ReadingStatus: "unread",
	})
	if err != nil {
		t.Fatalf("CreateItem comic: %v", err)
	}
	if _, err := st.LoanItem(ctx, comic.ID, "Alice", "2026-01-15"); err != nil {
		t.Fatalf("LoanItem: %v", err)
	}
	if _, err := st.CreateItem(ctx, ItemInput{
		Title:         "Future Read",
		ItemType:      "book",
		ReadingStatus: "wishlist",
	}); err != nil {
		t.Fatalf("CreateItem wishlist: %v", err)
	}

	sess, err := st.CreateScanSession(ctx, "shelf.jpg", "image/jpeg", 800, 600, loc.ID, "gemini-test")
	if err != nil {
		t.Fatalf("CreateScanSession: %v", err)
	}
	if _, err := st.SaveScanResults(ctx, sess.ID, "reviewing", "", []ScanCandidateInput{{Title: "Cand"}}); err != nil {
		t.Fatalf("SaveScanResults: %v", err)
	}

	stats, err := st.GetStats(ctx)
	if err != nil {
		t.Fatalf("GetStats: %v", err)
	}
	if stats.TotalItems != 3 || stats.BooksCount != 1 || stats.ComicsCount != 1 ||
		stats.LoanedCount != 1 || stats.WishlistCount != 1 ||
		stats.MissingCovers != 1 || stats.MissingSummaries != 1 ||
		stats.SeriesCount != 1 || stats.LocationsCount != 1 || stats.PendingScans != 1 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
}

func TestSQLiteBackupStripQuotaAndCapEdgeCases(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	if err := st.BackupTo(ctx, "   "); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for blank backup path, got %v", err)
	}
	if err := st.BackupTo(ctx, "bad\x00path.db"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for NUL backup path, got %v", err)
	}

	if err := StripSettingFromSQLiteFile(ctx, "", "secret"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for empty strip path, got %v", err)
	}
	if err := StripSettingFromSQLiteFile(ctx, filepath.Join(t.TempDir(), "missing.db"), "secret"); err == nil {
		t.Fatal("expected error stripping missing sqlite file")
	}
	if err := StripSettingFromSQLiteFile(ctx, filepath.Join(t.TempDir(), "unused.db")); err != nil {
		t.Fatalf("expected nil err with zero keys, got %v", err)
	}

	// Quota edge cases: limit <= 0 fails closed
	if err := st.SetSetting(ctx, "q_neg", "-5"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	if v, ok, err := st.IncrementQuotaIfUnderLimit(ctx, "q_neg", 0); err != nil || ok || v != 0 {
		t.Fatalf("expected (0, false, nil) for limit<=0 negative value, got (%d, %v, %v)", v, ok, err)
	}
	if err := st.SetSetting(ctx, "q_corrupt", "not-a-number"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	if _, ok, err := st.IncrementQuotaIfUnderLimit(ctx, "q_corrupt", 5); err == nil || ok {
		t.Fatalf("expected corrupt quota error, got ok=%v err=%v", ok, err)
	}
	if _, ok, err := st.IncrementQuotaIfUnderLimit(ctx, "q_neg", 5); err == nil || ok {
		t.Fatalf("expected negative quota error, got ok=%v err=%v", ok, err)
	}
	if v, ok, err := st.IncrementQuotaIfUnderLimit(ctx, "q_ok", 1); err != nil || !ok || v != 1 {
		t.Fatalf("expected (1, true, nil), got (%d, %v, %v)", v, ok, err)
	}
	if v, ok, err := st.IncrementQuotaIfUnderLimit(ctx, "q_ok", 1); err != nil || ok || v != 1 {
		t.Fatalf("expected (1, false, nil) at limit, got (%d, %v, %v)", v, ok, err)
	}

	// Daily cap edge cases
	if ok, err := st.ReserveGlobalDailyCap(ctx, "cap_zero", "2026-01-01", 0); err != nil || ok {
		t.Fatalf("expected (false, nil) for capLimit<=0, got (%v, %v)", ok, err)
	}
	if ok, err := st.ReserveGlobalDailyCap(ctx, "cap_day", "2026-01-01", 1); err != nil || !ok {
		t.Fatalf("expected first day reservation allowed, got (%v, %v)", ok, err)
	}
	if ok, err := st.ReserveGlobalDailyCap(ctx, "cap_day", "2026-01-01", 1); err != nil || ok {
		t.Fatalf("expected second same-day reservation denied, got (%v, %v)", ok, err)
	}
	if ok, err := st.ReserveGlobalDailyCap(ctx, "cap_day", "2026-01-02", 1); err != nil || !ok {
		t.Fatalf("expected next day rollover allowed, got (%v, %v)", ok, err)
	}
	if _, err := st.db.ExecContext(ctx, `INSERT INTO global_counters(key, day, count) VALUES ('cap_bad', '2026-01-01', -1)`); err != nil {
		t.Fatalf("insert corrupt counter: %v", err)
	}
	if ok, err := st.ReserveGlobalDailyCap(ctx, "cap_bad", "2026-01-01", 5); err == nil || ok {
		t.Fatalf("expected error for negative daily counter, got ok=%v err=%v", ok, err)
	}
}

func TestSQLiteUpgradeMigrationsFromV1(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "v1.db")
	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	// Simulate a DB stamped only at version 1 with v2/v3/v4 migrations cleared
	if _, err := st.db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE version >= 2`); err != nil {
		t.Fatalf("delete migration stamps: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Reopening runs migrateV2, migrateV3, migrateV4 idempotently
	st, err = Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("reopen Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	var maxVer int
	if err := st.db.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&maxVer); err != nil || maxVer != 4 {
		t.Fatalf("expected max schema version 4, got %d err=%v", maxVer, err)
	}
}

func TestHelpersCoverage(t *testing.T) {
	// CoverURLForItem edge cases
	if got := CoverURLForItem("", "a.jpg"); got != "" {
		t.Fatalf("expected empty cover url for empty id, got %q", got)
	}
	if got := CoverURLForItem("id1", ""); got != "" {
		t.Fatalf("expected empty cover url for empty path, got %q", got)
	}
	if got := CoverURLForItem("id1", "shared:.."); got != "/api/items/id1/cover" {
		t.Fatalf("unexpected url for shared:..: %q", got)
	}
	if got := CoverURLForItem("id1", "shared:."); got != "/api/items/id1/cover" {
		t.Fatalf("unexpected url for shared:.: %q", got)
	}
	if got := CoverURLForItem("id1", "shared:short.jpg"); got != "/api/items/id1/cover?v=short" {
		t.Fatalf("unexpected url for short hash: %q", got)
	}

	// foldLatin complete character table
	folded := foldLatin("àáâãäå æ ç èéêë ìíîï ñ òóôõöø œ ùúûü ýÿ ß Z")
	wantFolded := "aaaaaa ae c eeee iiii n oooooo oe uuuu yy ss z"
	if folded != wantFolded {
		t.Fatalf("foldLatin mismatch: got %q, want %q", folded, wantFolded)
	}

	// normalizeReadingStatusValue
	if got := normalizeReadingStatusValue("reading"); got != "reading" {
		t.Fatalf("unexpected reading status: %q", got)
	}
	if got := normalizeReadingStatusValue("invalid"); got != "unread" {
		t.Fatalf("expected default unread, got %q", got)
	}

	// boundedSearchTerms UTF-8 truncation, short-token dropping, dedup, cap
	longPrefix := strings.Repeat("a", 199) + "éextra"
	if terms := boundedSearchTerms(longPrefix); len(terms) != 1 || len(terms[0]) > maxSearchQueryBytes {
		t.Fatalf("expected truncated valid UTF-8 single term, got %v", terms)
	}
	many := "one two three four a b five six seven eight nine ten eleven twelve thirteen fourteen one"
	gotTerms := boundedSearchTerms(many)
	if len(gotTerms) != maxSearchQueryTokens {
		t.Fatalf("expected %d capped tokens, got %d (%v)", maxSearchQueryTokens, len(gotTerms), gotTerms)
	}

	// matchesSearchTokens edge cases
	if !matchesSearchTokens(Item{Title: "Any"}, "   ") {
		t.Fatal("expected empty query to match")
	}
	if !matchesSearchTokens(Item{Title: "Hello World"}, "hello --- world") {
		t.Fatal("expected punctuation-only token to be ignored")
	}

	// buildLocationTree orphan & cycle handling
	tree := buildLocationTree([]Location{
		{ID: "a", Name: "A", ParentID: "b", DirectCount: 1},
		{ID: "b", Name: "B", ParentID: "a", DirectCount: 2},
		{ID: "c", Name: "C", ParentID: "missing", DirectCount: 3},
	})
	if len(tree) != 3 {
		t.Fatalf("expected 3 nodes, got %d", len(tree))
	}
	if sub, ok := collectSubtreeIDs(tree, "does-not-exist"); ok || sub != nil {
		t.Fatalf("expected (nil, false) for missing root, got (%v, %v)", sub, ok)
	}

	// sortItems all branches
	v1, v2 := 1.0, 2.0
	y2020, y2024 := 2020, 2024
	base := []Item{
		{ID: "1", Title: "Zeta", SeriesName: "", PublishedYear: nil, CreatedAt: "2024-01-01", UpdatedAt: "2024-01-01"},
		{ID: "2", Title: "Beta", SeriesName: "Alpha", VolumeNumSort: &v2, PublishedYear: &y2020, CreatedAt: "2024-01-03", UpdatedAt: "2024-01-02"},
		{ID: "3", Title: "Alpha", SeriesName: "Alpha", VolumeNumSort: &v1, PublishedYear: &y2024, CreatedAt: "2024-01-02", UpdatedAt: "2024-01-03"},
		{ID: "4", Title: "Gamma", SeriesName: "Alpha", VolumeNumSort: &v1, PublishedYear: &y2024, CreatedAt: "2024-01-02", UpdatedAt: "2024-01-03"},
		{ID: "5", Title: "Delta", SeriesName: "Beta", VolumeNumSort: nil, PublishedYear: &y2020, CreatedAt: "2024-01-01", UpdatedAt: "2024-01-04"},
	}

	cp := append([]Item(nil), base...)
	sortItems(cp, "title_asc")
	if cp[0].ID != "3" || cp[len(cp)-1].ID != "1" {
		t.Fatalf("title_asc unexpected order: %s..%s", cp[0].ID, cp[len(cp)-1].ID)
	}

	cp = append([]Item(nil), base...)
	sortItems(cp, "series_asc")
	if got := []string{cp[0].ID, cp[1].ID, cp[2].ID, cp[3].ID, cp[4].ID}; !reflect.DeepEqual(got, []string{"3", "4", "2", "5", "1"}) {
		t.Fatalf("series_asc unexpected order: %v", got)
	}

	cp = append([]Item(nil), base...)
	sortItems(cp, "year_desc")
	if got := []string{cp[0].ID, cp[1].ID, cp[2].ID, cp[3].ID, cp[4].ID}; !reflect.DeepEqual(got, []string{"3", "4", "2", "5", "1"}) {
		t.Fatalf("year_desc unexpected order: %v", got)
	}

	cp = append([]Item(nil), base...)
	sortItems(cp, "created_desc")
	if cp[0].ID != "2" {
		t.Fatalf("created_desc unexpected first item: %s", cp[0].ID)
	}

	cp = append([]Item(nil), base...)
	sortItems(cp, "updated_desc")
	if cp[0].ID != "5" {
		t.Fatalf("updated_desc unexpected first item: %s", cp[0].ID)
	}
}

func TestScansFullLifecycleAndErrors(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	if _, err := st.GetScanSession(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing session, got %v", err)
	}
	if _, err := st.GetScanCandidate(ctx, "missing", "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing candidate, got %v", err)
	}
	if err := st.SetScanImagePath(ctx, "missing", "x.jpg"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for SetScanImagePath, got %v", err)
	}
	if err := st.SetScanTriage(ctx, "missing", "{not-json"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for bad triage json, got %v", err)
	}
	if err := st.SetScanTriage(ctx, "missing", `{"ok":true}`); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for SetScanTriage, got %v", err)
	}
	if err := st.SetScanProgress(ctx, "missing", "{not-json"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for bad progress json, got %v", err)
	}
	if err := st.SetScanProgress(ctx, "missing", `{"pct":50}`); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for SetScanProgress, got %v", err)
	}
	if _, err := st.SaveScanResults(ctx, "missing", "reviewing", "", nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for SaveScanResults, got %v", err)
	}
	if err := st.ConfirmScanCandidate(ctx, "missing", "c", "i", ItemInput{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for ConfirmScanCandidate, got %v", err)
	}
	if err := st.ConfirmScanCandidatesBatch(ctx, "missing", nil); err != nil {
		t.Fatalf("expected nil err for empty batch confirm, got %v", err)
	}
	if err := st.ConfirmScanCandidatesBatch(ctx, "missing", []ScanCandidateConfirm{{CandidateID: "c", ItemID: "i"}}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for batch confirm missing, got %v", err)
	}
	if err := st.SetScanCandidateStatus(ctx, "s", "c", "bad"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for bad candidate status, got %v", err)
	}
	if err := st.SetScanCandidateStatus(ctx, "s", "c", "skipped"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing candidate status update, got %v", err)
	}
	if _, err := st.DeleteScanSession(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for DeleteScanSession, got %v", err)
	}

	sess, err := st.CreateScanSession(ctx, "initial.jpg", "image/jpeg", 1000, 800, "", "model-a")
	if err != nil {
		t.Fatalf("CreateScanSession: %v", err)
	}
	if err := st.SetScanImagePath(ctx, sess.ID, "renamed.jpg"); err != nil {
		t.Fatalf("SetScanImagePath: %v", err)
	}
	sess, err = st.SaveScanResults(ctx, sess.ID, "reviewing", "", []ScanCandidateInput{
		{Title: "First Spine", Confidence: "unknown"},
	})
	if err != nil {
		t.Fatalf("SaveScanResults: %v", err)
	}
	if len(sess.Candidates) != 1 || sess.Candidates[0].Confidence != "medium" || sess.Candidates[0].Position != 1 {
		t.Fatalf("unexpected saved candidate: %+v", sess.Candidates)
	}
	if err := st.SetScanCandidateStatus(ctx, sess.ID, sess.Candidates[0].ID, "skipped"); err != nil {
		t.Fatalf("skip candidate: %v", err)
	}

	// AddScanCandidate appends at position 2 and reopens completed session to reviewing
	added, err := st.AddScanCandidate(ctx, sess.ID, ScanCandidateInput{
		Title:        "Added Spine",
		SeriesName:   "Test Series",
		VolumeNumber: "2",
		ISBN:         "978-2-0000-0001-2",
		ItemType:     "comic",
		Language:     "FR",
	})
	if err != nil {
		t.Fatalf("AddScanCandidate: %v", err)
	}
	if added.Position != 2 || added.Confidence != "high" || added.Status != "pending" {
		t.Fatalf("unexpected added candidate: %+v", added)
	}

	sessions, err := st.ListScanSessions(ctx, 0)
	if err != nil || len(sessions) != 1 || sessions[0].ImagePath != "renamed.jpg" || sessions[0].Status != "reviewing" {
		t.Fatalf("unexpected ListScanSessions: %+v err=%v", sessions, err)
	}

	imgPath, err := st.DeleteScanSession(ctx, sess.ID)
	if err != nil || imgPath != "renamed.jpg" {
		t.Fatalf("unexpected DeleteScanSession: path=%q err=%v", imgPath, err)
	}
	if _, err := st.GetScanSession(ctx, sess.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected session deleted, got %v", err)
	}

	// ListItemSignatures excludes wishlist items
	if _, err := st.CreateItem(ctx, ItemInput{
		Title:        "Owned Book",
		SeriesName:   "Saga",
		VolumeNumber: "1",
		Authors:      "Writer",
		ISBN13:       "9781234567890",
	}); err != nil {
		t.Fatalf("CreateItem owned: %v", err)
	}
	if _, err := st.CreateItem(ctx, ItemInput{
		Title:         "Wish Book",
		ReadingStatus: "wishlist",
	}); err != nil {
		t.Fatalf("CreateItem wish: %v", err)
	}
	sigs, err := st.ListItemSignatures(ctx)
	if err != nil || len(sigs) != 1 || sigs[0].Title != "Owned Book" || sigs[0].ISBN13 != "9781234567890" {
		t.Fatalf("unexpected ListItemSignatures: %+v err=%v", sigs, err)
	}
}

func TestItemsLabelsLocationsAndTenantErrors(t *testing.T) {
	if got := UserIDFromContext(nil); got != "" {
		t.Fatalf("expected empty user id for nil context, got %q", got)
	}
	if got := pickCandidateISBN(ItemInput{ISBN10: "0-306-40615-2"}); got != "0306406152" {
		t.Fatalf("unexpected ISBN10 fallback: %q", got)
	}
	if got := normalizeHexColor("#ZZZZZZ"); got != "#4f6d7a" {
		t.Fatalf("unexpected fallback hex color: %q", got)
	}

	st := openTestStore(t)
	ctx := context.Background()

	// Not-found paths across items/series/labels/locations
	if _, err := st.GetItem(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetItem missing: %v", err)
	}
	if _, err := st.UpdateItem(ctx, "missing", ItemInput{Title: "X"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpdateItem missing: %v", err)
	}
	if err := st.DeleteItem(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DeleteItem missing: %v", err)
	}
	if err := st.SetItemEnrichment(ctx, "missing", "", "", "", "", "", "", nil, nil, "done", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SetItemEnrichment missing: %v", err)
	}
	if err := st.SetItemCover(ctx, "missing", "c.jpg", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SetItemCover missing: %v", err)
	}
	if err := st.ClearItemCover(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ClearItemCover missing: %v", err)
	}
	if _, err := st.LoanItem(ctx, "missing", "Bob", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("LoanItem missing: %v", err)
	}
	if _, err := st.ReturnItem(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ReturnItem missing: %v", err)
	}
	if _, err := st.GetSeries(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetSeries missing: %v", err)
	}
	if _, err := st.UpdateSeries(ctx, "missing", "book", "", nil, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpdateSeries missing: %v", err)
	}
	if _, err := st.GetLabel(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetLabel missing: %v", err)
	}
	if _, err := st.UpdateLabel(ctx, "missing", "Tag", "#112233"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpdateLabel missing: %v", err)
	}
	if err := st.DeleteLabel(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DeleteLabel missing: %v", err)
	}
	if _, err := st.GetLocation(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetLocation missing: %v", err)
	}
	if _, err := st.UpdateLocation(ctx, "missing", "Loc", "", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpdateLocation missing: %v", err)
	}
	if err := st.DeleteLocation(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DeleteLocation missing: %v", err)
	}

	// Labels validation & conflicts
	if _, err := st.CreateLabel(ctx, "  ", "#112233"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("CreateLabel blank: %v", err)
	}
	lb1, err := st.CreateLabel(ctx, "Signed", "#AABBCC")
	if err != nil {
		t.Fatalf("CreateLabel lb1: %v", err)
	}
	if _, err := st.CreateLabel(ctx, "Signed", "#112233"); !errors.Is(err, ErrConflict) {
		t.Fatalf("CreateLabel dup: %v", err)
	}
	lb2, err := st.CreateLabel(ctx, "Rare", "#112233")
	if err != nil {
		t.Fatalf("CreateLabel lb2: %v", err)
	}
	if _, err := st.UpdateLabel(ctx, lb2.ID, " ", "#112233"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("UpdateLabel blank: %v", err)
	}
	if _, err := st.UpdateLabel(ctx, lb2.ID, lb1.Name, "#112233"); !errors.Is(err, ErrConflict) {
		t.Fatalf("UpdateLabel dup: %v", err)
	}

	// Locations validation
	if _, err := st.CreateLocation(ctx, " ", "", ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("CreateLocation blank: %v", err)
	}
	if _, err := st.CreateLocation(ctx, "Child", "", "no-such-parent"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("CreateLocation bad parent: %v", err)
	}
	loc, err := st.CreateLocation(ctx, "Root", "", "")
	if err != nil {
		t.Fatalf("CreateLocation root: %v", err)
	}
	if _, err := st.UpdateLocation(ctx, loc.ID, " ", "", ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("UpdateLocation blank: %v", err)
	}
	if _, err := st.UpdateLocation(ctx, loc.ID, "Root", "", loc.ID); !errors.Is(err, ErrInvalid) {
		t.Fatalf("UpdateLocation self-parent: %v", err)
	}
	if _, err := st.UpdateLocation(ctx, loc.ID, "Root", "", "no-such-parent"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("UpdateLocation missing parent: %v", err)
	}
}

func TestSQLiteBackupStripCorruptAndQuotaConcurrency(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	// Seed a sensitive setting and an item.
	if err := st.SetSetting(ctx, "gemini_api_key", "synthetic-secret-value"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	if _, err := st.CreateItem(ctx, ItemInput{Title: "Backup Book"}); err != nil {
		t.Fatalf("CreateItem: %v", err)
	}

	// BackupTo a non-empty directory path fails cleanly.
	nonEmptyDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(nonEmptyDir, "keep"), []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile keep: %v", err)
	}
	if err := st.BackupTo(ctx, nonEmptyDir); err == nil {
		t.Fatal("expected error backing up into a non-empty directory path")
	}

	// BackupTo + StripSettingFromSQLiteFile removes secret in backup while preserving live DB.
	backupPath := filepath.Join(t.TempDir(), "backup.db")
	if err := st.BackupTo(ctx, backupPath); err != nil {
		t.Fatalf("BackupTo: %v", err)
	}
	if err := StripSettingFromSQLiteFile(ctx, "bad\x00path.db", "gemini_api_key"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for NUL strip path, got %v", err)
	}
	if err := StripSettingFromSQLiteFile(ctx, backupPath, "gemini_api_key"); err != nil {
		t.Fatalf("StripSettingFromSQLiteFile: %v", err)
	}
	reopened, err := Open(ctx, backupPath)
	if err != nil {
		t.Fatalf("Open backup: %v", err)
	}
	defer reopened.Close()
	if val, err := reopened.GetSetting(ctx, "gemini_api_key"); err != nil || val != "" {
		t.Fatalf("expected secret stripped from backup, got val=%q err=%v", val, err)
	}
	if _, total, err := reopened.ListItems(ctx, ItemFilter{}); err != nil || total != 1 {
		t.Fatalf("expected 1 item in backup, got total=%d err=%v", total, err)
	}
	if val, err := st.GetSetting(ctx, "gemini_api_key"); err != nil || val != "synthetic-secret-value" {
		t.Fatalf("expected live DB secret preserved, got val=%q err=%v", val, err)
	}

	// StripSettingFromSQLiteFile fails cleanly on a corrupt non-SQLite file.
	corruptPath := filepath.Join(t.TempDir(), "corrupt.db")
	if err := os.WriteFile(corruptPath, []byte("this is not a valid sqlite database"), 0o600); err != nil {
		t.Fatalf("WriteFile corrupt: %v", err)
	}
	if err := StripSettingFromSQLiteFile(ctx, corruptPath, "gemini_api_key"); err == nil {
		t.Fatal("expected error stripping corrupt sqlite file")
	}

	// Concurrent IncrementQuotaIfUnderLimit enforces exact cap without overshoot.
	const quotaLimit = 5
	const quotaWorkers = 16
	var quotaAllowed atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < quotaWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, ok, err := st.IncrementQuotaIfUnderLimit(ctx, "concurrent_quota", quotaLimit)
			if err != nil {
				t.Errorf("IncrementQuotaIfUnderLimit err: %v", err)
				return
			}
			if ok {
				quotaAllowed.Add(1)
			}
		}()
	}
	wg.Wait()
	if got := quotaAllowed.Load(); got != quotaLimit {
		t.Fatalf("concurrent quota allowed = %d, want exact cap %d", got, quotaLimit)
	}

	// Concurrent ReserveGlobalDailyCap enforces exact daily cap without overshoot.
	const capLimit = 4
	const capWorkers = 16
	var capAllowed atomic.Int32
	for i := 0; i < capWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := st.ReserveGlobalDailyCap(ctx, "concurrent_cap", "2026-12-30", capLimit)
			if err != nil {
				t.Errorf("ReserveGlobalDailyCap err: %v", err)
				return
			}
			if ok {
				capAllowed.Add(1)
			}
		}()
	}
	wg.Wait()
	if got := capAllowed.Load(); got != capLimit {
		t.Fatalf("concurrent daily cap allowed = %d, want exact cap %d", got, capLimit)
	}
}

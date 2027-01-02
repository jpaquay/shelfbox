package db

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestDBHardenR147_BackupStripAndQuotaBoundariesRace(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tmpDir := t.TempDir()
	dbFile := filepath.Join(tmpDir, "shelfbox-r147.db")

	st, err := Open(ctx, dbFile)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// Nil receiver guards.
	var nilStore *SQLiteStore
	if err := nilStore.BackupTo(ctx, filepath.Join(tmpDir, "x.db")); !errors.Is(err, ErrInvalid) {
		t.Fatalf("nil BackupTo err = %v, want ErrInvalid", err)
	}
	if _, _, err := nilStore.IncrementQuotaIfUnderLimit(ctx, "q", 5); !errors.Is(err, ErrInvalid) {
		t.Fatalf("nil IncrementQuotaIfUnderLimit err = %v, want ErrInvalid", err)
	}
	if _, err := nilStore.ReserveGlobalDailyCap(ctx, "c", "2027-01-02", 5); !errors.Is(err, ErrInvalid) {
		t.Fatalf("nil ReserveGlobalDailyCap err = %v, want ErrInvalid", err)
	}

	// BackupTo rejects canceled ctx, active DB path, symlinked parent dir pointing to active DB, and directory.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := st.BackupTo(canceled, filepath.Join(tmpDir, "cancel.db")); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled BackupTo err = %v, want context.Canceled", err)
	}
	if err := st.BackupTo(ctx, dbFile); !errors.Is(err, ErrInvalid) {
		t.Fatalf("active DB BackupTo err = %v, want ErrInvalid", err)
	}
	if err := st.BackupTo(ctx, dbFile+"-wal"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("active WAL BackupTo err = %v, want ErrInvalid", err)
	}
	linkDir := filepath.Join(t.TempDir(), "linkdir")
	if err := os.Symlink(tmpDir, linkDir); err != nil {
		t.Fatalf("os.Symlink dir: %v", err)
	}
	if err := st.BackupTo(ctx, filepath.Join(linkDir, "shelfbox-r147.db")); !errors.Is(err, ErrInvalid) {
		t.Fatalf("symlinked parent active DB BackupTo err = %v, want ErrInvalid", err)
	}
	if err := st.BackupTo(ctx, tmpDir); !errors.Is(err, ErrInvalid) {
		t.Fatalf("directory BackupTo err = %v, want ErrInvalid", err)
	}

	// BackupTo + StripSettingFromSQLiteFile removes secret setting while retaining non-secret setting.
	if err := st.SetSetting(ctx, "secret_r147", "dummy-secret-val"); err != nil {
		t.Fatalf("SetSetting secret: %v", err)
	}
	if err := st.SetSetting(ctx, "public_r147", "keep-me"); err != nil {
		t.Fatalf("SetSetting public: %v", err)
	}
	backupFile := filepath.Join(tmpDir, "backup-r147.db")
	if err := st.BackupTo(ctx, backupFile); err != nil {
		t.Fatalf("BackupTo: %v", err)
	}
	info, err := os.Stat(backupFile)
	if err != nil {
		t.Fatalf("stat backup: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("backup perm = %o, want 0600", info.Mode().Perm())
	}
	if err := StripSettingFromSQLiteFile(ctx, backupFile); err != nil {
		t.Fatalf("StripSettingFromSQLiteFile no-op: %v", err)
	}
	if err := StripSettingFromSQLiteFile(canceled, backupFile, "secret_r147"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled StripSettingFromSQLiteFile err = %v, want context.Canceled", err)
	}
	if err := StripSettingFromSQLiteFile(ctx, tmpDir, "secret_r147"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("directory StripSettingFromSQLiteFile err = %v, want ErrInvalid", err)
	}
	if err := StripSettingFromSQLiteFile(ctx, backupFile, "secret_r147"); err != nil {
		t.Fatalf("StripSettingFromSQLiteFile: %v", err)
	}
	bakStore, err := Open(ctx, backupFile)
	if err != nil {
		t.Fatalf("Open backup: %v", err)
	}
	defer bakStore.Close()
	if got, err := bakStore.GetSetting(ctx, "secret_r147"); err != nil || got != "" {
		t.Fatalf("secret_r147 after strip = (%q, %v), want empty", got, err)
	}
	if got, err := bakStore.GetSetting(ctx, "public_r147"); err != nil || got != "keep-me" {
		t.Fatalf("public_r147 after strip = (%q, %v), want keep-me", got, err)
	}

	// Quota edge cases: limit<=0 clamping, corrupt/negative fail closed, nil context, daily rollover.
	if err := st.SetSetting(ctx, "quota_neg", "-5"); err != nil {
		t.Fatalf("SetSetting quota_neg: %v", err)
	}
	if val, allowed, err := st.IncrementQuotaIfUnderLimit(ctx, "quota_neg", 0); err != nil || allowed || val != 0 {
		t.Fatalf("limit=0 negative = (%d, %v, %v), want (0, false, nil)", val, allowed, err)
	}
	if _, allowed, err := st.IncrementQuotaIfUnderLimit(ctx, "quota_neg", 5); err == nil || allowed {
		t.Fatalf("limit>0 negative = (%v, %v), want error and false", allowed, err)
	}
	if err := st.SetSetting(ctx, "quota_bad", "nan"); err != nil {
		t.Fatalf("SetSetting quota_bad: %v", err)
	}
	if _, allowed, err := st.IncrementQuotaIfUnderLimit(ctx, "quota_bad", 5); err == nil || allowed {
		t.Fatalf("limit>0 corrupt = (%v, %v), want error and false", allowed, err)
	}

	if allowed, err := st.ReserveGlobalDailyCap(ctx, "cap_r147", "2027-01-01", 0); err != nil || allowed {
		t.Fatalf("capLimit=0 = (%v, %v), want (false, nil)", allowed, err)
	}
	// Seed negative counter for yesterday; active day rollover resets cleanly to 1.
	if _, err := st.db.ExecContext(ctx, `INSERT INTO global_counters(key, day, count) VALUES (?, ?, ?)`, "cap_r147", "2027-01-01", -3); err != nil {
		t.Fatalf("seed negative counter: %v", err)
	}
	if allowed, err := st.ReserveGlobalDailyCap(ctx, "cap_r147", "2027-01-01", 5); err == nil || allowed {
		t.Fatalf("active-day negative counter = (%v, %v), want error", allowed, err)
	}
	var nilCtx context.Context
	if allowed, err := st.ReserveGlobalDailyCap(nilCtx, "cap_r147", "2027-01-02", 2); err != nil || !allowed {
		t.Fatalf("day rollover ReserveGlobalDailyCap = (%v, %v), want (true, nil)", allowed, err)
	}

	// Concurrent -race contention: exactly 5 out of 20 goroutines allowed for both quota and daily cap.
	var quotaAllowed, capAllowed atomic.Int32
	var wg sync.WaitGroup
	for g := 0; g < 20; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, ok, err := st.IncrementQuotaIfUnderLimit(ctx, "quota_race_r147", 5); err != nil {
				t.Errorf("IncrementQuotaIfUnderLimit: %v", err)
			} else if ok {
				quotaAllowed.Add(1)
			}
			if ok, err := st.ReserveGlobalDailyCap(ctx, "cap_race_r147", "2027-01-02", 5); err != nil {
				t.Errorf("ReserveGlobalDailyCap: %v", err)
			} else if ok {
				capAllowed.Add(1)
			}
		}()
	}
	wg.Wait()
	if quotaAllowed.Load() != 5 || capAllowed.Load() != 5 {
		t.Fatalf("allowed counts = (quota=%d, cap=%d), want (5, 5)", quotaAllowed.Load(), capAllowed.Load())
	}
}

func TestDBHardenR147_SearchTokensSeriesMetricsAndLocationCycles(t *testing.T) {
	t.Parallel()

	// boundedSearchTerms & sanitizeFTSQuery edges.
	if got := boundedSearchTerms("a b c d"); len(got) != 4 {
		t.Fatalf("4 single-char terms = %v, want len 4", got)
	}
	if got := boundedSearchTerms("a b c d e"); len(got) != 0 {
		t.Fatalf("5 single-char terms = %v, want empty", got)
	}
	if got := boundedSearchTerms(`"one" ONE` + "\x00\x7f" + " two"); len(got) != 2 || got[0] != "one" || got[1] != "two" {
		t.Fatalf("dedup/quote/ctrl terms = %v, want [one two]", got)
	}
	var many []string
	for i := 0; i < 15; i++ {
		many = append(many, fmt.Sprintf("tok%02d", i))
	}
	if got := boundedSearchTerms(strings.Join(many, " ")); len(got) != maxSearchQueryTokens {
		t.Fatalf("capped terms len = %d, want %d", len(got), maxSearchQueryTokens)
	}
	// Trailing split multi-byte UTF-8 at maxSearchQueryBytes (200) must stay valid UTF-8.
	longUTF8 := strings.Repeat("a", maxSearchQueryBytes-1) + "é"
	fts := sanitizeFTSQuery(longUTF8)
	if !strings.HasPrefix(fts, `"`) || strings.ContainsRune(fts, '\uFFFD') {
		t.Fatalf("sanitizeFTSQuery produced invalid UTF-8: %q", fts)
	}

	// foldLatin ligatures & diacritics.
	it := Item{Title: "L'Œuvre", Authors: "Cæsar Straße", Notes: "Garçon naïve"}
	if !matchesSearchTokens(it, "oeuvre caesar strasse garcon naive") {
		t.Fatalf("expected matchesSearchTokens to fold ligatures and diacritics")
	}

	// computeSeriesMetrics handles NaN, Inf, 0, fractional, >1e6, and upper=500 vs 501 boundary.
	nanVal := math.NaN()
	infVal := math.Inf(1)
	zeroVal := 0.0
	fracVal := 1.5
	hugeVal := 1_000_001.0
	oneVal := 1.0
	threeVal := 3.0
	exp500 := 500
	exp501 := 501

	sr := Series{ExpectedTotal: &exp500}
	items := []Item{
		{ID: "i-nan", SeriesName: "S", VolumeNumSort: &nanVal, ReadingStatus: "unread"},
		{ID: "i-inf", SeriesName: "S", VolumeNumSort: &infVal, ReadingStatus: "unread"},
		{ID: "i-zero", SeriesName: "S", VolumeNumSort: &zeroVal, ReadingStatus: "unread"},
		{ID: "i-frac", SeriesName: "S", VolumeNumSort: &fracVal, ReadingStatus: "unread"},
		{ID: "i-huge", SeriesName: "S", VolumeNumSort: &hugeVal, ReadingStatus: "unread"},
		{ID: "i-1", SeriesName: "S", VolumeNumSort: &oneVal, ReadingStatus: "unread"},
		{ID: "i-3", SeriesName: "S", VolumeNumSort: &threeVal, ReadingStatus: "wishlist"},
	}
	computeSeriesMetrics(&sr, items, true)
	if sr.OwnedCount != 6 || sr.WishlistCount != 1 || sr.MaxVolume != 3 {
		t.Fatalf("unexpected series counts: %+v", sr)
	}
	if len(sr.MissingVolumes) != 499 {
		t.Fatalf("expected 499 missing volumes for expected=500, got %d", len(sr.MissingVolumes))
	}
	sr.ExpectedTotal = &exp501
	computeSeriesMetrics(&sr, items, false)
	if len(sr.MissingVolumes) != 0 {
		t.Fatalf("expected 0 missing volumes for expected=501 cap, got %d", len(sr.MissingVolumes))
	}

	// buildLocationTree, locationPathsMapTx, locationSubtreeIDsTx terminate safely on cycles.
	ctx := context.Background()
	st, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	_, err = st.db.ExecContext(ctx, `
		INSERT INTO locations(id, name, description, parent_id, created_at, updated_at) VALUES
		('c1', 'Cycle One', '', 'c2', '2027-01-01T00:00:00Z', '2027-01-01T00:00:00Z'),
		('c2', 'Cycle Two', '', 'c1', '2027-01-01T00:00:00Z', '2027-01-01T00:00:00Z')
	`)
	if err != nil {
		t.Fatalf("insert cyclic locations: %v", err)
	}
	locs, err := st.ListLocations(ctx)
	if err != nil || len(locs) != 2 {
		t.Fatalf("ListLocations cyclic = (%+v, %v)", locs, err)
	}
	paths, err := st.locationPathsMap(ctx)
	if err != nil || len(paths) != 2 {
		t.Fatalf("locationPathsMap cyclic = (%+v, %v)", paths, err)
	}
	sub, err := st.locationSubtreeIDs(ctx, "c1")
	if err != nil || len(sub) != 2 {
		t.Fatalf("locationSubtreeIDs cyclic = (%v, %v)", sub, err)
	}

	// UpdateLocation rejects whitespace-padded self-parent and descendant cycle.
	root, err := st.CreateLocation(ctx, "Root R147", "", "")
	if err != nil {
		t.Fatalf("CreateLocation root: %v", err)
	}
	child, err := st.CreateLocation(ctx, "Child R147", "", root.ID)
	if err != nil {
		t.Fatalf("CreateLocation child: %v", err)
	}
	if _, err := st.UpdateLocation(ctx, root.ID, "Root R147", "", "  "+root.ID+"  "); !errors.Is(err, ErrInvalid) {
		t.Fatalf("self-parent err = %v, want ErrInvalid", err)
	}
	if _, err := st.UpdateLocation(ctx, root.ID, "Root R147", "", child.ID); !errors.Is(err, ErrInvalid) {
		t.Fatalf("descendant cycle err = %v, want ErrInvalid", err)
	}

	// UpdateSeries & UpdateLabel edge cases.
	it1, err := st.CreateItem(ctx, ItemInput{Title: "Vol 1", SeriesName: "Series R147", ItemType: "manga", VolumeNumber: "1"})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}
	negExp := -5
	updatedSer, err := st.UpdateSeries(ctx, it1.SeriesID, "   ", "Pub R147", &negExp, "notes")
	if err != nil {
		t.Fatalf("UpdateSeries: %v", err)
	}
	if updatedSer.ItemType != "manga" || updatedSer.ExpectedTotal != nil {
		t.Fatalf("UpdateSeries unexpected result: %+v", updatedSer)
	}
	if _, err := st.UpdateSeries(ctx, "missing-series", "book", "", nil, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing UpdateSeries err = %v, want ErrNotFound", err)
	}
	lb1, err := st.CreateLabel(ctx, "LabelOne", "not-a-color")
	if err != nil {
		t.Fatalf("CreateLabel: %v", err)
	}
	if lb1.Color != "#4f6d7a" {
		t.Fatalf("invalid color fallback = %q, want #4f6d7a", lb1.Color)
	}
	if _, err := st.CreateLabel(ctx, "labelone", "#112233"); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate label err = %v, want ErrConflict", err)
	}
	if _, err := st.UpdateLabel(ctx, lb1.ID, strings.Repeat("x", maxLabelNameRunes+1), "#112233"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("oversized label err = %v, want ErrInvalid", err)
	}
}

func TestDBHardenR147_BulkImportSeriesPublisherAndFirestoreConflictRace(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// Pre-create series with empty publisher; row 1 sets it, row 2 must NOT overwrite it.
	if _, err := st.db.ExecContext(ctx, `
		INSERT INTO series(id, name, item_type, publisher, created_at, updated_at)
		VALUES ('ser-r147', 'Shared Series R147', 'book', '', '2027-01-01T00:00:00Z', '2027-01-01T00:00:00Z')
	`); err != nil {
		t.Fatalf("insert series: %v", err)
	}
	sess, err := st.CreateScanSession(ctx, "scan-r147.jpg", "image/jpeg", 640, 480, "", "model-r147")
	if err != nil {
		t.Fatalf("CreateScanSession: %v", err)
	}
	cand, err := st.AddScanCandidate(ctx, sess.ID, ScanCandidateInput{Title: "Cand R147"})
	if err != nil {
		t.Fatalf("AddScanCandidate: %v", err)
	}

	res, err := st.BulkImportItems(ctx, []ImportItemRow{
		{Line: 1, Input: ItemInput{Title: "First R147", SeriesName: "Shared Series R147", Publisher: "Pub Alpha", ScanCandidateID: cand.ID}},
		{Line: 2, Input: ItemInput{Title: "Bad Cand R147", ScanCandidateID: "missing-cand-r147"}},
		{Line: 3, Input: ItemInput{Title: "Second R147", SeriesName: "shared series r147", Publisher: "Pub Beta"}},
	})
	if err != nil {
		t.Fatalf("SQLite BulkImportItems: %v", err)
	}
	if res.Summary.Created != 2 || res.Summary.Invalid != 1 {
		t.Fatalf("SQLite BulkImportItems summary = %+v, want created=2 invalid=1", res.Summary)
	}
	ser, err := st.GetSeries(ctx, "ser-r147")
	if err != nil || ser.Publisher != "Pub Alpha" {
		t.Fatalf("series publisher after batch = (%+v, %v), want Pub Alpha", ser, err)
	}

	// FirestoreStore.BulkImportItems offline error/conflict/cancel paths.
	var nilFS *FirestoreStore
	validCtx := WithUserID(ctx, "uid-r147")
	if _, err := nilFS.BulkImportItems(validCtx, []ImportItemRow{{Line: 1, Input: ItemInput{Title: "X"}}}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("nil FirestoreStore err = %v, want ErrInvalid", err)
	}
	if _, err := nilFS.BulkImportItems(ctx, nil); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("missing UID FirestoreStore err = %v, want ErrUnauthorized", err)
	}

	var calls atomic.Int32
	fs := &FirestoreStore{
		snapshotLoader: func(_ context.Context, _ string) (*fsUserSnapshot, error) {
			return &fsUserSnapshot{}, nil
		},
		bulkImportWriter: func(_ context.Context, _ string, doc fsItemDoc) error {
			calls.Add(1)
			if doc.Title == "Conflict Row" {
				return ErrConflict
			}
			if doc.Title == "Fail Row" {
				return errors.New("simulated write failure")
			}
			return nil
		},
	}
	fsRes, err := fs.BulkImportItems(validCtx, []ImportItemRow{
		{Line: 1, Input: ItemInput{Title: "OK Row"}},
		{Line: 2, Input: ItemInput{Title: "Conflict Row"}},
	})
	if err != nil {
		t.Fatalf("Firestore BulkImportItems conflict path: %v", err)
	}
	if fsRes.Summary.Created != 1 || fsRes.Summary.DuplicateSkipped != 1 {
		t.Fatalf("Firestore summary = %+v, want created=1 dup=1", fsRes.Summary)
	}
	if _, err := fs.BulkImportItems(validCtx, []ImportItemRow{{Line: 1, Input: ItemInput{Title: "Fail Row"}}}); err == nil {
		t.Fatal("expected non-conflict writer error to propagate")
	}

	// Concurrent -race calls against offline FirestoreStore BulkImportItems.
	var wg sync.WaitGroup
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				uCtx := WithUserID(ctx, fmt.Sprintf("uid-r147-%d", id))
				r, err := fs.BulkImportItems(uCtx, []ImportItemRow{
					{Line: 1, Input: ItemInput{Title: "OK Row"}},
					{Line: 2, Input: ItemInput{Title: "Conflict Row"}},
				})
				if err != nil || r.Summary.Created != 1 || r.Summary.DuplicateSkipped != 1 {
					t.Errorf("concurrent BulkImportItems g=%d i=%d: (%+v, %v)", id, i, r.Summary, err)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	if calls.Load() == 0 {
		t.Fatal("expected bulkImportWriter to be called")
	}
}

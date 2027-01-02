package db

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDBHardenR129_BulkImportRollbackRefsAndSeriesCachingRace(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	// Nil store fails closed.
	var nilStore *SQLiteStore
	if _, err := nilStore.BulkImportItems(ctx, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("nil store BulkImportItems err=%v want ErrInvalid", err)
	}

	st, err := Open(ctx, filepath.Join(t.TempDir(), "r129_import.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Empty slice returns empty result without error.
	if res, err := st.BulkImportItems(ctx, nil); err != nil || len(res.Results) != 0 {
		t.Fatalf("empty BulkImportItems = (%+v, %v)", res, err)
	}

	// Over MaxBulkImportRows fails with ErrInvalid.
	tooMany := make([]ImportItemRow, MaxBulkImportRows+1)
	if _, err := st.BulkImportItems(ctx, tooMany); !errors.Is(err, ErrInvalid) {
		t.Fatalf("oversized BulkImportItems err=%v want ErrInvalid", err)
	}

	loc, err := st.CreateLocation(ctx, "Import Shelf R129", "", "")
	if err != nil {
		t.Fatalf("CreateLocation: %v", err)
	}
	lbl, err := st.CreateLabel(ctx, "Imported R129", "#112233")
	if err != nil {
		t.Fatalf("CreateLabel: %v", err)
	}

	// Seed existing item with ISBN-10 and a blank-publisher series.
	if _, err := st.CreateItem(ctx, ItemInput{
		Title:        "Existing Vol 1",
		SeriesName:   "Cached Series R129",
		VolumeNumber: "1",
		ISBN10:       "0306406152",
		ItemType:     "comic",
	}); err != nil {
		t.Fatalf("CreateItem seed: %v", err)
	}

	rows := []ImportItemRow{
		{Line: 1, Input: ItemInput{Title: "Bad Loc", LocationID: "no-such-loc"}},
		{Line: 2, Input: ItemInput{Title: "Bad Label", LabelIDs: []string{"no-such-label"}}},
		{Line: 3, Input: ItemInput{Title: "Bad Candidate", ScanCandidateID: "no-such-cand"}},
		{Line: 4, Input: ItemInput{Title: "Dup Existing via ISBN13", ISBN13: "9780306406157"}},
		{Line: 5, Input: ItemInput{
			Title:        "Vol 2 R129",
			SeriesName:   "Cached Series R129",
			VolumeNumber: "2",
			Publisher:    "Backfill Pub R129",
			ISBN13:       "9780140449136",
			LocationID:   loc.ID,
			LabelIDs:     []string{lbl.ID},
		}},
		{Line: 6, Input: ItemInput{Title: "Intra-Batch Dup", ISBN13: "9780140449136"}},
		{Line: 7, Input: ItemInput{Title: "New Series R129", SeriesName: "Fresh Series R129", VolumeNumber: "1"}},
	}

	res, err := st.BulkImportItems(ctx, rows)
	if err != nil {
		t.Fatalf("BulkImportItems: %v", err)
	}
	if res.Summary.Created != 2 || res.Summary.DuplicateSkipped != 2 || res.Summary.Invalid != 3 {
		t.Fatalf("unexpected summary: %+v results=%+v", res.Summary, res.Results)
	}

	series, err := st.ListSeries(ctx)
	if err != nil {
		t.Fatalf("ListSeries: %v", err)
	}
	foundBackfill := false
	for _, sr := range series {
		if sr.Name == "Cached Series R129" && sr.Publisher == "Backfill Pub R129" {
			foundBackfill = true
		}
	}
	if !foundBackfill {
		t.Fatalf("expected publisher backfill on existing series, got %+v", series)
	}

	// Concurrent BulkImportItems sharing the same ISBN inserts exactly once.
	const workers = 6
	var wg sync.WaitGroup
	var createdTotal int
	var mu sync.Mutex
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, bErr := st.BulkImportItems(ctx, []ImportItemRow{
				{Line: 1, Input: ItemInput{Title: "Race ISBN Book", ISBN13: "9780201633610"}},
			})
			if bErr != nil {
				t.Errorf("concurrent BulkImportItems: %v", bErr)
				return
			}
			mu.Lock()
			createdTotal += r.Summary.Created
			mu.Unlock()
		}()
	}
	wg.Wait()
	if createdTotal != 1 {
		t.Fatalf("concurrent duplicate ISBN created %d rows, want 1", createdTotal)
	}
}

func TestDBHardenR129_ScanBatchRollbackAndStatusTransitions(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "r129_scans.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	sess, err := st.CreateScanSession(ctx, "shelf-r129.jpg", "image/jpeg", 800, 600, "", "gemini-2.5-flash")
	if err != nil {
		t.Fatalf("CreateScanSession: %v", err)
	}

	// Invalid JSON rejected on triage and progress.
	if err := st.SetScanTriage(ctx, sess.ID, "{bad"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("SetScanTriage invalid JSON err=%v want ErrInvalid", err)
	}
	if err := st.SetScanProgress(ctx, sess.ID, "{bad"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("SetScanProgress invalid JSON err=%v want ErrInvalid", err)
	}
	if err := st.SetScanTriage(ctx, "missing-sess", `{"ok":true}`); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SetScanTriage missing err=%v want ErrNotFound", err)
	}
	if err := st.SetScanProgress(ctx, "missing-sess", `{"pct":50}`); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SetScanProgress missing err=%v want ErrNotFound", err)
	}

	// Invalid status and missing session checks on SaveScanResults.
	if _, err := st.SaveScanResults(ctx, sess.ID, "bogus", "", nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("SaveScanResults bogus status err=%v want ErrInvalid", err)
	}
	if _, err := st.SaveScanResults(ctx, "missing-sess", "reviewing", "", nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SaveScanResults missing err=%v want ErrNotFound", err)
	}

	saved, err := st.SaveScanResults(ctx, sess.ID, "reviewing", "", []ScanCandidateInput{
		{Position: 1, Title: "Cand 1 R129", ItemType: "book", Confidence: "unknown"},
		{Position: 2, Title: "Cand 2 R129", ItemType: "comic", Confidence: "high"},
	})
	if err != nil || len(saved.Candidates) != 2 {
		t.Fatalf("SaveScanResults: %v len=%d", err, len(saved.Candidates))
	}
	c1, c2 := saved.Candidates[0], saved.Candidates[1]
	if c1.Confidence != "medium" {
		t.Fatalf("expected unknown confidence normalized to medium, got %q", c1.Confidence)
	}

	// Empty batch confirm is a no-op.
	if err := st.ConfirmScanCandidatesBatch(ctx, sess.ID, nil); err != nil {
		t.Fatalf("empty ConfirmScanCandidatesBatch: %v", err)
	}

	// Atomic rollback when second confirm references a missing candidate.
	item, err := st.CreateItem(ctx, ItemInput{Title: "Confirmed R129", ItemType: "book"})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}
	if err := st.ConfirmScanCandidatesBatch(ctx, sess.ID, []ScanCandidateConfirm{
		{CandidateID: c1.ID, ItemID: item.ID, Edited: ItemInput{Title: "Confirmed R129"}},
		{CandidateID: "missing-cand-r129", ItemID: item.ID, Edited: ItemInput{Title: "Ghost"}},
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("batch confirm with missing candidate err=%v want ErrNotFound", err)
	}
	afterRB, err := st.GetScanSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetScanSession after rollback: %v", err)
	}
	if afterRB.Candidates[0].Status != "pending" {
		t.Fatalf("rollback failed: cand 1 status=%q want pending", afterRB.Candidates[0].Status)
	}

	// Invalid status and missing candidate checks on SetScanCandidateStatus.
	if err := st.SetScanCandidateStatus(ctx, sess.ID, c1.ID, "bogus"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("SetScanCandidateStatus bogus err=%v want ErrInvalid", err)
	}
	if err := st.SetScanCandidateStatus(ctx, sess.ID, "missing", "skipped"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SetScanCandidateStatus missing err=%v want ErrNotFound", err)
	}

	// Confirm c1 and skip c2 -> session transitions to completed.
	if err := st.ConfirmScanCandidatesBatch(ctx, sess.ID, []ScanCandidateConfirm{
		{CandidateID: c1.ID, ItemID: item.ID, Edited: ItemInput{Title: "Confirmed R129"}},
	}); err != nil {
		t.Fatalf("ConfirmScanCandidatesBatch valid: %v", err)
	}
	if err := st.SetScanCandidateStatus(ctx, sess.ID, c2.ID, "skipped"); err != nil {
		t.Fatalf("SetScanCandidateStatus skipped: %v", err)
	}
	done, err := st.GetScanSession(ctx, sess.ID)
	if err != nil || done.Status != "completed" {
		t.Fatalf("expected completed session, got status=%q err=%v", done.Status, err)
	}

	// Completed session rejects transition back to reviewing, allows same-status re-save.
	if _, err := st.SaveScanResults(ctx, sess.ID, "reviewing", "", nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("completed->reviewing err=%v want ErrConflict", err)
	}
	if _, err := st.SaveScanResults(ctx, sess.ID, "completed", "", nil); err != nil {
		t.Fatalf("completed->completed unexpected err: %v", err)
	}

	// DeleteScanSession returns stored image path, then ErrNotFound on repeat delete.
	imgPath, err := st.DeleteScanSession(ctx, sess.ID)
	if err != nil || imgPath != "shelf-r129.jpg" {
		t.Fatalf("DeleteScanSession = (%q, %v)", imgPath, err)
	}
	if _, err := st.DeleteScanSession(ctx, sess.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("repeat DeleteScanSession err=%v want ErrNotFound", err)
	}
}

func TestDBHardenR129_VolumeSortLocationTreeAndBackupEdges(t *testing.T) {
	t.Parallel()

	// parseVolumeSort edge cases.
	for _, skip := range []string{"", "HS 1", "Hors-série 2", "Spécial 3", "Intégrale 1", "Omnibus 2", "Coffret 1", "1-2", "1/2", strings.Repeat("9", 400)} {
		if got := parseVolumeSort(skip); got != nil {
			t.Errorf("parseVolumeSort(%q) = %v, want nil", skip, *got)
		}
	}
	if got := parseVolumeSort("Tome 2.5"); got == nil || *got != 2.5 {
		t.Fatalf("parseVolumeSort(Tome 2.5) = %v, want 2.5", got)
	}

	// buildLocationTree & collectSubtreeIDs handle cycles and orphan parents without looping.
	locs := []Location{
		{ID: "a", Name: "A", ParentID: "b", DirectCount: 1},
		{ID: "b", Name: "B", ParentID: "a", DirectCount: 2},
		{ID: "orphan", Name: "Orphan", ParentID: "missing-parent", DirectCount: 4},
	}
	built := buildLocationTree(locs)
	if len(built) != 3 {
		t.Fatalf("buildLocationTree len=%d want 3", len(built))
	}
	sub, ok := collectSubtreeIDs(locs, "a")
	if !ok || len(sub) != 2 {
		t.Fatalf("collectSubtreeIDs(cycle) = (%v, %v)", sub, ok)
	}
	if subMiss, okMiss := collectSubtreeIDs(locs, "none"); okMiss || subMiss != nil {
		t.Fatalf("collectSubtreeIDs(missing) = (%v, %v)", subMiss, okMiss)
	}

	// BackupTo & StripSettingFromSQLiteFile edges.
	ctx := context.Background()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "source.db")
	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	var nilStore *SQLiteStore
	if err := nilStore.BackupTo(ctx, filepath.Join(tmpDir, "out.db")); !errors.Is(err, ErrInvalid) {
		t.Fatalf("nil BackupTo err=%v want ErrInvalid", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := st.BackupTo(canceled, filepath.Join(tmpDir, "out.db")); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled BackupTo err=%v want Canceled", err)
	}
	if err := st.BackupTo(ctx, dbPath); !errors.Is(err, ErrInvalid) {
		t.Fatalf("active path BackupTo err=%v want ErrInvalid", err)
	}
	symPath := filepath.Join(tmpDir, "link.db")
	if err := os.Symlink(filepath.Join(tmpDir, "target.db"), symPath); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	if err := st.BackupTo(ctx, symPath); !errors.Is(err, ErrInvalid) {
		t.Fatalf("symlink BackupTo err=%v want ErrInvalid", err)
	}

	if err := st.SetSetting(ctx, "secret_k", "dummy-val-r129"); err != nil {
		t.Fatalf("SetSetting secret_k: %v", err)
	}
	if err := st.SetSetting(ctx, "keep_k", "keep-val-r129"); err != nil {
		t.Fatalf("SetSetting keep_k: %v", err)
	}
	backupPath := filepath.Join(tmpDir, "backup.db")
	if err := st.BackupTo(ctx, backupPath); err != nil {
		t.Fatalf("BackupTo first: %v", err)
	}
	// Overwrite existing regular file cleanly.
	if err := st.BackupTo(ctx, backupPath); err != nil {
		t.Fatalf("BackupTo overwrite: %v", err)
	}

	if err := StripSettingFromSQLiteFile(ctx, backupPath); err != nil {
		t.Fatalf("StripSettingFromSQLiteFile empty keys: %v", err)
	}
	if err := StripSettingFromSQLiteFile(canceled, backupPath, "secret_k"); !errors.Is(err, context.Canceled) {
		t.Fatalf("StripSettingFromSQLiteFile canceled err=%v want Canceled", err)
	}
	if err := StripSettingFromSQLiteFile(ctx, symPath, "secret_k"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("StripSettingFromSQLiteFile symlink err=%v want ErrInvalid", err)
	}
	if err := StripSettingFromSQLiteFile(ctx, backupPath, "secret_k"); err != nil {
		t.Fatalf("StripSettingFromSQLiteFile: %v", err)
	}
	bakSt, err := Open(ctx, backupPath)
	if err != nil {
		t.Fatalf("Open backup: %v", err)
	}
	defer func() { _ = bakSt.Close() }()
	if v, _ := bakSt.GetSetting(ctx, "secret_k"); v != "" {
		t.Fatalf("secret_k not stripped: %q", v)
	}
	if v, _ := bakSt.GetSetting(ctx, "keep_k"); v != "keep-val-r129" {
		t.Fatalf("keep_k lost: %q", v)
	}

	// Quota/daily cap fail-closed boundaries & retryOnSQLiteBusy zero timeout.
	if err := st.SetSetting(ctx, "corrupt_q", "not-a-number"); err != nil {
		t.Fatalf("SetSetting corrupt_q: %v", err)
	}
	if _, ok, err := st.IncrementQuotaIfUnderLimit(ctx, "corrupt_q", 5); err == nil || ok {
		t.Fatalf("expected corrupt quota to fail closed, got ok=%v err=%v", ok, err)
	}
	if _, ok, err := st.IncrementQuotaIfUnderLimit(ctx, "zero_q", 0); err != nil || ok {
		t.Fatalf("limit=0 quota should fail closed without err, got ok=%v err=%v", ok, err)
	}
	if ok, err := st.ReserveGlobalDailyCap(ctx, "zero_cap", "2027-01-02", 0); err != nil || ok {
		t.Fatalf("capLimit=0 daily cap should fail closed, got ok=%v err=%v", ok, err)
	}
	if _, err := st.db.ExecContext(ctx, `INSERT INTO global_counters(key, day, count) VALUES ('neg_cap', '2027-01-02', -1)`); err != nil {
		t.Fatalf("insert neg_cap: %v", err)
	}
	if ok, err := st.ReserveGlobalDailyCap(ctx, "neg_cap", "2027-01-02", 5); err == nil || ok {
		t.Fatalf("negative daily counter should fail closed, got ok=%v err=%v", ok, err)
	}

	busyErr := errors.New("SQLITE_BUSY: database is locked")
	calls := 0
	if err := retryOnSQLiteBusy(ctx, 0, func() error {
		calls++
		return busyErr
	}); !errors.Is(err, busyErr) || calls != 1 {
		t.Fatalf("retryOnSQLiteBusy(timeout=0) calls=%d err=%v", calls, err)
	}
	if err := retryOnSQLiteBusy(canceled, time.Second, func() error {
		t.Fatalf("should not invoke fn with canceled ctx")
		return nil
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("retryOnSQLiteBusy(canceled) err=%v want Canceled", err)
	}
}

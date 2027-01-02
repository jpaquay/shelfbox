package db

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDBHardenR121_QuotaAndDailyCapConcurrentRace(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "quota_r121.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Limit <= 0 fails closed.
	if val, allowed, err := st.IncrementQuotaIfUnderLimit(ctx, "q_r121_zero", 0); err != nil || allowed || val != 0 {
		t.Fatalf("IncrementQuotaIfUnderLimit(limit=0) = (%d, %v, %v), want (0, false, nil)", val, allowed, err)
	}
	if allowed, err := st.ReserveGlobalDailyCap(ctx, "cap_r121_zero", "2026-01-01", 0); err != nil || allowed {
		t.Fatalf("ReserveGlobalDailyCap(cap=0) = (%v, %v), want (false, nil)", allowed, err)
	}

	// Corrupt stored quota fails closed.
	if err := st.SetSetting(ctx, "q_r121_bad", "not-a-number"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	if val, allowed, err := st.IncrementQuotaIfUnderLimit(ctx, "q_r121_bad", 5); err == nil || allowed || val != 5 {
		t.Fatalf("IncrementQuotaIfUnderLimit(corrupt) = (%d, %v, %v), want (5, false, err)", val, allowed, err)
	}
	// Limit <= 0 clamps negative stored value to 0.
	if err := st.SetSetting(ctx, "q_r121_neg", "-4"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	if val, allowed, err := st.IncrementQuotaIfUnderLimit(ctx, "q_r121_neg", 0); err != nil || allowed || val != 0 {
		t.Fatalf("IncrementQuotaIfUnderLimit(neg, limit=0) = (%d, %v, %v), want (0, false, nil)", val, allowed, err)
	}

	// Negative daily counter fails closed for the active day, resets on a new day.
	if _, err := st.db.ExecContext(ctx,
		`INSERT INTO global_counters(key, day, count) VALUES (?, ?, ?)`,
		"cap_r121_neg", "2026-01-01", -2,
	); err != nil {
		t.Fatalf("seed negative counter: %v", err)
	}
	if allowed, err := st.ReserveGlobalDailyCap(ctx, "cap_r121_neg", "2026-01-01", 3); err == nil || allowed {
		t.Fatalf("ReserveGlobalDailyCap(negative same day) = (%v, %v), want (false, err)", allowed, err)
	}
	if allowed, err := st.ReserveGlobalDailyCap(ctx, "cap_r121_neg", "2026-01-02", 3); err != nil || !allowed {
		t.Fatalf("ReserveGlobalDailyCap(new day) = (%v, %v), want (true, nil)", allowed, err)
	}

	// Concurrent race: strictly limit requests allowed for both quota and daily cap.
	const (
		workers = 20
		limit   = 5
	)
	var quotaAllowed, capAllowed atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	wg.Add(workers * 2)

	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			<-start
			_, ok, err := st.IncrementQuotaIfUnderLimit(ctx, "q_r121_race", limit)
			if err != nil {
				t.Errorf("IncrementQuotaIfUnderLimit: %v", err)
				return
			}
			if ok {
				quotaAllowed.Add(1)
			}
		}()
		go func() {
			defer wg.Done()
			<-start
			ok, err := st.ReserveGlobalDailyCap(ctx, "cap_r121_race", "2026-01-03", limit)
			if err != nil {
				t.Errorf("ReserveGlobalDailyCap: %v", err)
				return
			}
			if ok {
				capAllowed.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()

	if got := quotaAllowed.Load(); got != limit {
		t.Fatalf("quotaAllowed = %d, want %d", got, limit)
	}
	if got := capAllowed.Load(); got != limit {
		t.Fatalf("capAllowed = %d, want %d", got, limit)
	}
	if raw, err := st.GetSetting(ctx, "q_r121_race"); err != nil || raw != "5" {
		t.Fatalf("final quota setting = %q, %v, want \"5\", nil", raw, err)
	}
}

func TestDBHardenR121_ScanSessionLifecycleAndBatchRollbackRace(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "scans_r121.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	sess, err := st.CreateScanSession(ctx, "scan-r121.jpg", "image/jpeg", 800, 600, "", "gemini-2.5-flash")
	if err != nil {
		t.Fatalf("CreateScanSession: %v", err)
	}

	// Reject malformed JSON and invalid statuses.
	if err := st.SetScanTriage(ctx, sess.ID, "{bad"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("SetScanTriage invalid JSON = %v, want ErrInvalid", err)
	}
	if err := st.SetScanProgress(ctx, sess.ID, "[bad"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("SetScanProgress invalid JSON = %v, want ErrInvalid", err)
	}
	if err := st.SetScanCandidateStatus(ctx, sess.ID, "missing", "bogus"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("SetScanCandidateStatus invalid = %v, want ErrInvalid", err)
	}
	if err := st.SetScanImagePath(ctx, "nonexistent-r121", "x.jpg"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SetScanImagePath missing = %v, want ErrNotFound", err)
	}

	// Populate two candidates via SaveScanResults.
	sess, err = st.SaveScanResults(ctx, sess.ID, "reviewing", "", []ScanCandidateInput{
		{Title: "Book One R121", Authors: "Author A", Confidence: "high"},
		{Title: "Book Two R121", Authors: "Author B", Confidence: "unknown"},
	})
	if err != nil {
		t.Fatalf("SaveScanResults: %v", err)
	}
	if len(sess.Candidates) != 2 {
		t.Fatalf("len(Candidates) = %d, want 2", len(sess.Candidates))
	}
	if sess.Candidates[1].Confidence != "medium" {
		t.Fatalf("fallback confidence = %q, want medium", sess.Candidates[1].Confidence)
	}

	item1, err := st.CreateItem(ctx, ItemInput{Title: "Book One R121", Authors: "Author A", ItemType: "book"})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}

	// Batch confirm with a missing second candidate must roll back the first candidate atomically.
	err = st.ConfirmScanCandidatesBatch(ctx, sess.ID, []ScanCandidateConfirm{
		{CandidateID: sess.Candidates[0].ID, ItemID: item1.ID, Edited: ItemInput{Title: "Book One R121"}},
		{CandidateID: "does-not-exist-r121", ItemID: item1.ID, Edited: ItemInput{Title: "Missing"}},
	})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("ConfirmScanCandidatesBatch rollback err = %v, want ErrNotFound", err)
	}
	cand0, err := st.GetScanCandidate(ctx, sess.ID, sess.Candidates[0].ID)
	if err != nil {
		t.Fatalf("GetScanCandidate: %v", err)
	}
	if cand0.Status != "pending" {
		t.Fatalf("cand0.Status after rollback = %q, want pending", cand0.Status)
	}

	// Confirm both concurrently via independent calls (skip one, confirm one) and verify session completes.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if err := st.ConfirmScanCandidate(ctx, sess.ID, sess.Candidates[0].ID, item1.ID, ItemInput{Title: "Book One R121"}); err != nil {
			t.Errorf("ConfirmScanCandidate: %v", err)
		}
	}()
	go func() {
		defer wg.Done()
		if err := st.SetScanCandidateStatus(ctx, sess.ID, sess.Candidates[1].ID, "skipped"); err != nil {
			t.Errorf("SetScanCandidateStatus: %v", err)
		}
	}()
	wg.Wait()

	after, err := st.GetScanSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetScanSession: %v", err)
	}
	if after.Status != "completed" {
		t.Fatalf("session status = %q, want completed", after.Status)
	}

	// Completed session refuses transition back to reviewing.
	if _, err := st.SaveScanResults(ctx, sess.ID, "reviewing", "", nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("SaveScanResults completed->reviewing = %v, want ErrConflict", err)
	}

	// Deleting returns image path and second delete returns ErrNotFound.
	imgPath, err := st.DeleteScanSession(ctx, sess.ID)
	if err != nil || imgPath != "scan-r121.jpg" {
		t.Fatalf("DeleteScanSession = (%q, %v), want (\"scan-r121.jpg\", nil)", imgPath, err)
	}
	if _, err := st.DeleteScanSession(ctx, sess.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second DeleteScanSession = %v, want ErrNotFound", err)
	}
}

func TestDBHardenR121_BackupAndStripSettingEdges(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "source_r121.db")
	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	if err := st.SetSetting(ctx, "remove_me_r121", "dummy-val-r121"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	if err := st.SetSetting(ctx, "keep_me_r121", "kept-r121"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}

	// Backup refuses active db path and symlink destinations.
	if err := st.BackupTo(ctx, dbPath); !errors.Is(err, ErrInvalid) {
		t.Fatalf("BackupTo(active) = %v, want ErrInvalid", err)
	}
	if err := st.BackupTo(ctx, dbPath+"-wal"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("BackupTo(wal) = %v, want ErrInvalid", err)
	}
	linkPath := filepath.Join(dir, "link_r121.db")
	if err := os.Symlink(filepath.Join(dir, "target_r121.db"), linkPath); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	if err := st.BackupTo(ctx, linkPath); !errors.Is(err, ErrInvalid) {
		t.Fatalf("BackupTo(symlink) = %v, want ErrInvalid", err)
	}

	backupPath := filepath.Join(dir, "backup_r121.db")
	if err := st.BackupTo(ctx, backupPath); err != nil {
		t.Fatalf("BackupTo: %v", err)
	}

	// StripSettingFromSQLiteFile with no keys is a no-op; with symlink fails closed.
	if err := StripSettingFromSQLiteFile(ctx, backupPath); err != nil {
		t.Fatalf("StripSettingFromSQLiteFile(empty keys): %v", err)
	}
	if err := StripSettingFromSQLiteFile(ctx, linkPath, "remove_me_r121"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("StripSettingFromSQLiteFile(symlink) = %v, want ErrInvalid", err)
	}
	if err := StripSettingFromSQLiteFile(ctx, backupPath, "remove_me_r121"); err != nil {
		t.Fatalf("StripSettingFromSQLiteFile: %v", err)
	}

	bst, err := Open(ctx, backupPath)
	if err != nil {
		t.Fatalf("Open backup: %v", err)
	}
	defer func() { _ = bst.Close() }()

	if v, err := bst.GetSetting(ctx, "remove_me_r121"); err != nil || v != "" {
		t.Fatalf("backup removed key = (%q, %v), want (\"\", nil)", v, err)
	}
	if v, err := bst.GetSetting(ctx, "keep_me_r121"); err != nil || v != "kept-r121" {
		t.Fatalf("backup kept key = (%q, %v), want (\"kept-r121\", nil)", v, err)
	}

	// Verify resolveSQLiteFilePathFromDSN handles memory URIs and file paths cleanly.
	if _, ok := resolveSQLiteFilePathFromDSN("file::memory:?cache=shared"); ok {
		t.Fatalf("expected file::memory: to resolve false")
	}
	if _, ok := resolveSQLiteFilePathFromDSN("file:///tmp/test_r121.db?mode=MEMORY"); ok {
		t.Fatalf("expected mode=MEMORY URI to resolve false")
	}
	if p, ok := resolveSQLiteFilePathFromDSN("file:rel_r121.db?cache=shared"); !ok || p != "rel_r121.db" {
		t.Fatalf("resolveSQLiteFilePathFromDSN(opaque) = (%q, %v), want (\"rel_r121.db\", true)", p, ok)
	}
}

func TestDBHardenR121_FirestoreSnapshotSingleflightAndInvalidationRace(t *testing.T) {
	t.Parallel()

	var fetchCalls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})

	fs := &FirestoreStore{
		maxCacheEntries: 2,
		snapshotLoader: func(ctx context.Context, uid string) (*fsUserSnapshot, error) {
			n := fetchCalls.Add(1)
			if n == 1 {
				close(started)
				<-release
			}
			return &fsUserSnapshot{
				fetchedAt: time.Now(),
				items: []fsItemDoc{
					{ID: fmt.Sprintf("item-%s-%d", uid, n), Title: "Snapshot Item R121"},
				},
			}, nil
		},
	}

	tenantCtx := WithUserID(context.Background(), "tenant-r121-sf")

	// Start two waiters: one stays active, one cancels while the fetch is in flight.
	waiterCtx, cancelWaiter := context.WithCancel(tenantCtx)
	var wg sync.WaitGroup
	wg.Add(2)

	var gotCancelErr error
	var firstSnap *fsUserSnapshot
	var firstErr error
	go func() {
		defer wg.Done()
		firstSnap, firstErr = fs.getUserSnapshot(tenantCtx)
	}()
	go func() {
		defer wg.Done()
		<-started
		cancelWaiter()
		_, gotCancelErr = fs.getUserSnapshot(waiterCtx)
	}()

	// Wait until the first fetch is in flight, then invalidate before releasing it.
	<-started
	fs.invalidateUser(tenantCtx)
	close(release)
	wg.Wait()

	if firstErr != nil || firstSnap == nil {
		t.Fatalf("first getUserSnapshot = (%v, %v), want snapshot, nil", firstSnap, firstErr)
	}
	if !errors.Is(gotCancelErr, context.Canceled) {
		t.Fatalf("canceled waiter err = %v, want context.Canceled", gotCancelErr)
	}

	// Because invalidateUser bumped cacheGen mid-flight, the stale snapshot must not be cached.
	secondSnap, err := fs.getUserSnapshot(tenantCtx)
	if err != nil || secondSnap == nil {
		t.Fatalf("second getUserSnapshot = (%v, %v), want fresh snapshot, nil", secondSnap, err)
	}
	if fetchCalls.Load() < 2 {
		t.Fatalf("fetchCalls = %d, want >= 2 after mid-flight invalidation", fetchCalls.Load())
	}

	// Concurrent cache eviction across multiple tenants never races or exceeds maxCacheEntries.
	const tenants = 12
	var evictWG sync.WaitGroup
	evictWG.Add(tenants)
	for i := 0; i < tenants; i++ {
		go func(id int) {
			defer evictWG.Done()
			tCtx := WithUserID(context.Background(), fmt.Sprintf("tenant-r121-evict-%d", id))
			if _, err := fs.getUserSnapshot(tCtx); err != nil {
				t.Errorf("tenant %d getUserSnapshot: %v", id, err)
			}
		}(i)
	}
	evictWG.Wait()

	fs.cacheMu.RLock()
	cacheLen := len(fs.cache)
	fs.cacheMu.RUnlock()
	if cacheLen > 2 {
		t.Fatalf("cacheLen = %d, want <= 2", cacheLen)
	}
}

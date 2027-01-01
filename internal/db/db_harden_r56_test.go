package db

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestBackupToNilContextR56(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	if err := st.SetSetting(ctx, "r56_marker", "ok"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}

	dest := filepath.Join(t.TempDir(), "backup-r56.db")
	//nolint:staticcheck // intentionally testing nil context guard
	if err := st.BackupTo(nil, dest); err != nil {
		t.Fatalf("BackupTo(nil, dest) err = %v, want nil", err)
	}

	reopened, err := Open(ctx, dest)
	if err != nil {
		t.Fatalf("Open backup: %v", err)
	}
	defer reopened.Close()
	got, err := reopened.GetSetting(ctx, "r56_marker")
	if err != nil || got != "ok" {
		t.Fatalf("reopened GetSetting = (%q, %v), want (ok, nil)", got, err)
	}
}

func TestMapBatchConfirmJobErrorR56(t *testing.T) {
	if err := mapBatchConfirmJobError(nil); err != nil {
		t.Fatalf("expected nil for nil error, got %v", err)
	}

	nfErr := mapBatchConfirmJobError(status.Error(codes.NotFound, "candidate missing"))
	if !errors.Is(nfErr, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for codes.NotFound, got %v", nfErr)
	}

	otherErr := mapBatchConfirmJobError(status.Error(codes.Unavailable, "backend busy"))
	if otherErr == nil || errors.Is(otherErr, ErrNotFound) {
		t.Fatalf("expected non-ErrNotFound error for codes.Unavailable, got %v", otherErr)
	}

	plainErr := mapBatchConfirmJobError(errors.New("generic failure"))
	if plainErr == nil || errors.Is(plainErr, ErrNotFound) {
		t.Fatalf("expected non-ErrNotFound error for plain error, got %v", plainErr)
	}
}

func TestQuotaAndDailyCapParsingR56(t *testing.T) {
	if v, err := parseQuotaSettingValue("q_empty", "  "); err != nil || v != 0 {
		t.Fatalf("empty quota parse = (%d, %v), want (0, nil)", v, err)
	}
	if v, err := parseQuotaSettingValue("q_ok", "7"); err != nil || v != 7 {
		t.Fatalf("valid quota parse = (%d, %v), want (7, nil)", v, err)
	}
	for _, raw := range []string{"-1", "abc", "1.5"} {
		if _, err := parseQuotaSettingValue("q_bad", raw); err == nil {
			t.Fatalf("expected error for corrupt quota value %q", raw)
		}
	}

	if v, err := parseDailyCapValue("cap", "2027-01-02", "2027-01-01", -99); err != nil || v != 0 {
		t.Fatalf("stale day daily cap = (%d, %v), want (0, nil)", v, err)
	}
	if _, err := parseDailyCapValue("cap", "2027-01-02", "2027-01-02", -1); err == nil {
		t.Fatal("expected error for negative active-day counter")
	}
	if v, err := parseDailyCapValue("cap", "2027-01-02", "2027-01-02", 4); err != nil || v != 4 {
		t.Fatalf("active day daily cap = (%d, %v), want (4, nil)", v, err)
	}
}

func TestSQLiteBulkImportCancelRollbackR56(t *testing.T) {
	st := openTestStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	rows := []ImportItemRow{
		{Line: 1, Input: ItemInput{Title: "Canceled Import R56"}},
	}
	if _, err := st.BulkImportItems(ctx, rows); err == nil {
		t.Fatal("expected error from BulkImportItems with canceled context")
	}
	items, total, err := st.ListItems(context.Background(), ItemFilter{})
	if err != nil {
		t.Fatalf("ListItems: %v", err)
	}
	if total != 0 || len(items) != 0 {
		t.Fatalf("expected 0 items after canceled import, got total=%d len=%d", total, len(items))
	}
}

func TestSQLiteConfirmBatchRollbackAndQuotaRaceR56(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	sess, err := st.CreateScanSession(ctx, "scan-r56.jpg", "image/jpeg", 800, 600, "", "gemini-4-helium")
	if err != nil {
		t.Fatalf("CreateScanSession: %v", err)
	}
	saved, err := st.SaveScanResults(ctx, sess.ID, "reviewing", "", []ScanCandidateInput{
		{Title: "Vol 1", Position: 1},
		{Title: "Vol 2", Position: 2},
	})
	if err != nil {
		t.Fatalf("SaveScanResults: %v", err)
	}
	it1, err := st.CreateItem(ctx, ItemInput{Title: "Vol 1"})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}

	// Missing second candidate must return ErrNotFound and roll back first candidate confirmation.
	err = st.ConfirmScanCandidatesBatch(ctx, sess.ID, []ScanCandidateConfirm{
		{CandidateID: saved.Candidates[0].ID, ItemID: it1.ID, Edited: ItemInput{Title: "Vol 1"}},
		{CandidateID: "missing-cand-r56", ItemID: "missing-item-r56", Edited: ItemInput{Title: "Vol 2"}},
	})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("ConfirmScanCandidatesBatch err = %v, want ErrNotFound", err)
	}

	afterRollback, err := st.GetScanSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetScanSession: %v", err)
	}
	if afterRollback.PendingCount != 2 || afterRollback.ConfirmedCount != 0 || afterRollback.Status != "reviewing" {
		t.Fatalf("expected full rollback, got pending=%d confirmed=%d status=%s",
			afterRollback.PendingCount, afterRollback.ConfirmedCount, afterRollback.Status)
	}

	// Concurrent quota + daily cap reservations under -race must enforce exact caps.
	const workers = 16
	const quotaCap = 5
	const dailyCap = 4
	var quotaAllowed, dailyAllowed atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			if _, ok, qErr := st.IncrementQuotaIfUnderLimit(ctx, "r56_quota", quotaCap); qErr != nil {
				t.Errorf("worker %d IncrementQuotaIfUnderLimit: %v", idx, qErr)
			} else if ok {
				quotaAllowed.Add(1)
			}
			if ok, dErr := st.ReserveGlobalDailyCap(ctx, "r56_daily", "2027-01-01", dailyCap); dErr != nil {
				t.Errorf("worker %d ReserveGlobalDailyCap: %v", idx, dErr)
			} else if ok {
				dailyAllowed.Add(1)
			}
			if idx%4 == 0 {
				if _, err := st.ListScanSessions(ctx, 10); err != nil {
					t.Errorf("worker %d ListScanSessions: %v", idx, err)
				}
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if quotaAllowed.Load() != quotaCap {
		t.Fatalf("quotaAllowed = %d, want %d", quotaAllowed.Load(), quotaCap)
	}
	if dailyAllowed.Load() != dailyCap {
		t.Fatalf("dailyAllowed = %d, want %d", dailyAllowed.Load(), dailyCap)
	}

	// Corrupt stored daily counter must fail closed.
	if _, err := st.db.ExecContext(ctx,
		"INSERT INTO global_counters(key, day, count) VALUES (?, ?, ?) ON CONFLICT(key) DO UPDATE SET day=excluded.day, count=excluded.count",
		"r56_daily_bad", "2027-01-01", -3,
	); err != nil {
		t.Fatalf("seed corrupt daily counter: %v", err)
	}
	if ok, err := st.ReserveGlobalDailyCap(ctx, "r56_daily_bad", "2027-01-01", 5); err == nil || ok {
		t.Fatalf("expected corrupt daily counter error, got ok=%v err=%v", ok, err)
	} else if fmt.Sprint(err) == "" {
		t.Fatalf("unexpected empty error")
	}
}

package db

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestDBHardenR66_OpenBackupStripCanceledContextNoSideEffects(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	tmp := t.TempDir()
	dbDir := filepath.Join(tmp, "should-not-exist-r66")
	dbPath := filepath.Join(dbDir, "store.db")

	if _, err := Open(canceled, dbPath); !errors.Is(err, context.Canceled) {
		t.Fatalf("Open(canceled) err = %v, want context.Canceled", err)
	}
	if _, err := os.Stat(dbDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Open(canceled) created directory %s: err=%v", dbDir, err)
	}

	// Open normally and verify canceled BackupTo / StripSettingFromSQLiteFile fail cleanly.
	ctx := context.Background()
	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	if err := st.SetSetting(ctx, "secret_r66", "dummy-secret-value-r66"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}

	dest := filepath.Join(tmp, "canceled-backup.db")
	if err := st.BackupTo(canceled, dest); !errors.Is(err, context.Canceled) {
		t.Fatalf("BackupTo(canceled) err = %v, want context.Canceled", err)
	}
	if _, err := os.Stat(dest); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("BackupTo(canceled) created file %s: err=%v", dest, err)
	}

	validBackup := filepath.Join(tmp, "valid-backup.db")
	if err := st.BackupTo(ctx, validBackup); err != nil {
		t.Fatalf("BackupTo: %v", err)
	}
	if err := StripSettingFromSQLiteFile(canceled, validBackup, "secret_r66"); !errors.Is(err, context.Canceled) {
		t.Fatalf("StripSettingFromSQLiteFile(canceled) err = %v, want context.Canceled", err)
	}

	reopened, err := Open(ctx, validBackup)
	if err != nil {
		t.Fatalf("Open validBackup: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	got, err := reopened.GetSetting(ctx, "secret_r66")
	if err != nil || got != "dummy-secret-value-r66" {
		t.Fatalf("expected canceled strip to leave setting intact, got (%q, %v)", got, err)
	}
}

func TestDBHardenR66_BackupToRefusesActiveDatabaseAndSidecars(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "live-r66.db")

	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	if _, err := st.CreateItem(ctx, ItemInput{Title: "Item R66"}); err != nil {
		t.Fatalf("CreateItem: %v", err)
	}

	for _, target := range []string{dbPath, dbPath + "-wal", dbPath + "-shm", dbPath + "-journal"} {
		if err := st.BackupTo(ctx, target); !errors.Is(err, ErrInvalid) {
			t.Errorf("BackupTo(%q) err = %v, want ErrInvalid", target, err)
		}
	}

	// Hardlink alias pointing to the active database inode must also be refused.
	alias := filepath.Join(tmp, "live-alias-r66.db")
	if err := os.Link(dbPath, alias); err != nil {
		t.Fatalf("Link: %v", err)
	}
	if err := st.BackupTo(ctx, alias); !errors.Is(err, ErrInvalid) {
		t.Fatalf("BackupTo(hardlink alias) err = %v, want ErrInvalid", err)
	}

	// Active database must remain intact and readable.
	items, total, err := st.ListItems(ctx, ItemFilter{Limit: 10})
	if err != nil || total != 1 || len(items) != 1 {
		t.Fatalf("active DB disrupted: items=%d total=%d err=%v", len(items), total, err)
	}
}

func TestDBHardenR66_StripSettingAtomicTransaction(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "strip-r66.db")
	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := st.SetSetting(ctx, "k1_r66", "dummy-v1"); err != nil {
		t.Fatalf("SetSetting k1: %v", err)
	}
	if err := st.SetSetting(ctx, "k2_r66", "dummy-v2"); err != nil {
		t.Fatalf("SetSetting k2: %v", err)
	}
	if err := st.SetSetting(ctx, "keep_r66", "keep-value"); err != nil {
		t.Fatalf("SetSetting keep: %v", err)
	}

	backupPath := filepath.Join(tmp, "strip-backup-r66.db")
	if err := st.BackupTo(ctx, backupPath); err != nil {
		t.Fatalf("BackupTo: %v", err)
	}
	_ = st.Close()

	if err := StripSettingFromSQLiteFile(ctx, backupPath, "k1_r66", "k2_r66"); err != nil {
		t.Fatalf("StripSettingFromSQLiteFile: %v", err)
	}
	reopened, err := Open(ctx, backupPath)
	if err != nil {
		t.Fatalf("Open backup: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	for _, k := range []string{"k1_r66", "k2_r66"} {
		v, err := reopened.GetSetting(ctx, k)
		if err != nil || v != "" {
			t.Fatalf("expected %s stripped, got (%q, %v)", k, v, err)
		}
	}
	if keep, err := reopened.GetSetting(ctx, "keep_r66"); err != nil || keep != "keep-value" {
		t.Fatalf("expected keep_r66 preserved, got (%q, %v)", keep, err)
	}
}

func TestDBHardenR66_SQLiteReadOnlyPoolAndSeriesPublisherRace(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "ro-r66.db")

	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	if st.readDB == st.db {
		t.Fatal("expected file-backed SQLiteStore to open separate read-only pool")
	}
	if _, err := st.readDB.ExecContext(ctx, `INSERT INTO settings(key, value) VALUES ('should_fail', '1')`); err == nil {
		t.Fatal("expected write on readDB pool to fail with readonly/query_only error")
	}

	// Verify concurrent item creation/update populating series publisher stays race-free.
	var wg sync.WaitGroup
	errCh := make(chan error, 16)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			pub := ""
			if id%2 == 0 {
				pub = "Publisher R66"
			}
			_, err := st.CreateItem(ctx, ItemInput{
				Title:      fmt.Sprintf("Volume %d", id+1),
				SeriesName: "Series R66",
				Publisher:  pub,
			})
			if err != nil {
				errCh <- err
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Errorf("concurrent CreateItem error: %v", err)
	}

	seriesList, err := st.ListSeries(ctx)
	if err != nil || len(seriesList) != 1 {
		t.Fatalf("ListSeries = (%d, %v), want 1 series", len(seriesList), err)
	}
	if seriesList[0].Publisher != "Publisher R66" {
		t.Fatalf("expected series publisher populated, got %q", seriesList[0].Publisher)
	}
}

func TestDBHardenR66_FirestoreTenantUIDRejectsUnicodeControlsAndWhitespace(t *testing.T) {
	badUIDs := []string{
		"tenant\u0085r66",
		"\u0085tenant-r66",
		"tenant\u009b[31m",
		"tenant\u0080r66",
		"tenant\u00a0r66",
		"tenant\u2003r66",
		"tenant\u3000r66",
		"tenant\vr66",
		"tenant\fr66",
	}
	for _, uid := range badUIDs {
		if isValidTenantUID(uid) {
			t.Errorf("isValidTenantUID(%q) = true, want false", uid)
		}
		fs := &FirestoreStore{cache: make(map[string]*fsUserSnapshot)}
		if _, err := fs.userDoc(WithUserID(context.Background(), uid)); !errors.Is(err, ErrInvalid) {
			t.Errorf("userDoc(%q) err = %v, want ErrInvalid", uid, err)
		}
	}
}

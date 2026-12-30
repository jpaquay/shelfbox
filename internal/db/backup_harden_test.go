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
)

func TestBackupAndStripPathSanitization(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	tmp := t.TempDir()

	// Nil SQLiteStore fails closed.
	var nilStore *SQLiteStore
	if err := nilStore.BackupTo(ctx, filepath.Join(tmp, "nil.db")); !errors.Is(err, ErrInvalid) {
		t.Fatalf("nil BackupTo expected ErrInvalid, got %v", err)
	}

	invalidPaths := []string{
		"",
		"   ",
		".",
		"..",
		"/",
		`\`,
		filepath.Join(tmp, "dir") + "/",
		filepath.Join(tmp, "dir") + `\`,
		"../escape.db",
		filepath.Join(tmp, "sub") + "/../escape.db",
		tmp + "/foo/../../etc/passwd",
		`a\..\b.db`,
		"bad\x00.db",
		"bad\n.db",
		"bad\r.db",
		"bad\t.db",
		"bad\x7f.db",
		"bad\xff\xfe.db",
		strings.Repeat("a", maxSQLitePathLen+1) + ".db",
	}
	for _, p := range invalidPaths {
		if err := st.BackupTo(ctx, p); !errors.Is(err, ErrInvalid) {
			t.Errorf("BackupTo(%q) expected ErrInvalid, got %v", p, err)
		}
		if err := StripSettingFromSQLiteFile(ctx, p, "gemini_api_key"); !errors.Is(err, ErrInvalid) {
			t.Errorf("StripSettingFromSQLiteFile(%q) expected ErrInvalid, got %v", p, err)
		}
	}

	// Symlink destination rejected on both BackupTo and StripSettingFromSQLiteFile without modifying target.
	targetPath := filepath.Join(tmp, "target.txt")
	targetContent := []byte("do-not-overwrite")
	if err := os.WriteFile(targetPath, targetContent, 0o600); err != nil {
		t.Fatalf("WriteFile target: %v", err)
	}
	linkPath := filepath.Join(tmp, "backup-link.db")
	if err := os.Symlink(targetPath, linkPath); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	if err := st.BackupTo(ctx, linkPath); !errors.Is(err, ErrInvalid) {
		t.Fatalf("BackupTo symlink expected ErrInvalid, got %v", err)
	}
	if err := StripSettingFromSQLiteFile(ctx, linkPath, "gemini_api_key"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("StripSettingFromSQLiteFile symlink expected ErrInvalid, got %v", err)
	}
	gotTarget, err := os.ReadFile(targetPath)
	if err != nil || string(gotTarget) != string(targetContent) {
		t.Fatalf("symlink target was modified: %q err=%v", string(gotTarget), err)
	}

	// Directory rejected on both BackupTo and StripSettingFromSQLiteFile.
	dirPath := filepath.Join(tmp, "existing-dir")
	if err := os.MkdirAll(dirPath, 0o750); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := st.BackupTo(ctx, dirPath); !errors.Is(err, ErrInvalid) {
		t.Fatalf("BackupTo dir expected ErrInvalid, got %v", err)
	}
	if err := StripSettingFromSQLiteFile(ctx, dirPath, "gemini_api_key"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("StripSettingFromSQLiteFile dir expected ErrInvalid, got %v", err)
	}

	// Successful backup uses mode 0600 and leaves no temp files.
	dest := filepath.Join(tmp, "ok.db")
	if err := st.BackupTo(ctx, dest); err != nil {
		t.Fatalf("BackupTo ok: %v", err)
	}
	fi, err := os.Stat(dest)
	if err != nil {
		t.Fatalf("Stat dest: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("backup mode = %o, want 0600", fi.Mode().Perm())
	}
	entries, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatalf("ReadDir tmp: %v", err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Fatalf("unexpected leftover backup temp file: %s", e.Name())
		}
	}
}

func TestBackupToConcurrentSameDestAndDistinctDestsRace(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	tmp := t.TempDir()

	if err := st.SetSetting(ctx, "gemini_api_key", "AIzaFakeBackupRaceKey123456789012345"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	if _, err := st.CreateItem(ctx, ItemInput{Title: "Seed Book"}); err != nil {
		t.Fatalf("CreateItem seed: %v", err)
	}

	sharedDest := filepath.Join(tmp, "shared-backup.db")
	const workers = 6
	var wg sync.WaitGroup
	errCh := make(chan error, workers*3)

	// Concurrent writer mutating the live DB while snapshots run.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			if _, err := st.CreateItem(ctx, ItemInput{Title: fmt.Sprintf("Book %d", i)}); err != nil {
				errCh <- fmt.Errorf("CreateItem(%d): %w", i, err)
				return
			}
		}
	}()

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			// Concurrent backups to the exact same destination via atomic rename.
			if err := st.BackupTo(ctx, sharedDest); err != nil {
				errCh <- fmt.Errorf("shared BackupTo(%d): %w", id, err)
				return
			}
			// Concurrent backups to distinct destinations.
			ownDest := filepath.Join(tmp, fmt.Sprintf("own-%d.db", id))
			if err := st.BackupTo(ctx, ownDest); err != nil {
				errCh <- fmt.Errorf("own BackupTo(%d): %w", id, err)
				return
			}
			if err := StripSettingFromSQLiteFile(ctx, ownDest, "gemini_api_key"); err != nil {
				errCh <- fmt.Errorf("StripSetting(%d): %w", id, err)
				return
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}

	// Verify the final shared backup is a valid SQLite database with mode 0600 and no temp leftovers.
	fi, err := os.Stat(sharedDest)
	if err != nil {
		t.Fatalf("Stat sharedDest: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("shared backup mode = %o, want 0600", fi.Mode().Perm())
	}
	if err := StripSettingFromSQLiteFile(ctx, sharedDest, "gemini_api_key"); err != nil {
		t.Fatalf("StripSetting sharedDest: %v", err)
	}
	reopened, err := Open(ctx, sharedDest)
	if err != nil {
		t.Fatalf("Open sharedDest: %v", err)
	}
	defer reopened.Close()
	if val, err := reopened.GetSetting(ctx, "gemini_api_key"); err != nil || val != "" {
		t.Fatalf("expected stripped gemini_api_key, got %q err=%v", val, err)
	}
	entries, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatalf("ReadDir tmp: %v", err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Fatalf("unexpected leftover temp file: %s", e.Name())
		}
	}
}

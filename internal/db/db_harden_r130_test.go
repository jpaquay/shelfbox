package db

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestDBHardenR130_DSNAndPathTraversalValidation(t *testing.T) {
	t.Parallel()

	// validateSQLiteFilePath rejections and normalization.
	badPaths := []string{
		"",
		"   \t  ",
		"/tmp/dir/",
		`tmp\dir\`,
		"../escape.db",
		"a/b/../escape.db",
		`a\..\escape.db`,
		".",
		"..",
		"/",
		"bad\x00.db",
		"bad\n.db",
		"bad\x7f.db",
		"bad" + string([]byte{0xff}) + ".db",
		strings.Repeat("a", maxSQLitePathLen+1),
	}
	for _, p := range badPaths {
		if _, err := validateSQLiteFilePath(p); !errors.Is(err, ErrInvalid) {
			t.Fatalf("validateSQLiteFilePath(%q) err = %v, want ErrInvalid", p, err)
		}
	}
	if got, err := validateSQLiteFilePath("  /tmp//shelfbox//r130.db  "); err != nil || got != filepath.Clean("/tmp/shelfbox/r130.db") {
		t.Fatalf("validateSQLiteFilePath valid = (%q, %v)", got, err)
	}

	// resolveSQLiteFilePathFromDSN matrix.
	dsnCases := []struct {
		dsn    string
		wantP  string
		wantOK bool
	}{
		{"", "", false},
		{":memory:", "", false},
		{"file::memory:?cache=shared", "", false},
		{"file:r130.db?mode=MEMORY", "", false},
		{"file:r130.db?mode=memory&cache=shared", "", false},
		{"file:", "", false},
		{"file://host%zz/r130.db", "", false},
		{"file:/tmp/r130.db?mode=rw", "/tmp/r130.db", true},
		{"file:rel_r130.db", "rel_r130.db", true},
		{"/tmp/plain_r130.db", "/tmp/plain_r130.db", true},
	}
	for _, tc := range dsnCases {
		gotP, gotOK := resolveSQLiteFilePathFromDSN(tc.dsn)
		if gotP != tc.wantP || gotOK != tc.wantOK {
			t.Fatalf("resolveSQLiteFilePathFromDSN(%q) = (%q, %v), want (%q, %v)", tc.dsn, gotP, gotOK, tc.wantP, tc.wantOK)
		}
	}

	// isActiveSQLitePath covers sidecars, file: DSN, and parent symlinks.
	tmpDir := t.TempDir()
	realDir := filepath.Join(tmpDir, "real")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	symDir := filepath.Join(tmpDir, "link")
	if err := os.Symlink(realDir, symDir); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	activeDB := filepath.Join(realDir, "active.db")
	for _, target := range []string{
		activeDB,
		activeDB + "-wal",
		activeDB + "-shm",
		activeDB + "-journal",
		filepath.Join(symDir, "active.db"),
	} {
		if !isActiveSQLitePath(activeDB, target) {
			t.Fatalf("expected %q to match activeDB %q", target, activeDB)
		}
		if !isActiveSQLitePath("file:"+activeDB+"?cache=shared", target) {
			t.Fatalf("expected %q to match file: DSN for %q", target, activeDB)
		}
	}
	if isActiveSQLitePath(":memory:", activeDB) {
		t.Fatal("expected :memory: not to match file path")
	}
	if isActiveSQLitePath(activeDB, filepath.Join(realDir, "other.db")) {
		t.Fatal("expected distinct file not to match activeDB")
	}

	// Open with URI meta-characters (?, #, %) succeeds without breaking read pool.
	metaPath := filepath.Join(tmpDir, "r130_meta_%20#1?x.db")
	st, err := Open(context.Background(), metaPath)
	if err != nil {
		t.Fatalf("Open meta path: %v", err)
	}
	if err := st.Ping(context.Background()); err != nil {
		_ = st.Close()
		t.Fatalf("Ping meta path: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close meta path: %v", err)
	}

	// Open with canceled context fails immediately without creating parent dir.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	neverDir := filepath.Join(tmpDir, "should-not-exist")
	if _, err := Open(canceledCtx, filepath.Join(neverDir, "db.sqlite")); !errors.Is(err, context.Canceled) {
		t.Fatalf("Open canceled ctx err = %v, want context.Canceled", err)
	}
	if _, err := os.Stat(neverDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected canceled Open not to create %q", neverDir)
	}

	// CoverURLForItem traversal, escaping, and UTF-8 rune boundary truncation.
	if got := CoverURLForItem("", "shared:abcdef123456.jpg"); got != "" {
		t.Fatalf("empty itemID = %q", got)
	}
	if got := CoverURLForItem("id/1", ""); got != "" {
		t.Fatalf("empty coverPath = %q", got)
	}
	if got := CoverURLForItem("id/1", "shared:../.."); got != "/api/items/id%2F1/cover" {
		t.Fatalf("traversal coverPath = %q", got)
	}
	if got := CoverURLForItem("id1", `shared:a\b\..\..`); got != "/api/items/id1/cover" {
		t.Fatalf("backslash traversal coverPath = %q", got)
	}
	if got := CoverURLForItem("id1", "shared:short.jpg"); got != "/api/items/id1/cover?v=short" {
		t.Fatalf("short shared cover = %q", got)
	}
	if got := CoverURLForItem("id1", "shared:0123456789abcdef.jpg"); got != "/api/items/id1/cover?v=0123456789ab" {
		t.Fatalf("long shared cover = %q", got)
	}
	utf8Cover := CoverURLForItem("id1", "shared:1234567890éé.jpg")
	if utf8Cover != "/api/items/id1/cover?v=1234567890%C3%A9" {
		t.Fatalf("utf8 rune boundary cover = %q", utf8Cover)
	}
}

func TestDBHardenR130_ImportHostCoverAndBackupGuards(t *testing.T) {
	t.Parallel()

	// isCleanImportHost validation.
	for _, tc := range []struct {
		host string
		port string
		want bool
	}{
		{"covers.example.test", "", true},
		{"covers.example.test", "443", true},
		{"[::1]", "8080", true},
		{`covers\example.test`, "", false},
		{"covers%2eexample.test", "", false},
		{"covers.example.test:", "", false},
		{"covers\x07.example.test", "", false},
		{"covers example.test", "", false},
		{"covers.example.test", "0", false},
		{"covers.example.test", "65536", false},
		{"covers.example.test", "00443", false},
		{"covers.example.test", "+80", false},
		{"covers.example.test", "-1", false},
		{"covers.example.test", "abc", false},
	} {
		if got := isCleanImportHost(tc.host, tc.port); got != tc.want {
			t.Fatalf("isCleanImportHost(%q, %q) = %v, want %v", tc.host, tc.port, got, tc.want)
		}
	}

	// validateImportCoverURL validation.
	for _, bad := range []string{
		"https://covers.example.test/" + strings.Repeat("a", 2048),
		"https://covers.example.test/" + string([]byte{0xff}),
		"https://covers.example.test/a\x00.jpg",
		"ftp://covers.example.test/a.jpg",
		"javascript:alert(1)",
		"file:///etc/passwd",
		"https://user:pass@covers.example.test/a.jpg",
		"https:covers.example.test/a.jpg",
		"https:///a.jpg",
		"https://covers.example.test:/a.jpg",
		"https://covers%2eexample.test/a.jpg",
		`https://covers\example.test/a.jpg`,
	} {
		if _, err := validateImportCoverURL(bad); err == nil {
			t.Fatalf("validateImportCoverURL(%q) unexpectedly succeeded", bad)
		}
	}
	for _, good := range []string{
		"",
		"https://covers.example.test/cover.jpg",
		"http://[::1]:8080/cover.png",
	} {
		if _, err := validateImportCoverURL(good); err != nil {
			t.Fatalf("validateImportCoverURL(%q) unexpected error: %v", good, err)
		}
	}

	// BackupTo and StripSettingFromSQLiteFile guards.
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "source.db")
	st, err := Open(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	if err := st.SetSetting(context.Background(), "dummy_secret_key", "dummy_secret_val"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}

	var nilStore *SQLiteStore
	if err := nilStore.BackupTo(context.Background(), filepath.Join(tmpDir, "x.db")); !errors.Is(err, ErrInvalid) {
		t.Fatalf("nilStore BackupTo err = %v, want ErrInvalid", err)
	}
	if err := st.BackupTo(context.Background(), dbPath); !errors.Is(err, ErrInvalid) {
		t.Fatalf("BackupTo active DB err = %v, want ErrInvalid", err)
	}
	if err := st.BackupTo(context.Background(), tmpDir+"/../escape.db"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("BackupTo traversal err = %v, want ErrInvalid", err)
	}
	symTarget := filepath.Join(tmpDir, "sym.db")
	targetFile := filepath.Join(tmpDir, "target.db")
	if err := os.WriteFile(targetFile, nil, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := os.Symlink(targetFile, symTarget); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	if err := st.BackupTo(context.Background(), symTarget); !errors.Is(err, ErrInvalid) {
		t.Fatalf("BackupTo symlink err = %v, want ErrInvalid", err)
	}
	if err := st.BackupTo(context.Background(), tmpDir); !errors.Is(err, ErrInvalid) {
		t.Fatalf("BackupTo dir err = %v, want ErrInvalid", err)
	}

	// Clean backup sets 0600 mode and StripSettingFromSQLiteFile removes secret cleanly.
	backupPath := filepath.Join(tmpDir, "backup.db")
	if err := st.BackupTo(context.Background(), backupPath); err != nil {
		t.Fatalf("BackupTo: %v", err)
	}
	info, err := os.Stat(backupPath)
	if err != nil {
		t.Fatalf("Stat backup: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("backup mode = %o, want 0600", info.Mode().Perm())
	}
	// Zero keys is a no-op even on non-existent path.
	if err := StripSettingFromSQLiteFile(context.Background(), filepath.Join(tmpDir, "nope.db")); err != nil {
		t.Fatalf("StripSettingFromSQLiteFile no keys: %v", err)
	}
	if err := StripSettingFromSQLiteFile(context.Background(), symTarget, "k"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("StripSettingFromSQLiteFile symlink err = %v, want ErrInvalid", err)
	}
	if err := StripSettingFromSQLiteFile(context.Background(), backupPath, "dummy_secret_key"); err != nil {
		t.Fatalf("StripSettingFromSQLiteFile: %v", err)
	}
	bStore, err := Open(context.Background(), backupPath)
	if err != nil {
		t.Fatalf("Open backup: %v", err)
	}
	defer func() { _ = bStore.Close() }()
	if val, err := bStore.GetSetting(context.Background(), "dummy_secret_key"); err != nil || val != "" {
		t.Fatalf("expected stripped secret, got (%q, %v)", val, err)
	}
}

func TestDBHardenR130_ConcurrentDSNBackupAndCoverRace(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	st, err := Open(context.Background(), filepath.Join(tmpDir, "race_r130.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	const workers = 8
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			ctx := WithUserID(context.Background(), "tenant-r130")
			if UserIDFromContext(ctx) != "tenant-r130" {
				t.Errorf("worker %d bad tenant ctx", id)
			}
			key := "k_r130_" + string(rune('a'+id))
			if err := st.SetSetting(ctx, key, "val"); err != nil {
				t.Errorf("worker %d SetSetting: %v", id, err)
			}
			if got, err := st.GetSetting(ctx, key); err != nil || got != "val" {
				t.Errorf("worker %d GetSetting = (%q, %v)", id, got, err)
			}
			if _, ok := resolveSQLiteFilePathFromDSN("file:/tmp/a.db?mode=rw"); !ok {
				t.Errorf("worker %d resolveSQLiteFilePathFromDSN failed", id)
			}
			if _, err := validateSQLiteFilePath("/tmp/ok.db"); err != nil {
				t.Errorf("worker %d validateSQLiteFilePath: %v", id, err)
			}
			if isActiveSQLitePath(":memory:", "/tmp/ok.db") {
				t.Errorf("worker %d unexpected active match", id)
			}
			if CoverURLForItem("i1", "shared:0123456789abcdef.jpg") != "/api/items/i1/cover?v=0123456789ab" {
				t.Errorf("worker %d bad cover URL", id)
			}
			if _, err := validateImportCoverURL("https://covers.example.test/x.jpg"); err != nil {
				t.Errorf("worker %d validateImportCoverURL: %v", id, err)
			}
			if !isCleanImportHost("covers.example.test", "443") {
				t.Errorf("worker %d isCleanImportHost failed", id)
			}
			dest := filepath.Join(tmpDir, "b_"+string(rune('a'+id))+".db")
			if err := st.BackupTo(ctx, dest); err != nil {
				t.Errorf("worker %d BackupTo: %v", id, err)
			}
		}(i)
	}
	wg.Wait()
}

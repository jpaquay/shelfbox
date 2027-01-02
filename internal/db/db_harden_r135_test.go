package db

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestDBHardenR135_SQLitePathAndDSNInvariants(t *testing.T) {
	badPaths := []string{
		"",
		"   ",
		strings.Repeat("a", maxSQLitePathLen+1),
		"bad\xffname.db",
		"bad\x00name.db",
		"bad\x7fname.db",
		"dir/",
		`dir\`,
		"../escape.db",
		`dir\..\escape.db`,
		"a/b/../../c.db",
		".",
		"..",
		"/",
	}
	for _, p := range badPaths {
		if _, err := validateSQLiteFilePath(p); err == nil {
			t.Fatalf("validateSQLiteFilePath(%q) unexpectedly succeeded", p)
		}
	}
	cleaned, err := validateSQLiteFilePath("  ./tmp/shelfbox.db  ")
	if err != nil || cleaned != filepath.Clean("./tmp/shelfbox.db") {
		t.Fatalf("validateSQLiteFilePath valid: cleaned=%q err=%v", cleaned, err)
	}

	dsnCases := []struct {
		dsn    string
		want   string
		wantOK bool
	}{
		{"", "", false},
		{":memory:", "", false},
		{"file::memory:?cache=shared", "", false},
		{"file:memdb?mode=MEMORY", "", false},
		{"file:/tmp/example.db?mode=rwc", "/tmp/example.db", true},
		{"file:relative.db?cache=shared", "relative.db", true},
		{"/tmp/example.db", "/tmp/example.db", true},
		{"file://host%zz/a.db", "", false},
	}
	for _, tc := range dsnCases {
		got, ok := resolveSQLiteFilePathFromDSN(tc.dsn)
		if got != tc.want || ok != tc.wantOK {
			t.Fatalf("resolveSQLiteFilePathFromDSN(%q) = (%q, %v), want (%q, %v)", tc.dsn, got, ok, tc.want, tc.wantOK)
		}
	}

	dir := t.TempDir()
	dbFile := filepath.Join(dir, "active.db")
	if err := os.WriteFile(dbFile, []byte("x"), 0o600); err != nil {
		t.Fatalf("write active db placeholder: %v", err)
	}
	aliasDir := filepath.Join(t.TempDir(), "aliasdir")
	if err := os.Symlink(dir, aliasDir); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}
	aliasPath := filepath.Join(aliasDir, "active.db")
	for _, side := range []string{dbFile, dbFile + "-wal", dbFile + "-shm", dbFile + "-journal", aliasPath} {
		if !isActiveSQLitePath(dbFile, side) {
			t.Fatalf("expected %q to be detected as active sqlite path", side)
		}
	}
	if isActiveSQLitePath(dbFile, filepath.Join(dir, "other.db")) {
		t.Fatal("distinct backup path falsely flagged as active")
	}
	if isActiveSQLitePath(":memory:", filepath.Join(dir, "other.db")) {
		t.Fatal("memory DSN must not match file path")
	}
	if isActiveSQLitePath("file::memory:?cache=shared", filepath.Join(dir, "other.db")) {
		t.Fatal("file::memory: DSN must not match file path")
	}
}

func TestDBHardenR135_OpenSpecialDSNAndBackupStripGuards(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	// File path containing URI meta-character must skip ro URI construction safely.
	metaPath := filepath.Join(dir, "shelf#1.db")
	metaStore, err := Open(ctx, metaPath)
	if err != nil {
		t.Fatalf("Open meta path: %v", err)
	}
	if metaStore.readDB != metaStore.db {
		_ = metaStore.Close()
		t.Fatal("expected readDB to fall back to primary db when path contains URI meta-character")
	}
	if err := metaStore.SetSetting(ctx, "api_key_placeholder", "dummy-val-r135"); err != nil {
		_ = metaStore.Close()
		t.Fatalf("SetSetting: %v", err)
	}
	if err := metaStore.SetSetting(ctx, "keep_key", "keep-val"); err != nil {
		_ = metaStore.Close()
		t.Fatalf("SetSetting keep: %v", err)
	}

	// Backup guards: traversal, active DB, active -wal, symlink target, directory target.
	symTarget := filepath.Join(dir, "sym.db")
	if err := os.Symlink(filepath.Join(dir, "nowhere.db"), symTarget); err != nil {
		_ = metaStore.Close()
		t.Fatalf("symlink: %v", err)
	}
	subDir := filepath.Join(dir, "subdir")
	if err := os.Mkdir(subDir, 0o755); err != nil {
		_ = metaStore.Close()
		t.Fatalf("mkdir: %v", err)
	}
	for _, bad := range []string{dir + "/../escape.db", metaPath, metaPath + "-wal", symTarget, subDir} {
		if err := metaStore.BackupTo(ctx, bad); err == nil {
			_ = metaStore.Close()
			t.Fatalf("BackupTo(%q) unexpectedly succeeded", bad)
		}
	}

	backupPath := filepath.Join(dir, "backup.db")
	if err := metaStore.BackupTo(ctx, backupPath); err != nil {
		_ = metaStore.Close()
		t.Fatalf("BackupTo valid: %v", err)
	}
	_ = metaStore.Close()

	info, err := os.Stat(backupPath)
	if err != nil {
		t.Fatalf("stat backup: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("backup perm = %o, want 0600", info.Mode().Perm())
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Fatalf("leftover temp file in backup dir: %s", e.Name())
		}
	}

	// StripSettingFromSQLiteFile guards and functional verification.
	for _, bad := range []string{dir + "/../escape.db", symTarget, subDir} {
		if err := StripSettingFromSQLiteFile(ctx, bad, "api_key_placeholder"); err == nil {
			t.Fatalf("StripSettingFromSQLiteFile(%q) unexpectedly succeeded", bad)
		}
	}
	if err := StripSettingFromSQLiteFile(ctx, backupPath, "api_key_placeholder"); err != nil {
		t.Fatalf("StripSettingFromSQLiteFile valid: %v", err)
	}
	reopened, err := Open(ctx, backupPath)
	if err != nil {
		t.Fatalf("reopen backup: %v", err)
	}
	defer reopened.Close()
	if got, err := reopened.GetSetting(ctx, "api_key_placeholder"); err != nil || got != "" {
		t.Fatalf("expected stripped key to be empty, got %q err=%v", got, err)
	}
	if got, err := reopened.GetSetting(ctx, "keep_key"); err != nil || got != "keep-val" {
		t.Fatalf("expected keep_key preserved, got %q err=%v", got, err)
	}

	// Quota and global daily cap fail-closed behavior.
	if _, allowed, err := reopened.IncrementQuotaIfUnderLimit(ctx, "q_zero", 0); err != nil || allowed {
		t.Fatalf("limit=0 must fail closed: allowed=%v err=%v", allowed, err)
	}
	if err := reopened.SetSetting(ctx, "q_bad", "-3"); err != nil {
		t.Fatalf("SetSetting q_bad: %v", err)
	}
	if _, allowed, err := reopened.IncrementQuotaIfUnderLimit(ctx, "q_bad", 5); err == nil || allowed {
		t.Fatalf("negative quota must fail closed with error: allowed=%v err=%v", allowed, err)
	}
	if allowed, err := reopened.ReserveGlobalDailyCap(ctx, "cap_zero", "2027-01-02", 0); err != nil || allowed {
		t.Fatalf("cap=0 must fail closed: allowed=%v err=%v", allowed, err)
	}
	if allowed, err := reopened.ReserveGlobalDailyCap(ctx, "cap_day", "2027-01-02", 1); err != nil || !allowed {
		t.Fatalf("first reserve should succeed: allowed=%v err=%v", allowed, err)
	}
	if allowed, err := reopened.ReserveGlobalDailyCap(ctx, "cap_day", "2027-01-02", 1); err != nil || allowed {
		t.Fatalf("second reserve on same day must fail: allowed=%v err=%v", allowed, err)
	}
	if allowed, err := reopened.ReserveGlobalDailyCap(ctx, "cap_day", "2027-01-03", 1); err != nil || !allowed {
		t.Fatalf("day rollover should reset cap: allowed=%v err=%v", allowed, err)
	}
}

func TestDBHardenR135_ImportHostTraversalAndTenantKeyValidation(t *testing.T) {
	okURLs := []string{
		"",
		"https://covers.example.test/img.jpg",
		"http://covers.example.test:8080/a.png",
	}
	for _, raw := range okURLs {
		if _, err := validateImportCoverURL(raw); err != nil {
			t.Fatalf("validateImportCoverURL(%q) unexpected error: %v", raw, err)
		}
	}
	badURLs := []string{
		"javascript:alert(1)",
		"ftp://covers.example.test/a.jpg",
		"https://user:pass@covers.example.test/a.jpg",
		"https://covers.example.test:0/a.jpg",
		"https://covers.example.test:65536/a.jpg",
		"https://covers.example.test:080/a.jpg",
		"https://covers.example.test:/a.jpg",
		`https://covers.example.test\evil/a.jpg`,
		"https://covers%2eexample.test/a.jpg",
		"https://covers.example.test/a\r\nb.jpg",
		"https://covers.example.test/" + strings.Repeat("a", 2048),
		"https://covers.example.test/\xff.jpg",
	}
	for _, raw := range badURLs {
		if _, err := validateImportCoverURL(raw); err == nil {
			t.Fatalf("validateImportCoverURL(%q) unexpectedly succeeded", raw)
		}
	}

	for _, badUID := range []string{"", strings.Repeat("u", 129), "u\xff", ".", "..", "a..b", "a/b", `a\b`, "a?b", "a#b", "a@b", "a%20b", "a b", "a\x00b"} {
		if isValidTenantUID(badUID) {
			t.Fatalf("isValidTenantUID(%q) unexpectedly true", badUID)
		}
	}
	if !isValidTenantUID("user-r135_ok") {
		t.Fatal("expected valid tenant UID")
	}

	for _, badKey := range []string{"", strings.Repeat("k", 257), "k\xff", ".", "..", "a/b", `a\b`, "a\x07b"} {
		if isValidFirestoreDocKey(badKey) {
			t.Fatalf("isValidFirestoreDocKey(%q) unexpectedly true", badKey)
		}
	}
	if !isValidFirestoreDocKey("doc_r135-01") {
		t.Fatal("expected valid firestore doc key")
	}

	if got := CoverURLForItem("", "shared:abcdef123456.jpg"); got != "" {
		t.Fatalf("empty itemID must return empty cover URL, got %q", got)
	}
	if got := CoverURLForItem("item-1", "shared:../../secret.png"); got != "/api/items/item-1/cover?v=secret" {
		t.Fatalf("shared traversal cover URL = %q", got)
	}
	if got := CoverURLForItem("item-1", "shared:.."); got != "/api/items/item-1/cover" {
		t.Fatalf("shared dotdot cover URL = %q", got)
	}
	if got := CoverURLForItem("item-1", "shared:0123456789abcdef.png"); got != "/api/items/item-1/cover?v=0123456789ab" {
		t.Fatalf("shared long hash cover URL = %q", got)
	}
	// Multi-byte UTF-8 hash must not split a rune at byte 12.
	if got := CoverURLForItem("item-1", "shared:aaaaaaaaaaaébc.png"); strings.Contains(got, "%EF%BF%BD") || !strings.HasPrefix(got, "/api/items/item-1/cover?v=aaaaaaaaaaa") {
		t.Fatalf("shared UTF-8 cover URL corrupted rune: %q", got)
	}
}

func TestDBHardenR135_ConcurrentDSNQuotaAndValidationRace(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "race.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	const workers = 10
	const perWorker = 5
	const quotaLimit = 7
	const dailyCap = 9
	var quotaAllowed, capAllowed atomic.Int32

	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range perWorker {
				if _, ok, err := store.IncrementQuotaIfUnderLimit(ctx, "r135_quota", quotaLimit); err != nil {
					t.Errorf("IncrementQuotaIfUnderLimit: %v", err)
					return
				} else if ok {
					quotaAllowed.Add(1)
				}
				if ok, err := store.ReserveGlobalDailyCap(ctx, "r135_cap", "2027-01-02", dailyCap); err != nil {
					t.Errorf("ReserveGlobalDailyCap: %v", err)
					return
				} else if ok {
					capAllowed.Add(1)
				}
				_ = CoverURLForItem("item-1", "shared:../../0123456789abcdef.png")
				_, _ = validateImportCoverURL("https://covers.example.test:8080/a.png")
				_, _ = validateSQLiteFilePath("dir/shelfbox.db")
				_, _ = resolveSQLiteFilePathFromDSN("file:/tmp/example.db?mode=rwc")
				_ = isValidTenantUID("user-r135")
				_ = isValidFirestoreDocKey("doc-r135")
			}
		}()
	}
	wg.Wait()

	if got := quotaAllowed.Load(); got != quotaLimit {
		t.Fatalf("quotaAllowed = %d, want %d", got, quotaLimit)
	}
	if got := capAllowed.Load(); got != dailyCap {
		t.Fatalf("capAllowed = %d, want %d", got, dailyCap)
	}
}

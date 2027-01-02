//go:build linux

package blob

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestBlobR122_LinuxNonRegularAndSplitRelGuards(t *testing.T) {
	t.Parallel()

	// splitRelComponents rejects empty / dot-only relative paths.
	for _, bad := range []string{"", ".", "./", "///"} {
		if _, err := splitRelComponents(bad); err == nil {
			t.Errorf("splitRelComponents(%q) succeeded, want error", bad)
		}
	}

	// fstatAtNoFollow rejects names containing embedded NUL bytes.
	var st syscall.Stat_t
	if err := fstatAtNoFollow(0, "bad\x00name", &st); err == nil {
		t.Fatal("fstatAtNoFollow with NUL byte succeeded, want error")
	}

	// Non-regular FIFO targets are rejected cleanly by Put, Get, Stat, OpenReader, and Delete without blocking.
	dir := t.TempDir()
	coversDir := filepath.Join(dir, KindCovers)
	if err := os.MkdirAll(coversDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	fifoName := "r122.fifo"
	if err := syscall.Mkfifo(filepath.Join(coversDir, fifoName), 0o600); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}

	ctx := context.Background()
	ls := NewLocalStore(dir)
	defer ls.Close()

	if err := ls.Put(ctx, KindCovers, fifoName, []byte("dummy"), ""); err == nil {
		t.Fatal("Put over FIFO succeeded, want error")
	}
	if _, _, err := ls.Get(ctx, KindCovers, fifoName); err == nil {
		t.Fatal("Get on FIFO succeeded, want error")
	}
	if _, err := ls.Stat(ctx, KindCovers, fifoName); err == nil {
		t.Fatal("Stat on FIFO succeeded, want error")
	}
	if rc, _, err := ls.OpenReader(ctx, KindCovers, fifoName); err == nil {
		_ = rc.Close()
		t.Fatal("OpenReader on FIFO succeeded, want error")
	}
	if ls.Exists(ctx, KindCovers, fifoName) {
		t.Fatal("Exists on FIFO = true, want false")
	}
	if err := ls.Delete(ctx, KindCovers, fifoName); err == nil {
		t.Fatal("Delete on FIFO succeeded, want error")
	}

	// Verify openDirNoFollowAt rejects a symlinked intermediate directory.
	realDir := filepath.Join(t.TempDir(), "real")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatalf("MkdirAll realDir: %v", err)
	}
	symRoot := t.TempDir()
	if err := os.Symlink(realDir, filepath.Join(symRoot, KindCovers)); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	if fd, err := openDirNoFollowAt(symRoot, []string{KindCovers}); err == nil {
		_ = syscall.Close(fd)
		t.Fatal("openDirNoFollowAt followed symlinked directory, want error")
	}
}

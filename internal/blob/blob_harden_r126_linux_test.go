//go:build linux

package blob

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestBlobR126_LinuxReadOnlyAndMode0000Targets(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dir := t.TempDir()
	sharedDir := filepath.Join(dir, "shared", "covers")
	if err := os.MkdirAll(sharedDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	ls := NewLocalStore(dir)
	defer ls.Close()

	// Mode 0000 FIFO must be rejected via fstatat(AT_SYMLINK_NOFOLLOW) without blocking or bypassing guards.
	fifoName := "r126-zero.fifo"
	fifoPath := filepath.Join(sharedDir, fifoName)
	if err := syscall.Mkfifo(fifoPath, 0o000); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}
	if err := ls.Put(ctx, KindSharedCovers, fifoName, []byte("dummy"), ""); err == nil {
		t.Fatal("Put over mode-0000 FIFO succeeded, want error")
	}
	if _, _, err := ls.Get(ctx, KindSharedCovers, fifoName); err == nil {
		t.Fatal("Get on mode-0000 FIFO succeeded, want error")
	}
	if _, err := ls.Stat(ctx, KindSharedCovers, fifoName); err == nil {
		t.Fatal("Stat on mode-0000 FIFO succeeded, want error")
	}
	if rc, _, err := ls.OpenReader(ctx, KindSharedCovers, fifoName); err == nil {
		_ = rc.Close()
		t.Fatal("OpenReader on mode-0000 FIFO succeeded, want error")
	}
	if ls.Exists(ctx, KindSharedCovers, fifoName) {
		t.Fatal("Exists on mode-0000 FIFO = true, want false")
	}
	if err := ls.Delete(ctx, KindSharedCovers, fifoName); err == nil {
		t.Fatal("Delete on mode-0000 FIFO succeeded, want error")
	}

	// Mode 0000 regular file is recognized as S_IFREG by fstatat and can be replaced atomically and deleted.
	regName := "r126-zero-reg.bin"
	regPath := filepath.Join(sharedDir, regName)
	if err := os.WriteFile(regPath, []byte("old-zero"), 0o000); err != nil {
		t.Fatalf("WriteFile mode 0000: %v", err)
	}
	replacement := bytes.Repeat([]byte("z"), 64)
	if err := ls.Put(ctx, KindSharedCovers, regName, replacement, ""); err != nil {
		t.Fatalf("Put over mode-0000 regular file: %v", err)
	}
	got, _, err := ls.Get(ctx, KindSharedCovers, regName)
	if err != nil || !bytes.Equal(got, replacement) {
		t.Fatalf("Get after mode-0000 replace mismatch: err=%v len=%d", err, len(got))
	}
	if err := ls.Delete(ctx, KindSharedCovers, regName); err != nil {
		t.Fatalf("Delete after replace: %v", err)
	}

	// openDirNoFollowAt rejects a regular file first component and symlink second component.
	fileFirst := t.TempDir()
	if err := os.WriteFile(filepath.Join(fileFirst, "shared"), []byte("not-a-dir"), 0o600); err != nil {
		t.Fatalf("WriteFile shared: %v", err)
	}
	if fd, err := openDirNoFollowAt(fileFirst, []string{"shared", "covers"}); err == nil {
		_ = syscall.Close(fd)
		t.Fatal("openDirNoFollowAt accepted regular-file first component, want error")
	}

	symSecond := t.TempDir()
	if err := os.MkdirAll(filepath.Join(symSecond, "shared"), 0o755); err != nil {
		t.Fatalf("MkdirAll shared: %v", err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(symSecond, "shared", "covers")); err != nil {
		t.Fatalf("Symlink shared/covers: %v", err)
	}
	if fd, err := openDirNoFollowAt(symSecond, []string{"shared", "covers"}); err == nil {
		_ = syscall.Close(fd)
		t.Fatal("openDirNoFollowAt followed symlinked second component, want error")
	}

	// removeRegularFileAt returns nil when intermediate directory does not exist.
	if err := removeRegularFileAt(t.TempDir(), "shared/covers/missing.bin"); err != nil {
		t.Fatalf("removeRegularFileAt(missing intermediate) = %v, want nil", err)
	}
}

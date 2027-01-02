//go:build linux

package blob

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestBlobR151_LocalStoreFIFORejectedWithoutBlocking(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dataDir := t.TempDir()
	coversDir := filepath.Join(dataDir, KindCovers)
	if err := os.MkdirAll(coversDir, 0o755); err != nil {
		t.Fatalf("mkdir covers: %v", err)
	}
	fifoPath := filepath.Join(coversDir, "pipe-r151.bin")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	store := NewLocalStore(dataDir)
	if err := store.Put(ctx, KindCovers, "pipe-r151.bin", []byte("data"), ""); err == nil {
		t.Fatal("Put on FIFO succeeded, want error")
	}
	if _, _, err := store.Get(ctx, KindCovers, "pipe-r151.bin"); err == nil {
		t.Fatal("Get on FIFO succeeded, want error")
	}
	if _, err := store.Stat(ctx, KindCovers, "pipe-r151.bin"); err == nil {
		t.Fatal("Stat on FIFO succeeded, want error")
	}
	if _, _, err := store.OpenReader(ctx, KindCovers, "pipe-r151.bin"); err == nil {
		t.Fatal("OpenReader on FIFO succeeded, want error")
	}
	if store.Exists(ctx, KindCovers, "pipe-r151.bin") {
		t.Fatal("Exists on FIFO = true, want false")
	}
	if err := store.Delete(ctx, KindCovers, "pipe-r151.bin"); err == nil {
		t.Fatal("Delete on FIFO succeeded, want error")
	}

	// Verify a dangling symlink target is also rejected without creating the target file.
	missingTarget := filepath.Join(t.TempDir(), "should-not-exist.bin")
	danglingLink := filepath.Join(coversDir, "dangling-r151.bin")
	if err := os.Symlink(missingTarget, danglingLink); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if err := store.Put(ctx, KindCovers, "dangling-r151.bin", []byte("x"), ""); err == nil {
		t.Fatal("Put on dangling symlink succeeded, want error")
	}
	if err := store.Delete(ctx, KindCovers, "dangling-r151.bin"); err == nil {
		t.Fatal("Delete on dangling symlink succeeded, want error")
	}
	if _, err := os.Stat(missingTarget); !os.IsNotExist(err) {
		t.Fatalf("dangling symlink target unexpectedly exists: err=%v", err)
	}
}

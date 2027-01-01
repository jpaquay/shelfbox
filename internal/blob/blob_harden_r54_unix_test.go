//go:build unix

package blob

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestBlobHardenR54_LocalStoreFIFODoesNotBlock(t *testing.T) {
	dir := t.TempDir()
	ls := NewLocalStore(dir)
	ctx := context.Background()

	coversDir := filepath.Join(dir, KindCovers)
	if err := os.MkdirAll(coversDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	fifoPath := filepath.Join(coversDir, "pipe-r54.bin")
	if err := syscall.Mkfifo(fifoPath, 0o644); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}

	if _, _, err := ls.Get(ctx, KindCovers, "pipe-r54.bin"); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("Get(FIFO) = %v, want non-regular file error", err)
	}
	if _, err := ls.Stat(ctx, KindCovers, "pipe-r54.bin"); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("Stat(FIFO) = %v, want non-regular file error", err)
	}
	if _, _, err := ls.OpenReader(ctx, KindCovers, "pipe-r54.bin"); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("OpenReader(FIFO) = %v, want non-regular file error", err)
	}
	if ls.Exists(ctx, KindCovers, "pipe-r54.bin") {
		t.Fatal("Exists(FIFO) = true, want false")
	}
}

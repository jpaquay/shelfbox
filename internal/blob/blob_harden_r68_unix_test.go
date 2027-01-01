//go:build linux

package blob

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
)

func TestBlobHardenR68_PutAndDeleteRejectFIFOAndSocketTargets(t *testing.T) {
	dir := t.TempDir()
	ls := NewLocalStore(dir)
	ctx := context.Background()

	coversDir := filepath.Join(dir, KindCovers)
	if err := os.MkdirAll(coversDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	// Named pipe (FIFO) must be rejected without being replaced or unlinked.
	fifoPath := filepath.Join(coversDir, "pipe-r68.bin")
	if err := syscall.Mkfifo(fifoPath, 0o644); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}
	if err := ls.Put(ctx, KindCovers, "pipe-r68.bin", []byte("overwrite-r68"), "application/octet-stream"); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("Put(FIFO) = %v, want not a regular file error", err)
	}
	if err := ls.Delete(ctx, KindCovers, "pipe-r68.bin"); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("Delete(FIFO) = %v, want not a regular file error", err)
	}
	info, err := os.Lstat(fifoPath)
	if err != nil {
		t.Fatalf("Lstat(FIFO) after rejected Put/Delete: %v", err)
	}
	if info.Mode()&os.ModeNamedPipe == 0 {
		t.Fatalf("FIFO mode changed unexpectedly: %v", info.Mode())
	}

	// Unix domain socket must be rejected without being replaced or unlinked.
	sockPath := filepath.Join(coversDir, "sock-r68.bin")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Skipf("unix sockets unavailable in temp dir: %v", err)
	}
	defer ln.Close()

	if err := ls.Put(ctx, KindCovers, "sock-r68.bin", []byte("overwrite-r68"), "application/octet-stream"); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("Put(socket) = %v, want not a regular file error", err)
	}
	if err := ls.Delete(ctx, KindCovers, "sock-r68.bin"); err == nil {
		t.Fatal("expected Delete(socket) to fail")
	}
	sockInfo, err := os.Lstat(sockPath)
	if err != nil {
		t.Fatalf("Lstat(socket) after rejected Put/Delete: %v", err)
	}
	if sockInfo.Mode()&os.ModeSocket == 0 {
		t.Fatalf("socket mode changed unexpectedly: %v", sockInfo.Mode())
	}
}

func TestBlobHardenR68_ConcurrentPutStatDeleteVsFIFORace(t *testing.T) {
	dir := t.TempDir()
	ls := NewLocalStore(dir)
	ctx := context.Background()

	coversDir := filepath.Join(dir, KindCovers)
	if err := os.MkdirAll(coversDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	fifoPath := filepath.Join(coversDir, "guarded-fifo-r68.bin")
	if err := syscall.Mkfifo(fifoPath, 0o644); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}

	payload := bytes.Repeat([]byte("dummy-r68-"), 12)
	wantSum := sha256.Sum256(payload)
	wantETag := hex.EncodeToString(wantSum[:])

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for w := 0; w < 6; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			regName := fmt.Sprintf("reg-r68-%d.bin", id)
			for i := 0; i < 20; i++ {
				if err := ls.Put(ctx, KindCovers, "guarded-fifo-r68.bin", payload, "application/octet-stream"); err == nil {
					errCh <- fmt.Errorf("worker %d: Put unexpectedly succeeded on FIFO", id)
					return
				}
				if err := ls.Delete(ctx, KindCovers, "guarded-fifo-r68.bin"); err == nil {
					errCh <- fmt.Errorf("worker %d: Delete unexpectedly succeeded on FIFO", id)
					return
				}
				if err := ls.Put(ctx, KindCovers, regName, payload, "application/octet-stream"); err != nil {
					errCh <- fmt.Errorf("worker %d: Put regular: %w", id, err)
					return
				}
				meta, err := ls.Stat(ctx, KindCovers, regName)
				if err != nil || meta.Size != int64(len(payload)) || meta.ETag != wantETag {
					errCh <- fmt.Errorf("worker %d: Stat mismatch: meta=%+v err=%v", id, meta, err)
					return
				}
				if err := ls.Delete(ctx, KindCovers, regName); err != nil {
					errCh <- fmt.Errorf("worker %d: Delete regular: %w", id, err)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}

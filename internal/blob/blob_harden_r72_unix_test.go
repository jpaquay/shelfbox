//go:build linux

package blob

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
)

func TestBlobHardenR72_PutAndDeleteRejectMode0000FIFOAndSocket(t *testing.T) {
	dir := t.TempDir()
	ls := NewLocalStore(dir)
	ctx := context.Background()

	coversDir := filepath.Join(dir, KindCovers)
	if err := os.MkdirAll(coversDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	// Mode 0000 FIFO must not bypass target-type checks via EACCES.
	fifoPath := filepath.Join(coversDir, "fifo-0000-r72.bin")
	if err := syscall.Mkfifo(fifoPath, 0o000); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}
	if err := os.Chmod(fifoPath, 0o000); err != nil {
		t.Fatalf("Chmod(FIFO, 0000): %v", err)
	}
	if err := ls.Put(ctx, KindCovers, "fifo-0000-r72.bin", []byte("overwrite-r72"), "application/octet-stream"); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("Put(mode 0000 FIFO) = %v, want not a regular file error", err)
	}
	if err := ls.Delete(ctx, KindCovers, "fifo-0000-r72.bin"); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("Delete(mode 0000 FIFO) = %v, want not a regular file error", err)
	}
	fifoInfo, err := os.Lstat(fifoPath)
	if err != nil {
		t.Fatalf("Lstat(mode 0000 FIFO) after rejected Put/Delete: %v", err)
	}
	if fifoInfo.Mode()&os.ModeNamedPipe == 0 {
		t.Fatalf("FIFO mode changed unexpectedly: %v", fifoInfo.Mode())
	}

	// Mode 0000 Unix domain socket must also be rejected without replacement or unlink.
	sockPath := filepath.Join(coversDir, "sock-0000-r72.bin")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Skipf("unix sockets unavailable in temp dir: %v", err)
	}
	defer ln.Close()
	if err := os.Chmod(sockPath, 0o000); err != nil {
		t.Fatalf("Chmod(socket, 0000): %v", err)
	}
	if err := ls.Put(ctx, KindCovers, "sock-0000-r72.bin", []byte("overwrite-r72"), "application/octet-stream"); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("Put(mode 0000 socket) = %v, want not a regular file error", err)
	}
	if err := ls.Delete(ctx, KindCovers, "sock-0000-r72.bin"); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("Delete(mode 0000 socket) = %v, want not a regular file error", err)
	}
	sockInfo, err := os.Lstat(sockPath)
	if err != nil {
		t.Fatalf("Lstat(mode 0000 socket) after rejected Put/Delete: %v", err)
	}
	if sockInfo.Mode()&os.ModeSocket == 0 {
		t.Fatalf("socket mode changed unexpectedly: %v", sockInfo.Mode())
	}

	// Mode 0000 regular file remains replaceable via atomic rename and deletable via unlink.
	regPath := filepath.Join(coversDir, "reg-0000-r72.bin")
	if err := os.WriteFile(regPath, []byte("old-r72"), 0o000); err != nil {
		t.Fatalf("WriteFile(0000): %v", err)
	}
	if err := os.Chmod(regPath, 0o000); err != nil {
		t.Fatalf("Chmod(reg, 0000): %v", err)
	}
	replacement := []byte("replacement-payload-r72")
	if err := ls.Put(ctx, KindCovers, "reg-0000-r72.bin", replacement, "application/octet-stream"); err != nil {
		t.Fatalf("Put(mode 0000 regular): %v", err)
	}
	got, _, err := ls.Get(ctx, KindCovers, "reg-0000-r72.bin")
	if err != nil || !bytes.Equal(got, replacement) {
		t.Fatalf("Get after Put(mode 0000 regular) = (%q, %v), want %q", got, err, replacement)
	}
	if err := os.Chmod(regPath, 0o000); err != nil {
		t.Fatalf("Chmod(reg, 0000) before delete: %v", err)
	}
	if err := ls.Delete(ctx, KindCovers, "reg-0000-r72.bin"); err != nil {
		t.Fatalf("Delete(mode 0000 regular): %v", err)
	}
	if _, err := os.Lstat(regPath); !os.IsNotExist(err) {
		t.Fatalf("expected mode 0000 regular file to be deleted, Lstat err = %v", err)
	}
}

func TestBlobHardenR72_ConcurrentVsMode0000FIFORace(t *testing.T) {
	dir := t.TempDir()
	ls := NewLocalStore(dir)
	ctx := context.Background()

	coversDir := filepath.Join(dir, KindCovers)
	if err := os.MkdirAll(coversDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	fifoPath := filepath.Join(coversDir, "guarded-0000-fifo-r72.bin")
	if err := syscall.Mkfifo(fifoPath, 0o000); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}
	if err := os.Chmod(fifoPath, 0o000); err != nil {
		t.Fatalf("Chmod: %v", err)
	}

	payload := bytes.Repeat([]byte("dummy-r72-"), 10)
	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for w := 0; w < 6; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			regName := fmt.Sprintf("reg-r72-%d.bin", id)
			for i := 0; i < 20; i++ {
				if err := ls.Put(ctx, KindCovers, "guarded-0000-fifo-r72.bin", payload, "application/octet-stream"); err == nil {
					errCh <- fmt.Errorf("worker %d: Put succeeded on mode 0000 FIFO", id)
					return
				}
				if err := ls.Delete(ctx, KindCovers, "guarded-0000-fifo-r72.bin"); err == nil {
					errCh <- fmt.Errorf("worker %d: Delete succeeded on mode 0000 FIFO", id)
					return
				}
				if err := ls.Put(ctx, KindCovers, regName, payload, "application/octet-stream"); err != nil {
					errCh <- fmt.Errorf("worker %d: Put regular: %w", id, err)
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
	info, err := os.Lstat(fifoPath)
	if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		t.Fatalf("mode 0000 FIFO altered or missing: info=%v err=%v", info, err)
	}
}

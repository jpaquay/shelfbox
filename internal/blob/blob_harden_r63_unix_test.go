//go:build unix

package blob

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
)

func TestBlobHardenR63_OpenRootFileNoFollowRejectsSymlinkAndFIFO(t *testing.T) {
	dir := t.TempDir()
	coversDir := filepath.Join(dir, KindCovers)
	if err := os.MkdirAll(coversDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	target := filepath.Join(coversDir, "secret-target-r63.bin")
	if err := os.WriteFile(target, []byte("dummy-target-content-r63"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	link := filepath.Join(coversDir, "link-r63.bin")
	if err := os.Symlink("secret-target-r63.bin", link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	fifo := filepath.Join(coversDir, "fifo-r63.bin")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}

	// Final-component symlink must be rejected directly by openRegularFileAt (O_NOFOLLOW).
	f, _, err := openRegularFileAt(dir, filepath.Join(KindCovers, "link-r63.bin"))
	if err == nil {
		_ = f.Close()
		t.Fatal("openRegularFileAt followed symlink")
	}
	if !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("openRegularFileAt(symlink) err = %v, want symlink error", err)
	}

	// FIFO must not block on openRegularFileAt (O_NONBLOCK) and must be rejected as non-regular.
	if f, _, err := openRegularFileAt(dir, filepath.Join(KindCovers, "fifo-r63.bin")); err == nil {
		_ = f.Close()
		t.Fatal("openRegularFileAt accepted FIFO")
	} else if !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("openRegularFileAt(FIFO) err = %v, want not a regular file", err)
	}

	// Intermediate directory symlink must also be rejected with O_DIRECTORY|O_NOFOLLOW.
	symDir := filepath.Join(dir, KindScans)
	if err := os.Symlink(coversDir, symDir); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if f, _, err := openRegularFileAt(dir, filepath.Join(KindScans, "secret-target-r63.bin")); err == nil {
		_ = f.Close()
		t.Fatal("openRegularFileAt followed intermediate directory symlink")
	} else if !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("openRegularFileAt(dir symlink) err = %v, want symlink error", err)
	}
}

func TestBlobHardenR63_ConcurrentSymlinkSwapNeverLeaksTarget(t *testing.T) {
	dir := t.TempDir()
	ls := NewLocalStore(dir)
	ctx := context.Background()

	legitData := bytes.Repeat([]byte("legit-cover-r63-"), 6)
	targetData := bytes.Repeat([]byte("other-tenant-r63-"), 6)

	if err := ls.Put(ctx, KindCovers, "swap-r63.bin", legitData, "application/octet-stream"); err != nil {
		t.Fatalf("Put legit: %v", err)
	}
	if err := ls.Put(ctx, KindScans, "sibling-r63.bin", targetData, "application/octet-stream"); err != nil {
		t.Fatalf("Put sibling: %v", err)
	}

	swapPath := filepath.Join(dir, KindCovers, "swap-r63.bin")
	tmpLink := filepath.Join(dir, KindCovers, ".swap-link-r63")
	tmpFile := filepath.Join(dir, KindCovers, ".swap-file-r63")

	var stop atomic.Bool
	var wg sync.WaitGroup
	errCh := make(chan error, 8)

	// Writer alternates swapPath between a regular file (legitData) and a symlink to ../scans/sibling-r63.bin.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			if i%2 == 0 {
				_ = os.Remove(tmpLink)
				if err := os.Symlink(filepath.Join("..", KindScans, "sibling-r63.bin"), tmpLink); err != nil {
					continue
				}
				_ = os.Rename(tmpLink, swapPath)
			} else {
				if err := os.WriteFile(tmpFile, legitData, 0o644); err != nil {
					continue
				}
				_ = os.Rename(tmpFile, swapPath)
			}
		}
		stop.Store(true)
	}()

	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				if got, _, err := ls.Get(ctx, KindCovers, "swap-r63.bin"); err == nil && bytes.Equal(got, targetData) {
					errCh <- errUnexpectedTarget("Get")
					return
				}
				if rc, _, err := ls.OpenReader(ctx, KindCovers, "swap-r63.bin"); err == nil {
					got, rErr := bytesReadAllClose(rc)
					if rErr == nil && bytes.Equal(got, targetData) {
						errCh <- errUnexpectedTarget("OpenReader")
						return
					}
				}
			}
		}()
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}

type errUnexpectedTarget string

func (e errUnexpectedTarget) Error() string {
	return string(e) + " followed symlink to sibling target"
}

func bytesReadAllClose(rc interface {
	Read([]byte) (int, error)
	Close() error
}) ([]byte, error) {
	defer rc.Close()
	var buf bytes.Buffer
	_, err := buf.ReadFrom(rc)
	return buf.Bytes(), err
}

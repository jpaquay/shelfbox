//go:build linux

package blob

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

func TestBlobHardenR66_ConcurrentDirSymlinkSwapNeverAffectsSibling(t *testing.T) {
	dir := t.TempDir()
	ls := NewLocalStore(dir)
	ctx := context.Background()

	siblingData := bytes.Repeat([]byte("sibling-keep-r66-"), 6)
	coverData := bytes.Repeat([]byte("cover-data-r66-"), 6)

	if err := ls.Put(ctx, KindScans, "protected-r66.bin", siblingData, "application/octet-stream"); err != nil {
		t.Fatalf("Put sibling: %v", err)
	}
	if err := ls.Put(ctx, KindCovers, "protected-r66.bin", coverData, "application/octet-stream"); err != nil {
		t.Fatalf("Put cover: %v", err)
	}

	coversDir := filepath.Join(dir, KindCovers)
	realCovers := filepath.Join(dir, ".real-covers-r66")
	linkCovers := filepath.Join(dir, ".link-covers-r66")
	if err := os.Rename(coversDir, realCovers); err != nil {
		t.Fatalf("Rename covers to backup: %v", err)
	}
	if err := os.Symlink(filepath.Join(dir, KindScans), linkCovers); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	// Restore realCovers before cleanup.
	if err := os.Rename(realCovers, coversDir); err != nil {
		t.Fatalf("restore covers: %v", err)
	}

	var stop atomic.Bool
	var wg sync.WaitGroup
	errCh := make(chan error, 8)

	// Swapper toggles covers between the real directory and a symlink to scans (same root!).
	wg.Add(1)
	go func() {
		defer wg.Done()
		altDir := filepath.Join(dir, ".alt-covers-r66")
		for i := 0; i < 200; i++ {
			if err := os.Rename(coversDir, altDir); err != nil {
				continue
			}
			_ = os.Rename(linkCovers, coversDir)
			// Restore quickly so workers observe both states.
			if err := os.Rename(coversDir, linkCovers); err == nil {
				_ = os.Rename(altDir, coversDir)
			}
		}
		stop.Store(true)
	}()

	// Concurrent Put/Delete/Exists on covers/protected-r66.bin must never touch scans/protected-r66.bin.
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for !stop.Load() {
				_ = ls.Exists(ctx, KindCovers, "protected-r66.bin")
				switch id % 2 {
				case 0:
					_ = ls.Put(ctx, KindCovers, "protected-r66.bin", coverData, "application/octet-stream")
				case 1:
					_ = ls.Delete(ctx, KindCovers, "protected-r66.bin")
				}
				got, _, err := ls.Get(ctx, KindScans, "protected-r66.bin")
				if err != nil && !errors.Is(err, os.ErrNotExist) {
					continue
				}
				if err == nil && !bytes.Equal(got, siblingData) {
					errCh <- errors.New("covers Put corrupted scans/protected-r66.bin via directory symlink swap")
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

	// Sibling file in scans must remain completely intact and unmodified.
	got, _, err := ls.Get(ctx, KindScans, "protected-r66.bin")
	if err != nil {
		t.Fatalf("scans/protected-r66.bin was removed or unreadable: %v", err)
	}
	if !bytes.Equal(got, siblingData) {
		t.Fatalf("scans/protected-r66.bin was corrupted: got %q, want %q", got, siblingData)
	}
}

func TestBlobHardenR66_PutAndDeleteRejectDirectoryAndSymlinkTargets(t *testing.T) {
	dir := t.TempDir()
	ls := NewLocalStore(dir)
	ctx := context.Background()

	subDir := filepath.Join(dir, KindCovers, "subdir-r66")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := ls.Put(ctx, KindCovers, "subdir-r66", []byte("data-r66"), "application/octet-stream"); err == nil {
		t.Fatal("expected Put onto existing directory to fail")
	}
	if err := ls.Delete(ctx, KindCovers, "subdir-r66"); err == nil {
		t.Fatal("expected Delete of directory to fail")
	}

	target := filepath.Join(dir, KindScans, "target-r66.bin")
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatalf("MkdirAll scans: %v", err)
	}
	if err := os.WriteFile(target, []byte("keep-target-r66"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	linkPath := filepath.Join(dir, KindCovers, "link-r66.bin")
	if err := os.Symlink(target, linkPath); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	if err := ls.Put(ctx, KindCovers, "link-r66.bin", []byte("overwrite-r66"), "application/octet-stream"); err == nil {
		t.Fatal("expected Put onto symlink to fail")
	}
	if err := ls.Delete(ctx, KindCovers, "link-r66.bin"); err == nil {
		t.Fatal("expected Delete of symlink to fail")
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "keep-target-r66" {
		t.Fatalf("symlink target modified: got %q err=%v", got, err)
	}
}

//go:build linux

package blob

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
)

func TestBlobR144Linux_RelativePathAndNonRegularGuards(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dataDir := t.TempDir()

	// Empty/slash-only relative paths are rejected by all low-level Linux helpers.
	for _, badRel := range []string{"", "/", ".", "./."} {
		if _, _, err := openRegularFileAt(dataDir, badRel); err == nil {
			t.Fatalf("openRegularFileAt(%q) succeeded, want error", badRel)
		}
		if err := putFileAtomicAt(ctx, dataDir, badRel, []byte("x")); err == nil {
			t.Fatalf("putFileAtomicAt(%q) succeeded, want error", badRel)
		}
		if err := removeRegularFileAt(dataDir, badRel); err == nil {
			t.Fatalf("removeRegularFileAt(%q) succeeded, want error", badRel)
		}
	}

	// openDirNoFollowAt rejects intermediate regular files (ENOTDIR) and symlinks.
	regFile := filepath.Join(dataDir, "reg")
	if err := os.WriteFile(regFile, []byte("not-a-dir"), 0o644); err != nil {
		t.Fatalf("WriteFile reg: %v", err)
	}
	if fd, err := openDirNoFollowAt(dataDir, []string{"reg"}); !errors.Is(err, syscall.ENOTDIR) {
		if fd >= 0 {
			_ = syscall.Close(fd)
		}
		t.Fatalf("openDirNoFollowAt(reg) = (%d, %v), want ENOTDIR", fd, err)
	}

	outsideDir := t.TempDir()
	symDir := filepath.Join(dataDir, "shared")
	if err := os.Symlink(outsideDir, symDir); err != nil {
		t.Fatalf("Symlink shared: %v", err)
	}
	if fd, err := openDirNoFollowAt(dataDir, []string{"shared"}); err == nil {
		_ = syscall.Close(fd)
		t.Fatal("openDirNoFollowAt(symlink dir) succeeded, want error")
	}

	store := NewLocalStore(dataDir)
	payload := bytes.Repeat([]byte("S"), 64)
	if err := store.Put(ctx, KindSharedCovers, "x.bin", payload, ""); err == nil {
		t.Fatal("Put through symlinked shared dir succeeded")
	}
	if _, _, err := store.Get(ctx, KindSharedCovers, "x.bin"); err == nil {
		t.Fatal("Get through symlinked shared dir succeeded")
	}
	if _, err := store.Stat(ctx, KindSharedCovers, "x.bin"); err == nil {
		t.Fatal("Stat through symlinked shared dir succeeded")
	}
	if _, _, err := store.OpenReader(ctx, KindSharedCovers, "x.bin"); err == nil {
		t.Fatal("OpenReader through symlinked shared dir succeeded")
	}
	if store.Exists(ctx, KindSharedCovers, "x.bin") {
		t.Fatal("Exists through symlinked shared dir = true")
	}
	if err := store.Delete(ctx, KindSharedCovers, "x.bin"); err == nil {
		t.Fatal("Delete through symlinked shared dir succeeded")
	}

	// FIFOs (both mode 0644 and mode 0000) are rejected without blocking or unlinking.
	fifoDir := t.TempDir()
	coversDir := filepath.Join(fifoDir, KindCovers)
	if err := os.MkdirAll(coversDir, 0o755); err != nil {
		t.Fatalf("MkdirAll covers: %v", err)
	}
	fifoStore := NewLocalStore(fifoDir)
	for _, tc := range []struct {
		name string
		mode uint32
	}{
		{"pipe644.bin", 0o644},
		{"pipe000.bin", 0o000},
	} {
		p := filepath.Join(coversDir, tc.name)
		if err := syscall.Mkfifo(p, tc.mode); err != nil {
			t.Fatalf("Mkfifo(%s): %v", tc.name, err)
		}
		if err := fifoStore.Put(ctx, KindCovers, tc.name, payload, ""); err == nil {
			t.Fatalf("Put over FIFO %s succeeded", tc.name)
		}
		if _, _, err := fifoStore.Get(ctx, KindCovers, tc.name); err == nil {
			t.Fatalf("Get FIFO %s succeeded", tc.name)
		}
		if _, err := fifoStore.Stat(ctx, KindCovers, tc.name); err == nil {
			t.Fatalf("Stat FIFO %s succeeded", tc.name)
		}
		if _, _, err := fifoStore.OpenReader(ctx, KindCovers, tc.name); err == nil {
			t.Fatalf("OpenReader FIFO %s succeeded", tc.name)
		}
		if fifoStore.Exists(ctx, KindCovers, tc.name) {
			t.Fatalf("Exists FIFO %s = true", tc.name)
		}
		if err := fifoStore.Delete(ctx, KindCovers, tc.name); err == nil {
			t.Fatalf("Delete FIFO %s succeeded", tc.name)
		}
		if _, err := os.Lstat(p); err != nil {
			t.Fatalf("FIFO %s unexpectedly removed: %v", tc.name, err)
		}
	}

	// Concurrent shared/covers operations leave zero temporary files behind.
	raceDir := t.TempDir()
	raceStore := NewLocalStore(raceDir)
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			buf := bytes.Repeat([]byte{byte('0' + id)}, 80)
			for j := 0; j < 20; j++ {
				if err := raceStore.Put(ctx, KindSharedCovers, "shared-r144.bin", buf, ""); err != nil {
					t.Errorf("Put shared-r144: %v", err)
					return
				}
				if _, _, err := raceStore.Get(ctx, KindSharedCovers, "shared-r144.bin"); err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Errorf("Get shared-r144: %v", err)
					return
				}
				if _, err := raceStore.Stat(ctx, KindSharedCovers, "shared-r144.bin"); err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Errorf("Stat shared-r144: %v", err)
					return
				}
			}
		}(i)
	}
	wg.Wait()
	entries, err := os.ReadDir(filepath.Join(raceDir, "shared", "covers"))
	if err != nil {
		t.Fatalf("ReadDir shared/covers: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "shared-r144.bin" {
		t.Fatalf("unexpected shared/covers entries: %v", entries)
	}
}

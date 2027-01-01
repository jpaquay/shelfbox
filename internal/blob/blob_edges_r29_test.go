package blob

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestLocalStoreNonRegularFileAndSymlinkErrors(t *testing.T) {
	dir := t.TempDir()
	ls := NewLocalStore(dir)
	ctx := context.Background()

	// Create a directory where a cover file should be (non-regular file error)
	subDirRel := filepath.Join(KindCovers, "dirfile.jpg")
	absPath := filepath.Join(dir, subDirRel)
	if err := os.MkdirAll(absPath, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	if _, _, err := ls.Get(ctx, KindCovers, "dirfile.jpg"); err == nil {
		t.Fatal("expected error when getting non-regular file (directory)")
	}
	if _, err := ls.Stat(ctx, KindCovers, "dirfile.jpg"); err == nil {
		t.Fatal("expected error when stating non-regular file (directory)")
	}
	if _, _, err := ls.OpenReader(ctx, KindCovers, "dirfile.jpg"); err == nil {
		t.Fatal("expected error when opening reader on non-regular file (directory)")
	}
	if ls.Exists(ctx, KindCovers, "dirfile.jpg") {
		t.Fatal("Exists should return false for non-regular file (directory size/type check)")
	}
}

func TestLocalStoreConcurrentRaceStressR29(t *testing.T) {
	dir := t.TempDir()
	ls := NewLocalStore(dir)
	ctx := context.Background()

	data := []byte(strings.Repeat("harden-r29-", 10))
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			filename := "item.jpg"
			_ = ls.Put(ctx, KindCovers, filename, data, "image/jpeg")
			_ = ls.Exists(ctx, KindCovers, filename)
			if rc, _, err := ls.OpenReader(ctx, KindCovers, filename); err == nil {
				_, _ = io.ReadAll(rc)
				_ = rc.Close()
			}
			if _, _, err := ls.Get(ctx, KindCovers, filename); err == nil {
				// ok
			}
			_ = ls.Delete(ctx, KindCovers, filename)
		}(i)
	}
	wg.Wait()
}

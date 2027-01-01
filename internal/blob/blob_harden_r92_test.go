package blob

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/jpaquay/shelfbox/internal/db"
)

func TestBlobHardenR92_ExistsRejectsOversizedLocalAndGCSBlobs(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	ls := NewLocalStore(dir)

	if err := os.MkdirAll(filepath.Join(dir, KindCovers), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	exactPath := filepath.Join(dir, KindCovers, "exact-r92.bin")
	fExact, err := os.Create(exactPath)
	if err != nil {
		t.Fatalf("Create exact: %v", err)
	}
	if err := fExact.Truncate(maxBlobReadBytes); err != nil {
		_ = fExact.Close()
		t.Fatalf("Truncate exact: %v", err)
	}
	_ = fExact.Close()

	overPath := filepath.Join(dir, KindCovers, "over-r92.bin")
	fOver, err := os.Create(overPath)
	if err != nil {
		t.Fatalf("Create over: %v", err)
	}
	if err := fOver.Truncate(maxBlobReadBytes + 1); err != nil {
		_ = fOver.Close()
		t.Fatalf("Truncate over: %v", err)
	}
	_ = fOver.Close()

	if !ls.Exists(ctx, KindCovers, "exact-r92.bin") {
		t.Fatal("LocalStore.Exists(exact maxBlobReadBytes) = false, want true")
	}
	if ls.Exists(ctx, KindCovers, "over-r92.bin") {
		t.Fatal("LocalStore.Exists(maxBlobReadBytes+1) = true, want false")
	}

	g, tr := newTestGCSStore(t)
	tr.setObject("covers/exact-r92.bin", &fakeGCSObject{
		contentType: "application/octet-stream",
		size:        maxBlobReadBytes,
		sizeSet:     true,
	})
	tr.setObject("covers/over-r92.bin", &fakeGCSObject{
		contentType: "application/octet-stream",
		size:        maxBlobReadBytes + 1,
		sizeSet:     true,
	})
	if !g.Exists(ctx, KindCovers, "exact-r92.bin") {
		t.Fatal("GCSStore.Exists(exact maxBlobReadBytes) = false, want true")
	}
	if g.Exists(ctx, KindCovers, "over-r92.bin") {
		t.Fatal("GCSStore.Exists(maxBlobReadBytes+1) = true, want false")
	}
}

func TestBlobHardenR92_LocalStoreRejectsNonASCIISpaceInDataDir(t *testing.T) {
	ctx := context.Background()
	payload := bytes.Repeat([]byte("dummy-r92-"), 8)
	base := t.TempDir()

	for _, tc := range []struct {
		label string
		r     rune
	}{
		{"nbsp", '\u00a0'},
		{"ogham", '\u1680'},
		{"emspace", '\u2003'},
		{"nnbsp", '\u202f'},
		{"ideographic", '\u3000'},
	} {
		dir := base + string(tc.r) + "sub"
		ls := NewLocalStore(dir)
		if err := ls.Put(ctx, KindCovers, "item-r92.bin", payload, "application/octet-stream"); err == nil || !strings.Contains(err.Error(), "not configured") {
			t.Errorf("Put(%s dataDir=%q) = %v, want not configured error", tc.label, dir, err)
		}
		if _, _, err := ls.Get(ctx, KindCovers, "item-r92.bin"); err == nil || !strings.Contains(err.Error(), "not configured") {
			t.Errorf("Get(%s dataDir=%q) = %v, want not configured error", tc.label, dir, err)
		}
		if _, err := ls.Stat(ctx, KindCovers, "item-r92.bin"); err == nil || !strings.Contains(err.Error(), "not configured") {
			t.Errorf("Stat(%s dataDir=%q) = %v, want not configured error", tc.label, dir, err)
		}
		if _, _, err := ls.OpenReader(ctx, KindCovers, "item-r92.bin"); err == nil || !strings.Contains(err.Error(), "not configured") {
			t.Errorf("OpenReader(%s dataDir=%q) = %v, want not configured error", tc.label, dir, err)
		}
		if ls.Exists(ctx, KindCovers, "item-r92.bin") {
			t.Errorf("Exists(%s dataDir=%q) = true, want false", tc.label, dir)
		}
		if err := ls.Delete(ctx, KindCovers, "item-r92.bin"); err == nil || !strings.Contains(err.Error(), "not configured") {
			t.Errorf("Delete(%s dataDir=%q) = %v, want not configured error", tc.label, dir, err)
		}
	}

	// Normal ASCII spaces inside a local directory path remain accepted.
	asciiDir := filepath.Join(base, "dir with spaces r92")
	ls := NewLocalStore(asciiDir)
	if err := ls.Put(ctx, KindCovers, "item-r92.bin", payload, "application/octet-stream"); err != nil {
		t.Fatalf("Put(ASCII space dataDir): %v", err)
	}
	if !ls.Exists(ctx, KindCovers, "item-r92.bin") {
		t.Fatal("Exists(ASCII space dataDir) = false, want true")
	}
}

func TestBlobHardenR92_GCSRejectsQueryParamDelimitersAndNegativeGenerationETag(t *testing.T) {
	ctx := context.Background()
	g, tr := newTestGCSStore(t)
	before := tr.reqs.Load()

	for _, badBucket := range []string{"dummy-bucket&alt=media", "dummy-bucket;x=1"} {
		if isValidBucketName(badBucket) {
			t.Errorf("isValidBucketName(%q) = true, want false", badBucket)
		}
		if gs, err := NewGCSStore(ctx, badBucket); err == nil {
			_ = gs.Close()
			t.Errorf("NewGCSStore(%q) succeeded, want error", badBucket)
		}
	}

	for _, badUID := range []string{"tenant&alt=media", "tenant;param=1"} {
		if isValidTenantUID(badUID) {
			t.Errorf("isValidTenantUID(%q) = true, want false", badUID)
		}
		if _, err := g.objectKey(db.WithUserID(ctx, badUID), KindCovers, "item-r92.bin"); err == nil {
			t.Errorf("objectKey(uid=%q) succeeded, want error", badUID)
		}
	}

	if tr.reqs.Load() != before {
		t.Fatalf("expected 0 HTTP requests for rejected delimiter inputs, got %d", tr.reqs.Load()-before)
	}

	tr.setObject("covers/neg-gen-r92.bin", &fakeGCSObject{
		contentType: "application/octet-stream",
		size:        128,
		sizeSet:     true,
		generation:  -7,
	})
	meta, err := g.Stat(ctx, KindCovers, "neg-gen-r92.bin")
	if err != nil {
		t.Fatalf("Stat(neg generation): %v", err)
	}
	if meta.ETag != "" {
		t.Fatalf("Stat(neg generation) ETag = %q, want empty", meta.ETag)
	}

	tr.setObject("covers/pos-gen-r92.bin", &fakeGCSObject{
		contentType: "application/octet-stream",
		size:        128,
		sizeSet:     true,
		generation:  42,
	})
	meta, err = g.Stat(ctx, KindCovers, "pos-gen-r92.bin")
	if err != nil {
		t.Fatalf("Stat(pos generation): %v", err)
	}
	if meta.ETag != "42" {
		t.Fatalf("Stat(pos generation) ETag = %q, want %q", meta.ETag, "42")
	}
}

func TestBlobHardenR92_ConcurrentValidationAndExistsRace(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	ls := NewLocalStore(dir)
	g, tr := newTestGCSStore(t)

	if err := os.MkdirAll(filepath.Join(dir, KindCovers), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	overFile, err := os.Create(filepath.Join(dir, KindCovers, "over-race-r92.bin"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := overFile.Truncate(maxBlobReadBytes + 1); err != nil {
		_ = overFile.Close()
		t.Fatalf("Truncate: %v", err)
	}
	_ = overFile.Close()

	tr.setObject("covers/over-race-r92.bin", &fakeGCSObject{
		contentType: "application/octet-stream",
		size:        maxBlobReadBytes + 1,
		sizeSet:     true,
	})

	const workers = 8
	var wg sync.WaitGroup
	errCh := make(chan error, workers*2)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			name := fmt.Sprintf("ok-r92-%02d.bin", id)
			payload := bytes.Repeat([]byte(fmt.Sprintf("dummy-r92-%02d-", id)), 8)
			badDirStore := NewLocalStore(fmt.Sprintf("%s\u00a0bad-%02d", dir, id))
			for i := 0; i < 20; i++ {
				if ls.Exists(ctx, KindCovers, "over-race-r92.bin") {
					errCh <- fmt.Errorf("worker %d: local Exists accepted oversized file", id)
					return
				}
				if g.Exists(ctx, KindCovers, "over-race-r92.bin") {
					errCh <- fmt.Errorf("worker %d: gcs Exists accepted oversized object", id)
					return
				}
				if isValidBucketName("bucket&x=1") || isValidTenantUID("uid;x=1") {
					errCh <- fmt.Errorf("worker %d: delimiter bucket/uid accepted", id)
					return
				}
				if err := badDirStore.Put(ctx, KindCovers, name, payload, "application/octet-stream"); err == nil {
					errCh <- fmt.Errorf("worker %d: NBSP dataDir accepted", id)
					return
				}
				if err := ls.Put(ctx, KindCovers, name, payload, "application/octet-stream"); err != nil {
					errCh <- fmt.Errorf("worker %d: local Put: %w", id, err)
					return
				}
				if err := g.Put(ctx, KindCovers, name, payload, "application/octet-stream"); err != nil {
					errCh <- fmt.Errorf("worker %d: gcs Put: %w", id, err)
					return
				}
				if !ls.Exists(ctx, KindCovers, name) || !g.Exists(ctx, KindCovers, name) {
					if i%3 != 0 {
						errCh <- fmt.Errorf("worker %d: valid blob missing in Exists", id)
						return
					}
				}
				if i%3 == 0 {
					_ = ls.Delete(ctx, KindCovers, name)
					_ = g.Delete(ctx, KindCovers, name)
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

package blob

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestBlobHardenR82_RejectNonASCIIWhitespaceInFilenameAndBucket(t *testing.T) {
	ctx := context.Background()
	ls := NewLocalStore(t.TempDir())
	g, tr := newTestGCSStore(t)
	before := tr.reqs.Load()

	spaces := []struct {
		label string
		r     rune
	}{
		{"nbsp", '\u00a0'},
		{"ogham", '\u1680'},
		{"emspace", '\u2003'},
		{"nnbsp", '\u202f'},
		{"ideographic", '\u3000'},
	}
	payload := bytes.Repeat([]byte("dummy-r82-"), 8)

	for _, tc := range spaces {
		s := string(tc.r)
		for _, badName := range []string{
			s + "cover-r82.jpg",
			"cover-r82.jpg" + s,
			"cover" + s + "r82.jpg",
		} {
			if _, _, err := validateKindAndBase(KindCovers, badName); err == nil {
				t.Errorf("validateKindAndBase accepted %s filename %q", tc.label, badName)
			}
			if err := ls.Put(ctx, KindCovers, badName, payload, "image/jpeg"); err == nil {
				t.Errorf("LocalStore.Put accepted %s filename %q", tc.label, badName)
			}
			if _, err := g.objectKey(ctx, KindCovers, badName); err == nil {
				t.Errorf("GCSStore.objectKey accepted %s filename %q", tc.label, badName)
			}
		}

		for _, badBucket := range []string{
			s + "dummy-bucket-r82",
			"dummy-bucket-r82" + s,
			"dummy-bucket" + s + "r82",
		} {
			gs, err := NewGCSStore(ctx, badBucket)
			if err == nil || !strings.Contains(err.Error(), "invalid GCS_BUCKET name") {
				if gs != nil {
					_ = gs.Close()
				}
				t.Errorf("NewGCSStore(%s %q) = (%v, %v), want invalid GCS_BUCKET name error", tc.label, badBucket, gs, err)
			}
		}
	}

	if tr.reqs.Load() != before {
		t.Fatalf("expected 0 HTTP requests for rejected non-ASCII whitespace inputs, got %d", tr.reqs.Load()-before)
	}

	// Plain ASCII surrounding spaces remain trimmed and accepted for both filenames and buckets.
	if k, base, err := validateKindAndBase(KindCovers, "  cover-r82.jpg  "); err != nil || k != KindCovers || base != "cover-r82.jpg" {
		t.Fatalf("validateKindAndBase(ASCII spaces) = (%q, %q, %v), want (%q, %q, nil)", k, base, err, KindCovers, "cover-r82.jpg")
	}
	t.Setenv("STORAGE_EMULATOR_HOST", "http://127.0.0.1:1")
	gs, err := NewGCSStore(ctx, "  dummy-bucket-r82  ")
	if err != nil {
		t.Fatalf("NewGCSStore(ASCII spaces): %v", err)
	}
	defer func() { _ = gs.Close() }()
	if gs.bucket != "dummy-bucket-r82" {
		t.Fatalf("bucket = %q, want %q", gs.bucket, "dummy-bucket-r82")
	}
}

func TestBlobHardenR82_LocalStoreRejectsUnsafeDataDir(t *testing.T) {
	ctx := context.Background()
	payload := []byte("dummy-r82-datadir-payload")

	base := t.TempDir()
	badDirs := []string{
		base + "\n",
		base + "\r\n",
		base + "\x1b",
		base + "\u0085",
		base + "\u202e",
		base + "\u200b",
		base + "\u2028",
		base + "\xff",
	}
	for _, dir := range badDirs {
		ls := NewLocalStore(dir)
		if err := ls.Put(ctx, KindCovers, "item-r82.bin", payload, "application/octet-stream"); err == nil || !strings.Contains(err.Error(), "not configured") {
			t.Errorf("Put(dataDir=%q) = %v, want not configured error", dir, err)
		}
		if _, _, err := ls.Get(ctx, KindCovers, "item-r82.bin"); err == nil || !strings.Contains(err.Error(), "not configured") {
			t.Errorf("Get(dataDir=%q) = %v, want not configured error", dir, err)
		}
		if _, err := ls.Stat(ctx, KindCovers, "item-r82.bin"); err == nil || !strings.Contains(err.Error(), "not configured") {
			t.Errorf("Stat(dataDir=%q) = %v, want not configured error", dir, err)
		}
		if _, _, err := ls.OpenReader(ctx, KindCovers, "item-r82.bin"); err == nil || !strings.Contains(err.Error(), "not configured") {
			t.Errorf("OpenReader(dataDir=%q) = %v, want not configured error", dir, err)
		}
		if ls.Exists(ctx, KindCovers, "item-r82.bin") {
			t.Errorf("Exists(dataDir=%q) = true, want false", dir)
		}
		if err := ls.Delete(ctx, KindCovers, "item-r82.bin"); err == nil || !strings.Contains(err.Error(), "not configured") {
			t.Errorf("Delete(dataDir=%q) = %v, want not configured error", dir, err)
		}
	}
}

func TestBlobHardenR82_ConcurrentWhitespaceAndDataDirValidationRace(t *testing.T) {
	ctx := context.Background()
	ls := NewLocalStore(t.TempDir())
	g, _ := newTestGCSStore(t)

	const workers = 8
	var wg sync.WaitGroup
	errCh := make(chan error, workers*2)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			name := fmt.Sprintf("ok-r82-%02d.bin", id)
			payload := bytes.Repeat([]byte(fmt.Sprintf("dummy-r82-%02d-", id)), 8)
			badDirStore := NewLocalStore(fmt.Sprintf("/tmp/bad-r82-%02d\u202e", id))
			for i := 0; i < 25; i++ {
				if _, _, err := validateKindAndBase(KindCovers, "\u00a0"+name); err == nil {
					errCh <- fmt.Errorf("worker %d: NBSP filename accepted", id)
					return
				}
				if _, err := NewGCSStore(ctx, "\u3000dummy-bucket-r82"); err == nil {
					errCh <- fmt.Errorf("worker %d: ideographic-space bucket accepted", id)
					return
				}
				if err := badDirStore.Put(ctx, KindCovers, name, payload, "application/octet-stream"); err == nil {
					errCh <- fmt.Errorf("worker %d: unsafe dataDir accepted", id)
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

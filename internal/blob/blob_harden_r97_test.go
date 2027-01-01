package blob

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/jpaquay/shelfbox/internal/db"
)

func TestBlobHardenR97_GCSRejectsColonAndEqualsBucketDelimiters(t *testing.T) {
	ctx := context.Background()
	g, tr := newTestGCSStore(t)
	before := tr.reqs.Load()

	badBuckets := []string{
		"dummy-bucket:test",
		"dummy-bucket:list",
		":dummy-bucket",
		"dummy-bucket=1",
		"dummy-bucket=alt",
		"=dummy-bucket",
	}
	for _, b := range badBuckets {
		if isValidBucketName(b) {
			t.Errorf("isValidBucketName(%q) = true, want false", b)
		}
		if gs, err := NewGCSStore(ctx, b); err == nil {
			_ = gs.Close()
			t.Errorf("NewGCSStore(%q) succeeded, want error", b)
		} else if !strings.Contains(err.Error(), "invalid GCS_BUCKET name") {
			t.Errorf("NewGCSStore(%q) err = %v, want invalid GCS_BUCKET name error", b, err)
		}
		badStore := &GCSStore{client: g.client, bucket: b}
		if err := badStore.Put(ctx, KindCovers, "item-r97.bin", []byte("dummy-r97-payload"), "application/octet-stream"); err == nil {
			t.Errorf("Put(bucket=%q) succeeded, want error", b)
		}
		if _, _, err := badStore.Get(ctx, KindCovers, "item-r97.bin"); err == nil {
			t.Errorf("Get(bucket=%q) succeeded, want error", b)
		}
		if _, err := badStore.Stat(ctx, KindCovers, "item-r97.bin"); err == nil {
			t.Errorf("Stat(bucket=%q) succeeded, want error", b)
		}
		if rc, _, err := badStore.OpenReader(ctx, KindCovers, "item-r97.bin"); err == nil {
			_ = rc.Close()
			t.Errorf("OpenReader(bucket=%q) succeeded, want error", b)
		}
		if badStore.Exists(ctx, KindCovers, "item-r97.bin") {
			t.Errorf("Exists(bucket=%q) = true, want false", b)
		}
		if err := badStore.Delete(ctx, KindCovers, "item-r97.bin"); err == nil {
			t.Errorf("Delete(bucket=%q) succeeded, want error", b)
		}
	}

	if tr.reqs.Load() != before {
		t.Fatalf("expected 0 HTTP requests for rejected bucket delimiters, got %d", tr.reqs.Load()-before)
	}

	// Standard valid GCS bucket names remain accepted.
	for _, okBucket := range []string{"dummy-bucket-r97", "dummy_bucket.97", "abc"} {
		if !isValidBucketName(okBucket) {
			t.Errorf("isValidBucketName(%q) = false, want true", okBucket)
		}
	}
}

func TestBlobHardenR97_ConcurrentSharedCoversAndBucketValidationRace(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	ls := NewLocalStore(dir)
	g, tr := newTestGCSStore(t)

	const workers = 8
	var wg sync.WaitGroup
	errCh := make(chan error, workers*2)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			tCtx := db.WithUserID(ctx, fmt.Sprintf("tenant-r97-%02d", id))
			name := fmt.Sprintf("shared-r97-%02d.bin", id)
			payload := bytes.Repeat([]byte(fmt.Sprintf("dummy-r97-%02d-", id)), 8)
			badStore := &GCSStore{client: g.client, bucket: "dummy-bucket:action"}
			for i := 0; i < 20; i++ {
				if isValidBucketName("dummy-bucket:action") || isValidBucketName("dummy-bucket=1") {
					errCh <- fmt.Errorf("worker %d: delimiter bucket accepted", id)
					return
				}
				if err := badStore.Put(tCtx, KindSharedCovers, name, payload, "application/octet-stream"); err == nil {
					errCh <- fmt.Errorf("worker %d: invalid bucket Put succeeded", id)
					return
				}
				if err := ls.Put(ctx, KindSharedCovers, name, payload, "application/octet-stream"); err != nil {
					errCh <- fmt.Errorf("worker %d: local Put: %w", id, err)
					return
				}
				if err := g.Put(tCtx, KindSharedCovers, name, payload, "application/octet-stream"); err != nil {
					errCh <- fmt.Errorf("worker %d: gcs Put: %w", id, err)
					return
				}
				meta, err := ls.Stat(ctx, KindSharedCovers, name)
				if err != nil {
					errCh <- fmt.Errorf("worker %d: local Stat: %w", id, err)
					return
				}
				if meta.Size != int64(len(payload)) {
					errCh <- fmt.Errorf("worker %d: local Stat size = %d, want %d", id, meta.Size, len(payload))
					return
				}
				rc, rmeta, err := ls.OpenReader(ctx, KindSharedCovers, name)
				if err != nil {
					errCh <- fmt.Errorf("worker %d: local OpenReader: %w", id, err)
					return
				}
				got, readErr := io.ReadAll(rc)
				_ = rc.Close()
				if readErr != nil || rmeta.Size != int64(len(payload)) || !bytes.Equal(got, payload) {
					errCh <- fmt.Errorf("worker %d: local OpenReader mismatch (size=%d, err=%v)", id, rmeta.Size, readErr)
					return
				}
				if _, err := g.Stat(tCtx, KindSharedCovers, name); err != nil {
					errCh <- fmt.Errorf("worker %d: gcs Stat: %w", id, err)
					return
				}
				if i%3 == 0 {
					_ = ls.Delete(ctx, KindSharedCovers, name)
					_ = g.Delete(tCtx, KindSharedCovers, name)
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
	if tr.reqs.Load() == 0 {
		t.Fatal("expected valid GCS requests to be processed")
	}
}

package blob

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/jpaquay/shelfbox/internal/db"
)

func TestBlobHardenR47_GCSMidFlightContextCancellation(t *testing.T) {
	g, tr := newTestGCSStore(t)
	seed := bytes.Repeat([]byte("blob-r47-seed-"), 8)
	if err := g.Put(context.Background(), KindCovers, "seed-r47.bin", seed, "application/octet-stream"); err != nil {
		t.Fatalf("seed Put: %v", err)
	}

	// Cancel context synchronously inside the transport hook (no sleeps/timers).
	var cancelFn context.CancelFunc
	tr.beforeRoundTrip = func(req *http.Request) (*http.Response, error) {
		if cancelFn != nil {
			cancelFn()
		}
		if err := req.Context().Err(); err != nil {
			return nil, err
		}
		return nil, nil
	}
	defer func() { tr.beforeRoundTrip = nil }()

	t.Run("Put does not commit object when canceled mid-flight", func(t *testing.T) {
		ctx, cancel := context.WithCancel(db.WithUserID(context.Background(), "tenant-r47-cancel"))
		cancelFn = cancel
		if err := g.Put(ctx, KindCovers, "aborted-r47.bin", seed, "application/octet-stream"); err == nil {
			t.Fatal("expected Put error on mid-flight cancel")
		}
		cancelFn = nil
		if _, ok := tr.getObject("users/tenant-r47-cancel/covers/aborted-r47.bin"); ok {
			t.Fatal("canceled Put must not commit object")
		}
	})

	t.Run("Get returns error when canceled mid-flight", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancelFn = cancel
		if _, _, err := g.Get(ctx, KindCovers, "seed-r47.bin"); err == nil {
			t.Fatal("expected Get error on mid-flight cancel")
		}
	})

	t.Run("Stat returns error when canceled mid-flight", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancelFn = cancel
		if _, err := g.Stat(ctx, KindCovers, "seed-r47.bin"); err == nil {
			t.Fatal("expected Stat error on mid-flight cancel")
		}
	})

	t.Run("OpenReader returns error when canceled mid-flight", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancelFn = cancel
		if rc, _, err := g.OpenReader(ctx, KindCovers, "seed-r47.bin"); err == nil {
			_ = rc.Close()
			t.Fatal("expected OpenReader error on mid-flight cancel")
		}
	})

	t.Run("Exists returns false when canceled mid-flight", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancelFn = cancel
		if g.Exists(ctx, KindCovers, "seed-r47.bin") {
			t.Fatal("expected Exists=false on mid-flight cancel")
		}
	})

	t.Run("Delete returns error and preserves object when canceled mid-flight", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancelFn = cancel
		if err := g.Delete(ctx, KindCovers, "seed-r47.bin"); err == nil {
			t.Fatal("expected Delete error on mid-flight cancel")
		}
		cancelFn = nil
		if !g.Exists(context.Background(), KindCovers, "seed-r47.bin") {
			t.Fatal("expected seed object to remain after canceled Delete")
		}
	})
}

func TestBlobHardenR47_LocalAndGCSNilReceiverAndConcurrentRace(t *testing.T) {
	var nilLocal *LocalStore
	ctx := context.Background()
	payload := bytes.Repeat([]byte("r47-data-"), 12)

	if err := nilLocal.Put(ctx, KindCovers, "a.bin", payload, "application/octet-stream"); err == nil {
		t.Fatal("expected nil LocalStore.Put error")
	}
	if _, _, err := nilLocal.Get(ctx, KindCovers, "a.bin"); err == nil {
		t.Fatal("expected nil LocalStore.Get error")
	}
	if _, err := nilLocal.Stat(ctx, KindCovers, "a.bin"); err == nil {
		t.Fatal("expected nil LocalStore.Stat error")
	}
	if _, _, err := nilLocal.OpenReader(ctx, KindCovers, "a.bin"); err == nil {
		t.Fatal("expected nil LocalStore.OpenReader error")
	}
	if nilLocal.Exists(ctx, KindCovers, "a.bin") {
		t.Fatal("expected nil LocalStore.Exists=false")
	}
	if err := nilLocal.Delete(ctx, KindCovers, "a.bin"); err == nil {
		t.Fatal("expected nil LocalStore.Delete error")
	}
	if err := nilLocal.Close(); err != nil {
		t.Fatalf("expected nil LocalStore.Close=nil, got %v", err)
	}

	rootDir := t.TempDir()
	ls := NewLocalStore(rootDir)
	g, tr := newTestGCSStore(t)
	g.RequireTenantUID = true

	// RequireTenantUID blocks default/empty user IDs for non-shared kinds.
	if err := g.Put(ctx, KindCovers, "missing-tenant.bin", payload, "application/octet-stream"); err == nil {
		t.Fatal("expected tenant uid error when RequireTenantUID is true")
	}
	// Shared covers remain accessible when RequireTenantUID is true.
	if err := g.Put(ctx, KindSharedCovers, "shared-r47.bin", payload, "application/octet-stream"); err != nil {
		t.Fatalf("shared Put failed with RequireTenantUID: %v", err)
	}

	const workers = 12
	const iters = 12
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	var wg sync.WaitGroup
	errCh := make(chan error, workers*2)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			uid := fmt.Sprintf("tenant-r47-%02d", id)
			tctx := db.WithUserID(ctx, uid)
			name := fmt.Sprintf("file-%02d.bin", id)
			data := bytes.Repeat([]byte{byte('a' + (id % 26))}, 96+id)

			for i := 0; i < iters; i++ {
				if err := ls.Put(tctx, KindSharedCovers, name, data, "application/octet-stream"); err != nil {
					errCh <- fmt.Errorf("local Put: %w", err)
					return
				}
				if err := ls.Put(canceledCtx, KindSharedCovers, name, data, "application/octet-stream"); !errors.Is(err, context.Canceled) {
					errCh <- fmt.Errorf("local Put canceled: got %v", err)
					return
				}
				rc, meta, err := ls.OpenReader(tctx, KindSharedCovers, name)
				if err != nil {
					errCh <- fmt.Errorf("local OpenReader: %w", err)
					return
				}
				got, rErr := io.ReadAll(rc)
				_ = rc.Close()
				if rErr != nil || meta.Size != int64(len(data)) || !bytes.Equal(got, data) {
					errCh <- fmt.Errorf("local stream mismatch: size=%d len=%d err=%v", meta.Size, len(got), rErr)
					return
				}

				if err := g.Put(tctx, KindCovers, name, data, "application/octet-stream"); err != nil {
					errCh <- fmt.Errorf("gcs Put: %w", err)
					return
				}
				if _, err := g.Stat(tctx, KindCovers, name); err != nil {
					errCh <- fmt.Errorf("gcs Stat: %w", err)
					return
				}
				if g.Exists(canceledCtx, KindCovers, name) {
					errCh <- errors.New("gcs Exists with canceled context returned true")
					return
				}
				if i%3 == 0 {
					if err := ls.Delete(tctx, KindSharedCovers, name); err != nil {
						errCh <- fmt.Errorf("local Delete: %w", err)
						return
					}
					if err := g.Delete(tctx, KindCovers, name); err != nil {
						errCh <- fmt.Errorf("gcs Delete: %w", err)
						return
					}
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}

	// Verify shared cover remained isolated and no leftover temp files exist.
	if _, ok := tr.getObject("shared/covers/shared-r47.bin"); !ok {
		t.Fatal("missing shared cover object after concurrent race test")
	}
	entries, err := os.ReadDir(filepath.Join(rootDir, "shared", "covers"))
	if err != nil {
		t.Fatalf("ReadDir shared/covers: %v", err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Fatalf("leftover temp file in shared/covers: %s", e.Name())
		}
	}
}

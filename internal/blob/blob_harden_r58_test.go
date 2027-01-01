package blob

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jpaquay/shelfbox/internal/db"
)

type r58CountingReader struct {
	data  []byte
	off   int
	calls atomic.Int64
}

func (r *r58CountingReader) Read(p []byte) (int, error) {
	r.calls.Add(1)
	if r.off >= len(r.data) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.off:])
	r.off += n
	return n, nil
}

func TestBlobHardenR58_BoundedReadCloserStickyOverflow(t *testing.T) {
	src := &r58CountingReader{data: []byte("abcdefg")}
	var closed atomic.Bool
	brc := &boundedReadCloser{
		r:         src,
		c:         r58CloseFunc(func() error { closed.Store(true); return nil }),
		remaining: 6,
		errMsg:    "blob limit exceeded",
	}

	buf := make([]byte, 6)
	n, err := brc.Read(buf)
	if err != nil || n != 6 || string(buf) != "abcdef" {
		t.Fatalf("first Read = (%d, %q, %v), want (6, \"abcdef\", nil)", n, string(buf), err)
	}

	// Probing the 7th byte triggers the overflow error and latches it.
	var probe [4]byte
	n, err = brc.Read(probe[:])
	if n != 0 || err == nil || err.Error() != "blob limit exceeded" {
		t.Fatalf("overflow Read = (%d, %v), want (0, \"blob limit exceeded\")", n, err)
	}
	callsAfterOverflow := src.calls.Load()

	// Subsequent reads must keep returning the sticky error instead of io.EOF
	// and must not invoke the underlying reader again.
	for i := 0; i < 3; i++ {
		n, err = brc.Read(probe[:])
		if n != 0 || err == nil || err.Error() != "blob limit exceeded" {
			t.Fatalf("repeat Read #%d = (%d, %v), want (0, \"blob limit exceeded\")", i+1, n, err)
		}
	}
	if got := src.calls.Load(); got != callsAfterOverflow {
		t.Fatalf("underlying reader called after sticky overflow: got %d, want %d", got, callsAfterOverflow)
	}

	// Zero-length read remains a no-op.
	if n, err := brc.Read(nil); n != 0 || err != nil {
		t.Fatalf("Read(nil) after overflow = (%d, %v), want (0, nil)", n, err)
	}

	if err := brc.Close(); err != nil || !closed.Load() {
		t.Fatalf("Close() = %v, closed=%v; want nil, true", err, closed.Load())
	}
}

type r58CloseFunc func() error

func (f r58CloseFunc) Close() error { return f() }

func TestBlobHardenR58_LocalStoreGetRejectsOversizedSparseFile(t *testing.T) {
	dir := t.TempDir()
	ls := NewLocalStore(dir)
	ctx := context.Background()

	coversDir := filepath.Join(dir, KindCovers)
	if err := os.MkdirAll(coversDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	sparsePath := filepath.Join(coversDir, "sparse-get-r58.bin")
	f, err := os.Create(sparsePath)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := f.Truncate(maxBlobReadBytes + 1); err != nil {
		_ = f.Close()
		t.Fatalf("Truncate: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if _, _, err := ls.Get(ctx, KindCovers, "sparse-get-r58.bin"); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("Get(sparse oversized) = %v, want size limit error", err)
	}
}

func TestBlobHardenR58_LocalStoreExistsRejectsSymlinkTarget(t *testing.T) {
	dir := t.TempDir()
	ls := NewLocalStore(dir)
	ctx := context.Background()

	payload := bytes.Repeat([]byte("r58-regular-"), 8)
	if err := ls.Put(ctx, KindCovers, "real-r58.bin", payload, "application/octet-stream"); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if !ls.Exists(ctx, KindCovers, "real-r58.bin") {
		t.Fatal("expected real file to exist")
	}

	linkPath := filepath.Join(dir, KindCovers, "link-r58.bin")
	if err := os.Symlink("real-r58.bin", linkPath); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if ls.Exists(ctx, KindCovers, "link-r58.bin") {
		t.Fatal("Exists must return false for symlink final component")
	}
}

func TestBlobHardenR58_GCSStoreStatSizeCapAndContentTypeTrim(t *testing.T) {
	g, tr := newTestGCSStore(t)
	ctx := context.Background()

	tr.setObject("covers/exact-r58.bin", &fakeGCSObject{
		contentType: "  image/png  ",
		etag:        `"etag-r58-exact"`,
		size:        maxBlobReadBytes,
		sizeSet:     true,
	})
	meta, err := g.Stat(ctx, KindCovers, "exact-r58.bin")
	if err != nil {
		t.Fatalf("Stat(exact limit): %v", err)
	}
	if meta.Size != maxBlobReadBytes || meta.ContentType != "image/png" || meta.ETag != "etag-r58-exact" {
		t.Fatalf("Stat(exact limit) = %+v, want size=%d ct=image/png etag=etag-r58-exact", meta, maxBlobReadBytes)
	}

	tr.setObject("covers/over-r58.bin", &fakeGCSObject{
		contentType: "image/jpeg",
		size:        maxBlobReadBytes + 1,
		sizeSet:     true,
	})
	if _, err := g.Stat(ctx, KindCovers, "over-r58.bin"); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("Stat(oversized) = %v, want size limit error", err)
	}

	tr.setObject("covers/ws-ct-r58.bin", &fakeGCSObject{
		contentType: "   \t  ",
		etag:        `"etag-r58-ws"`,
		size:        128,
		sizeSet:     true,
	})
	meta, err = g.Stat(ctx, KindCovers, "ws-ct-r58.bin")
	if err != nil {
		t.Fatalf("Stat(whitespace ct): %v", err)
	}
	if meta.ContentType != "" {
		t.Fatalf("Stat(whitespace ct) ContentType = %q, want empty", meta.ContentType)
	}

	tr.setObject("covers/empty-size-r58.bin", &fakeGCSObject{
		contentType: "application/octet-stream",
		etag:        `"etag-r58-empty"`,
		size:        0,
		sizeSet:     true,
	})
	meta, err = g.Stat(ctx, KindCovers, "empty-size-r58.bin")
	if err != nil || meta.Size != 0 {
		t.Fatalf("Stat(empty size 0) = (%+v, %v), want size=0 nil", meta, err)
	}
}

func TestBlobHardenR58_ConcurrentLocalAndGCSRace(t *testing.T) {
	dir := t.TempDir()
	ls := NewLocalStore(dir)
	g, tr := newTestGCSStore(t)

	tr.setObject("covers/over-race-r58.bin", &fakeGCSObject{
		contentType: "application/octet-stream",
		size:        maxBlobReadBytes + 1,
		sizeSet:     true,
	})

	const workers = 10
	const iters = 10
	var wg sync.WaitGroup
	errCh := make(chan error, workers*2)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			ctx := db.WithUserID(context.Background(), fmt.Sprintf("tenant-r58-%02d", id))
			name := fmt.Sprintf("item-r58-%02d.bin", id)
			payload := bytes.Repeat([]byte(fmt.Sprintf("dummy-blob-r58-%02d-", id)), 8)

			for i := 0; i < iters; i++ {
				if err := ls.Put(ctx, KindCovers, name, payload, "application/octet-stream"); err != nil {
					errCh <- fmt.Errorf("local Put: %w", err)
					return
				}
				if !ls.Exists(ctx, KindCovers, name) {
					errCh <- fmt.Errorf("local Exists returned false for %s", name)
					return
				}
				got, _, err := ls.Get(ctx, KindCovers, name)
				if err != nil || !bytes.Equal(got, payload) {
					errCh <- fmt.Errorf("local Get mismatch: len=%d err=%v", len(got), err)
					return
				}
				if err := g.Put(ctx, KindCovers, name, payload, "  image/png  "); err != nil {
					errCh <- fmt.Errorf("gcs Put: %w", err)
					return
				}
				meta, err := g.Stat(ctx, KindCovers, name)
				if err != nil || meta.ContentType != "image/png" || meta.Size != int64(len(payload)) {
					errCh <- fmt.Errorf("gcs Stat: meta=%+v err=%v", meta, err)
					return
				}
				if _, err := g.Stat(context.Background(), KindCovers, "over-race-r58.bin"); err == nil {
					errCh <- fmt.Errorf("gcs Stat accepted oversized object")
					return
				}
				if i%3 == 0 {
					if err := ls.Delete(ctx, KindCovers, name); err != nil {
						errCh <- fmt.Errorf("local Delete: %w", err)
						return
					}
					if err := g.Delete(ctx, KindCovers, name); err != nil {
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
}

package blob

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/jpaquay/shelfbox/internal/db"
)

type r36FastStreamReader struct {
	remaining int64
	chunk     []byte
	closed    bool
}

func (r *r36FastStreamReader) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, io.EOF
	}
	n := len(p)
	if n > len(r.chunk) {
		n = len(r.chunk)
	}
	if int64(n) > r.remaining {
		n = int(r.remaining)
	}
	copy(p[:n], r.chunk[:n])
	r.remaining -= int64(n)
	return n, nil
}

func (r *r36FastStreamReader) Close() error {
	r.closed = true
	return nil
}

type r36ZeroThenEOFReader struct {
	emittedZero bool
}

func (r *r36ZeroThenEOFReader) Read(_ []byte) (int, error) {
	if !r.emittedZero {
		r.emittedZero = true
		return 0, nil
	}
	return 0, io.EOF
}

func TestLocalStoreHardenR36_StatRejectsOversizedSparseFile(t *testing.T) {
	dir := t.TempDir()
	ls := NewLocalStore(dir)
	ctx := context.Background()

	coversDir := filepath.Join(dir, KindCovers)
	if err := os.MkdirAll(coversDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	sparsePath := filepath.Join(coversDir, "sparse-stat-r36.bin")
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

	if _, err := ls.Stat(ctx, KindCovers, "sparse-stat-r36.bin"); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("expected Stat oversized error, got %v", err)
	}
}

func TestBoundedReadCloserHardenR36(t *testing.T) {
	t.Run("exact limit reads cleanly", func(t *testing.T) {
		src := bytes.NewReader([]byte("abcdef"))
		inner := &r36FastStreamReader{remaining: 0}
		brc := &boundedReadCloser{
			r:         src,
			c:         inner,
			remaining: 6,
			errMsg:    "limit exceeded",
		}
		got, err := io.ReadAll(brc)
		if err != nil || string(got) != "abcdef" {
			t.Fatalf("got (%q, %v), want (\"abcdef\", nil)", string(got), err)
		}
		if err := brc.Close(); err != nil || !inner.closed {
			t.Fatalf("expected Close delegation, err=%v closed=%v", err, inner.closed)
		}
	})

	t.Run("one byte over limit fails with errMsg", func(t *testing.T) {
		src := bytes.NewReader([]byte("abcdefg"))
		brc := &boundedReadCloser{
			r:         src,
			c:         io.NopCloser(nil),
			remaining: 6,
			errMsg:    "limit exceeded",
		}
		_, err := io.ReadAll(brc)
		if err == nil || err.Error() != "limit exceeded" {
			t.Fatalf("got err=%v, want \"limit exceeded\"", err)
		}
	})

	t.Run("zero-length read does not probe", func(t *testing.T) {
		src := bytes.NewReader([]byte("x"))
		brc := &boundedReadCloser{
			r:         src,
			c:         io.NopCloser(nil),
			remaining: 0,
			errMsg:    "limit exceeded",
		}
		n, err := brc.Read(nil)
		if n != 0 || err != nil {
			t.Fatalf("Read(nil) = (%d, %v), want (0, nil)", n, err)
		}
		n, err = brc.Read([]byte{})
		if n != 0 || err != nil {
			t.Fatalf("Read(empty) = (%d, %v), want (0, nil)", n, err)
		}
	})

	t.Run("preserves zero-nil read at boundary", func(t *testing.T) {
		brc := &boundedReadCloser{
			r:         &r36ZeroThenEOFReader{},
			c:         io.NopCloser(nil),
			remaining: 0,
			errMsg:    "limit exceeded",
		}
		var buf [1]byte
		n, err := brc.Read(buf[:])
		if n != 0 || err != nil {
			t.Fatalf("first Read = (%d, %v), want (0, nil)", n, err)
		}
		n, err = brc.Read(buf[:])
		if n != 0 || !errors.Is(err, io.EOF) {
			t.Fatalf("second Read = (%d, %v), want (0, io.EOF)", n, err)
		}
	})
}

func TestGCSStoreHardenR36_NilContextAndNilReceiverNoPanic(t *testing.T) {
	var nilStore *GCSStore
	if _, err := nilStore.objectKey(nil, KindCovers, "a.jpg"); err == nil { //nolint:staticcheck // intentionally testing nil context
		t.Fatal("expected error from nil GCSStore.objectKey")
	}

	if g, err := NewGCSStore(nil, "ab"); err == nil || g != nil { //nolint:staticcheck // intentionally testing nil context
		t.Fatalf("expected invalid bucket error with nil ctx, got (%v, %v)", g, err)
	}

	g, _ := newTestGCSStore(t)
	payload := bytes.Repeat([]byte("r36-nil-ctx-"), 8)
	if err := g.Put(nil, KindCovers, "nil-ctx.bin", payload, "application/octet-stream"); err != nil { //nolint:staticcheck
		t.Fatalf("Put(nil ctx): %v", err)
	}
	if !g.Exists(nil, KindCovers, "nil-ctx.bin") { //nolint:staticcheck
		t.Fatal("Exists(nil ctx) = false, want true")
	}
	meta, err := g.Stat(nil, KindCovers, "nil-ctx.bin") //nolint:staticcheck
	if err != nil || meta.Size != int64(len(payload)) {
		t.Fatalf("Stat(nil ctx): meta=%+v err=%v", meta, err)
	}
	got, _, err := g.Get(nil, KindCovers, "nil-ctx.bin") //nolint:staticcheck
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("Get(nil ctx): len=%d err=%v", len(got), err)
	}
	rc, rmeta, err := g.OpenReader(nil, KindCovers, "nil-ctx.bin") //nolint:staticcheck
	if err != nil {
		t.Fatalf("OpenReader(nil ctx): %v", err)
	}
	streamed, readErr := io.ReadAll(rc)
	_ = rc.Close()
	if readErr != nil || rmeta.Size != int64(len(payload)) || !bytes.Equal(streamed, payload) {
		t.Fatalf("OpenReader(nil ctx) stream mismatch: len=%d meta=%+v err=%v", len(streamed), rmeta, readErr)
	}
	if err := g.Delete(nil, KindCovers, "nil-ctx.bin"); err != nil { //nolint:staticcheck
		t.Fatalf("Delete(nil ctx): %v", err)
	}
}

func TestGCSStoreHardenR36_OpenReaderRejectsDeceptiveOversizedStream(t *testing.T) {
	g, tr := newTestGCSStore(t)
	ctx := context.Background()
	chunk := bytes.Repeat([]byte("Z"), 64*1024)

	for _, ct := range []string{"application/octet-stream", ""} {
		tr.customReadBody = func(string) (io.ReadCloser, int64, string) {
			return &r36FastStreamReader{remaining: maxBlobReadBytes + 1, chunk: chunk}, -1, ct
		}
		rc, _, err := g.OpenReader(ctx, KindCovers, "deceptive-r36.bin")
		if err != nil {
			t.Fatalf("OpenReader(ct=%q) open error: %v", ct, err)
		}
		_, readErr := io.Copy(io.Discard, rc)
		_ = rc.Close()
		if readErr == nil || !strings.Contains(readErr.Error(), "exceeds") {
			t.Fatalf("OpenReader(ct=%q) expected size limit error on deceptive stream, got %v", ct, readErr)
		}
	}

	// Exact maxBlobReadBytes with unknown size (-1) succeeds cleanly.
	tr.customReadBody = func(string) (io.ReadCloser, int64, string) {
		return &r36FastStreamReader{remaining: maxBlobReadBytes, chunk: chunk}, -1, ""
	}
	rc, _, err := g.OpenReader(ctx, KindCovers, "exact-limit-r36.bin")
	if err != nil {
		t.Fatalf("OpenReader exact limit open error: %v", err)
	}
	n, readErr := io.Copy(io.Discard, rc)
	_ = rc.Close()
	if readErr != nil || n != maxBlobReadBytes {
		t.Fatalf("OpenReader exact limit: got n=%d err=%v, want (%d, nil)", n, readErr, maxBlobReadBytes)
	}
}

func TestBlobHardenR36_ConcurrentNilContextAndBoundedReadsRace(t *testing.T) {
	ls := NewLocalStore(t.TempDir())
	g, _ := newTestGCSStore(t)
	payload := bytes.Repeat([]byte("race-r36-"), 16)

	var wg sync.WaitGroup
	errCh := make(chan error, 32)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			name := fmt.Sprintf("r36-%d.bin", id)
			var ctx context.Context
			if id%2 == 1 {
				ctx = db.WithUserID(context.Background(), fmt.Sprintf("tenant-r36-%d", id))
			}

			for n := 0; n < 8; n++ {
				if err := ls.Put(ctx, KindCovers, name, payload, "application/octet-stream"); err != nil {
					errCh <- fmt.Errorf("local Put: %w", err)
					return
				}
				if _, err := ls.Stat(ctx, KindCovers, name); err != nil {
					errCh <- fmt.Errorf("local Stat: %w", err)
					return
				}
				if rc, _, err := ls.OpenReader(ctx, KindCovers, name); err != nil {
					errCh <- fmt.Errorf("local OpenReader: %w", err)
					return
				} else {
					data, rErr := io.ReadAll(rc)
					_ = rc.Close()
					if rErr != nil || !bytes.Equal(data, payload) {
						errCh <- fmt.Errorf("local stream mismatch: len=%d err=%v", len(data), rErr)
						return
					}
				}
				_ = ls.Exists(ctx, KindCovers, name)
				if err := ls.Delete(ctx, KindCovers, name); err != nil {
					errCh <- fmt.Errorf("local Delete: %w", err)
					return
				}

				if err := g.Put(ctx, KindCovers, name, payload, "application/octet-stream"); err != nil {
					errCh <- fmt.Errorf("gcs Put: %w", err)
					return
				}
				if _, err := g.Stat(ctx, KindCovers, name); err != nil {
					errCh <- fmt.Errorf("gcs Stat: %w", err)
					return
				}
				if rc, _, err := g.OpenReader(ctx, KindCovers, name); err != nil {
					errCh <- fmt.Errorf("gcs OpenReader: %w", err)
					return
				} else {
					data, rErr := io.ReadAll(rc)
					_ = rc.Close()
					if rErr != nil || !bytes.Equal(data, payload) {
						errCh <- fmt.Errorf("gcs stream mismatch: len=%d err=%v", len(data), rErr)
						return
					}
				}
				_ = g.Exists(ctx, KindCovers, name)
				if err := g.Delete(ctx, KindCovers, name); err != nil {
					errCh <- fmt.Errorf("gcs Delete: %w", err)
					return
				}
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}

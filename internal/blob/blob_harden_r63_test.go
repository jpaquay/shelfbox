package blob

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jpaquay/shelfbox/internal/db"
)

type r63ReadCountCloser struct {
	data      []byte
	off       int
	postEOF   atomic.Int64
	eofIssued bool
}

func (r *r63ReadCountCloser) Read(p []byte) (int, error) {
	if r.eofIssued {
		r.postEOF.Add(1)
		return 0, io.EOF
	}
	if r.off >= len(r.data) {
		r.eofIssued = true
		return 0, io.EOF
	}
	n := copy(p, r.data[r.off:])
	r.off += n
	if r.off >= len(r.data) {
		r.eofIssued = true
		return n, io.EOF
	}
	return n, nil
}

func (r *r63ReadCountCloser) Close() error { return nil }

func TestBlobHardenR63_GCSSanitizeInvalidMetadataContentType(t *testing.T) {
	g, tr := newTestGCSStore(t)
	ctx := context.Background()

	payload := append([]byte("%PDF-1.7\n"), bytes.Repeat([]byte("d"), 80)...)
	wantSniffed := http.DetectContentType(payload)

	badCTs := []string{
		"image/png\r\nX-Injected: 1",
		"image/jpeg\u0085",
		"text/plain\x00",
		"application/octet-stream\u009b[0m",
		strings.Repeat("x", 300),
		"   \t  ",
	}

	for i, badCT := range badCTs {
		name := fmt.Sprintf("badct-r63-%d.pdf", i)
		tr.setObject("covers/"+name, &fakeGCSObject{
			data:        payload,
			contentType: badCT,
			etag:        fmt.Sprintf(`"etag-r63-%d"`, i),
			size:        int64(len(payload)),
			sizeSet:     true,
		})

		meta, err := g.Stat(ctx, KindCovers, name)
		if err != nil {
			t.Fatalf("Stat(%d): %v", i, err)
		}
		if meta.ContentType != "" {
			t.Fatalf("Stat(%q) ContentType = %q, want empty", badCT, meta.ContentType)
		}

		// Use customReadBody because Go's HTTP transport rejects raw CR/LF in response headers.
		ctCopy := badCT
		tr.customReadBody = func(string) (io.ReadCloser, int64, string) {
			return io.NopCloser(bytes.NewReader(payload)), int64(len(payload)), ctCopy
		}

		got, ct, err := g.Get(ctx, KindCovers, name)
		if err != nil {
			t.Fatalf("Get(%q): %v", badCT, err)
		}
		if !bytes.Equal(got, payload) || ct != wantSniffed {
			t.Fatalf("Get(%q) got (len=%d, ct=%q), want (len=%d, ct=%q)", badCT, len(got), ct, len(payload), wantSniffed)
		}

		rc, rmeta, err := g.OpenReader(ctx, KindCovers, name)
		if err != nil {
			t.Fatalf("OpenReader(%q): %v", badCT, err)
		}
		streamed, rErr := io.ReadAll(rc)
		_ = rc.Close()
		if rErr != nil || !bytes.Equal(streamed, payload) || rmeta.ContentType != wantSniffed {
			t.Fatalf("OpenReader(%q) got (len=%d, ct=%q, err=%v), want (len=%d, ct=%q, nil)",
				badCT, len(streamed), rmeta.ContentType, rErr, len(payload), wantSniffed)
		}
	}
	tr.customReadBody = nil

	// Valid content type with surrounding whitespace is still trimmed and preserved.
	if got := sanitizeGCSContentType("  image/webp  "); got != "image/webp" {
		t.Fatalf("sanitizeGCSContentType valid = %q, want image/webp", got)
	}
}

func TestBlobHardenR63_GCSOpenReaderSmallSniffDoesNotReReadPastEOF(t *testing.T) {
	g, tr := newTestGCSStore(t)
	ctx := context.Background()

	small := []byte("dummy-small-r63-payload")
	reader := &r63ReadCountCloser{data: small}
	tr.customReadBody = func(string) (io.ReadCloser, int64, string) {
		return reader, int64(len(small)), ""
	}
	defer func() { tr.customReadBody = nil }()

	rc, meta, err := g.OpenReader(ctx, KindCovers, "small-r63.txt")
	if err != nil {
		t.Fatalf("OpenReader: %v", err)
	}
	got, rErr := io.ReadAll(rc)
	if rErr != nil {
		_ = rc.Close()
		t.Fatalf("ReadAll: %v", rErr)
	}
	if err := rc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !bytes.Equal(got, small) || meta.Size != int64(len(small)) {
		t.Fatalf("got len=%d meta.Size=%d, want %d", len(got), meta.Size, len(small))
	}
	if n := reader.postEOF.Load(); n != 0 {
		t.Fatalf("expected 0 reads after EOF during sniffed OpenReader drain, got %d", n)
	}
}

func TestBlobHardenR63_ConcurrentLocalAndGCSMixedRace(t *testing.T) {
	ls := NewLocalStore(t.TempDir())
	g, _ := newTestGCSStore(t)
	kinds := []string{KindCovers, KindSharedCovers, KindScans}

	const workers = 8
	const iters = 10
	var wg sync.WaitGroup
	errCh := make(chan error, workers*2)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			kind := kinds[id%len(kinds)]
			ctx := db.WithUserID(context.Background(), fmt.Sprintf("tenant-r63-%02d", id))
			name := fmt.Sprintf("blob-r63-%02d.bin", id)
			payload := bytes.Repeat([]byte(fmt.Sprintf("dummy-r63-%02d-", id)), 8)

			for i := 0; i < iters; i++ {
				if err := ls.Put(ctx, kind, name, payload, "application/octet-stream"); err != nil {
					errCh <- fmt.Errorf("local Put: %w", err)
					return
				}
				if got, _, err := ls.Get(ctx, kind, name); err != nil || !bytes.Equal(got, payload) {
					errCh <- fmt.Errorf("local Get mismatch: len=%d err=%v", len(got), err)
					return
				}
				if err := g.Put(ctx, kind, name, payload, "  image/png  "); err != nil {
					errCh <- fmt.Errorf("gcs Put: %w", err)
					return
				}
				if meta, err := g.Stat(ctx, kind, name); err != nil || meta.ContentType != "image/png" {
					errCh <- fmt.Errorf("gcs Stat: meta=%+v err=%v", meta, err)
					return
				}
				if rc, _, err := ls.OpenReader(ctx, kind, name); err == nil {
					b, rErr := io.ReadAll(rc)
					_ = rc.Close()
					if rErr != nil || !bytes.Equal(b, payload) {
						errCh <- fmt.Errorf("local OpenReader mismatch: len=%d err=%v", len(b), rErr)
						return
					}
				} else {
					errCh <- fmt.Errorf("local OpenReader: %w", err)
					return
				}
				if i%3 == 0 {
					if err := ls.Delete(ctx, kind, name); err != nil {
						errCh <- fmt.Errorf("local Delete: %w", err)
						return
					}
					if err := g.Delete(ctx, kind, name); err != nil {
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

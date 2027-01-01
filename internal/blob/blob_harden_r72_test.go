package blob

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

type r72ExactEOFReader struct {
	data  []byte
	off   int
	calls atomic.Int64
}

func (r *r72ExactEOFReader) Read(p []byte) (int, error) {
	r.calls.Add(1)
	if r.off >= len(r.data) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.off:])
	r.off += n
	if r.off >= len(r.data) {
		return n, io.EOF
	}
	return n, nil
}

func TestBlobHardenR72_NewGCSStoreRejectsControlCharsBeforeTrim(t *testing.T) {
	ctx := context.Background()

	// Control characters surrounding an otherwise valid bucket name must be rejected
	// rather than silently stripped by strings.TrimSpace.
	badBuckets := []string{
		"dummy-bucket-r72\n",
		"dummy-bucket-r72\r\n",
		"\tdummy-bucket-r72",
		"dummy-bucket-r72\u0085",
		"\u009bdummy-bucket-r72",
		"dummy-bucket-r72\x00",
	}
	for _, name := range badBuckets {
		g, err := NewGCSStore(ctx, name)
		if err == nil || !strings.Contains(err.Error(), "invalid GCS_BUCKET name") {
			if g != nil {
				_ = g.Close()
			}
			t.Errorf("NewGCSStore(%q) = (%v, %v), want invalid GCS_BUCKET name error", name, g, err)
		}
	}

	// Whitespace-only inputs keep returning GCS_BUCKET is required.
	for _, name := range []string{"", "   ", "\t\n"} {
		g, err := NewGCSStore(ctx, name)
		if err == nil || !strings.Contains(err.Error(), "GCS_BUCKET is required") {
			if g != nil {
				_ = g.Close()
			}
			t.Errorf("NewGCSStore(%q) = (%v, %v), want GCS_BUCKET is required error", name, g, err)
		}
	}

	// Plain surrounding spaces remain trimmed and accepted offline with emulator host.
	t.Setenv("STORAGE_EMULATOR_HOST", "http://127.0.0.1:1")
	g, err := NewGCSStore(ctx, "  dummy-bucket-r72  ")
	if err != nil {
		t.Fatalf("NewGCSStore(trimmed spaces): %v", err)
	}
	defer func() {
		if err := g.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()
	if g.bucket != "dummy-bucket-r72" {
		t.Fatalf("bucket = %q, want %q", g.bucket, "dummy-bucket-r72")
	}
}

func TestBlobHardenR72_BoundedReadCloserLatchesExactLimitEOF(t *testing.T) {
	src := &r72ExactEOFReader{data: []byte("dummy6")}
	brc := &boundedReadCloser{
		r:         src,
		c:         r58CloseFunc(func() error { return nil }),
		remaining: 6,
		errMsg:    "blob limit exceeded",
	}

	buf := make([]byte, 8)
	n, err := brc.Read(buf)
	if n != 6 || err != io.EOF || string(buf[:n]) != "dummy6" {
		t.Fatalf("first Read = (%d, %q, %v), want (6, \"dummy6\", io.EOF)", n, string(buf[:n]), err)
	}
	callsAtEOF := src.calls.Load()

	// Subsequent reads after exact-limit EOF must return io.EOF without re-probing src.
	for i := 0; i < 3; i++ {
		n, err = brc.Read(buf)
		if n != 0 || err != io.EOF {
			t.Fatalf("repeat Read #%d = (%d, %v), want (0, io.EOF)", i+1, n, err)
		}
	}
	if got := src.calls.Load(); got != callsAtEOF {
		t.Fatalf("underlying reader called after latched EOF: got %d, want %d", got, callsAtEOF)
	}
}

func TestBlobHardenR72_ConcurrentBoundedReaderAndBucketValidationRace(t *testing.T) {
	ctx := context.Background()
	var wg sync.WaitGroup
	errCh := make(chan error, 8)

	for w := 0; w < 6; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			payload := []byte(fmt.Sprintf("r72-%02d", id))
			for i := 0; i < 30; i++ {
				if _, err := NewGCSStore(ctx, "bucket-r72\u0085"); err == nil {
					errCh <- fmt.Errorf("worker %d: expected control-char bucket rejection", id)
					return
				}
				src := &r72ExactEOFReader{data: payload}
				brc := &boundedReadCloser{
					r:         src,
					c:         r58CloseFunc(func() error { return nil }),
					remaining: int64(len(payload)),
					errMsg:    "limit exceeded",
				}
				buf := make([]byte, len(payload))
				if n, err := brc.Read(buf); n != len(payload) || err != io.EOF {
					errCh <- fmt.Errorf("worker %d: Read = (%d, %v)", id, n, err)
					return
				}
				calls := src.calls.Load()
				if n, err := brc.Read(buf); n != 0 || err != io.EOF || src.calls.Load() != calls {
					errCh <- fmt.Errorf("worker %d: post-EOF Read = (%d, %v, calls=%d/%d)", id, n, err, src.calls.Load(), calls)
					return
				}
				_ = brc.Close()
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}

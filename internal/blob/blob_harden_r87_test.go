package blob

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"strings"
	"sync"
	"testing"
)

func TestBlobHardenR87_GCSGetAndOpenReaderRejectInvalidNegativeSizes(t *testing.T) {
	ctx := context.Background()
	g, tr := newTestGCSStore(t)
	payload := append([]byte("%PDF-1.7\n"), bytes.Repeat([]byte("r87-"), 24)...)

	// Unknown-length sentinel (-1) must remain accepted for Get and OpenReader.
	tr.customReadBody = func(string) (io.ReadCloser, int64, string) {
		return io.NopCloser(bytes.NewReader(payload)), -1, "application/pdf"
	}
	defer func() { tr.customReadBody = nil }()

	got, ct, err := g.Get(ctx, KindCovers, "unknown-len-r87.pdf")
	if err != nil || ct != "application/pdf" || !bytes.Equal(got, payload) {
		t.Fatalf("Get(size=-1) = (len=%d, ct=%q, err=%v), want (len=%d, application/pdf, nil)", len(got), ct, err, len(payload))
	}
	rc, meta, err := g.OpenReader(ctx, KindCovers, "unknown-len-r87.pdf")
	if err != nil {
		t.Fatalf("OpenReader(size=-1): %v", err)
	}
	streamed, readErr := io.ReadAll(rc)
	_ = rc.Close()
	if readErr != nil || meta.Size != -1 || !bytes.Equal(streamed, payload) {
		t.Fatalf("OpenReader(size=-1) body = (len=%d, metaSize=%d, err=%v), want (len=%d, -1, nil)", len(streamed), meta.Size, readErr, len(payload))
	}

	// Any negative size strictly less than -1 must fail closed and close the stream.
	for _, badSize := range []int64{-2, -42, math.MinInt64} {
		closed := false
		tr.customReadBody = func(string) (io.ReadCloser, int64, string) {
			return &r87TrackCloseReader{
				Reader:  bytes.NewReader(payload),
				onClose: func() { closed = true },
			}, badSize, "application/pdf"
		}
		if _, _, err := g.Get(ctx, KindCovers, "bad-neg-r87.pdf"); err == nil || !strings.Contains(err.Error(), "size") {
			t.Errorf("Get(size=%d) = %v, want invalid size error", badSize, err)
		}
		if !closed {
			t.Errorf("Get(size=%d) did not close response body", badSize)
		}

		closed = false
		if rc, _, err := g.OpenReader(ctx, KindCovers, "bad-neg-r87.pdf"); err == nil || !strings.Contains(err.Error(), "size") {
			if rc != nil {
				_ = rc.Close()
			}
			t.Errorf("OpenReader(size=%d) = %v, want invalid size error", badSize, err)
		}
		if !closed {
			t.Errorf("OpenReader(size=%d) did not close response body", badSize)
		}
	}
}

type r87TrackCloseReader struct {
	io.Reader
	onClose func()
}

func (r *r87TrackCloseReader) Close() error {
	if r.onClose != nil {
		r.onClose()
	}
	return nil
}

func TestBlobHardenR87_GCSStoreRejectsInvalidBucketOnOperations(t *testing.T) {
	ctx := context.Background()
	validStore, tr := newTestGCSStore(t)
	payload := bytes.Repeat([]byte("dummy-r87-"), 8)
	before := tr.reqs.Load()

	badBuckets := []string{
		"",
		"ab",
		"bad/bucket",
		"bad..bucket",
		"bucket\n",
		"bucket\u202e",
		"bucket with space",
	}
	for _, b := range badBuckets {
		g := &GCSStore{client: validStore.client, bucket: b}
		if _, err := g.objectKey(ctx, KindCovers, "item-r87.bin"); err == nil || !strings.Contains(err.Error(), "invalid GCS_BUCKET name") {
			t.Errorf("objectKey(bucket=%q) = %v, want invalid GCS_BUCKET name error", b, err)
		}
		if err := g.Put(ctx, KindCovers, "item-r87.bin", payload, "application/octet-stream"); err == nil || !strings.Contains(err.Error(), "invalid GCS_BUCKET name") {
			t.Errorf("Put(bucket=%q) = %v, want invalid GCS_BUCKET name error", b, err)
		}
		if _, _, err := g.Get(ctx, KindCovers, "item-r87.bin"); err == nil || !strings.Contains(err.Error(), "invalid GCS_BUCKET name") {
			t.Errorf("Get(bucket=%q) = %v, want invalid GCS_BUCKET name error", b, err)
		}
		if _, err := g.Stat(ctx, KindCovers, "item-r87.bin"); err == nil || !strings.Contains(err.Error(), "invalid GCS_BUCKET name") {
			t.Errorf("Stat(bucket=%q) = %v, want invalid GCS_BUCKET name error", b, err)
		}
		if _, _, err := g.OpenReader(ctx, KindCovers, "item-r87.bin"); err == nil || !strings.Contains(err.Error(), "invalid GCS_BUCKET name") {
			t.Errorf("OpenReader(bucket=%q) = %v, want invalid GCS_BUCKET name error", b, err)
		}
		if g.Exists(ctx, KindCovers, "item-r87.bin") {
			t.Errorf("Exists(bucket=%q) = true, want false", b)
		}
		if err := g.Delete(ctx, KindCovers, "item-r87.bin"); err == nil || !strings.Contains(err.Error(), "invalid GCS_BUCKET name") {
			t.Errorf("Delete(bucket=%q) = %v, want invalid GCS_BUCKET name error", b, err)
		}
	}

	if tr.reqs.Load() != before {
		t.Fatalf("expected 0 HTTP requests for invalid buckets, got %d", tr.reqs.Load()-before)
	}
}

func TestBlobHardenR87_SanitizeGCSETagRejectsDelimitersAndNonASCII(t *testing.T) {
	badETags := []string{
		`"etag,r87"`,
		`"etag;r87"`,
		`etag,injected`,
		`etag;param=1`,
		`"etag-é-r87"`,
		"\"etag-\u200c-r87\"",
		"\"etag-\u007f\"",
	}
	for _, raw := range badETags {
		if got := sanitizeGCSETag(raw); got != "" {
			t.Errorf("sanitizeGCSETag(%q) = %q, want empty", raw, got)
		}
	}

	validETags := map[string]string{
		`"deadbeef0123"`:     "deadbeef0123",
		`  "AbC123+/=="  `:   "AbC123+/==",
		"plain-etag-r87_0.1": "plain-etag-r87_0.1",
	}
	for raw, want := range validETags {
		if got := sanitizeGCSETag(raw); got != want {
			t.Errorf("sanitizeGCSETag(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestBlobHardenR87_ConcurrentGCSHardeningRace(t *testing.T) {
	ctx := context.Background()
	g, tr := newTestGCSStore(t)
	badStore := &GCSStore{client: g.client, bucket: "bad/bucket-r87"}

	const workers = 8
	var wg sync.WaitGroup
	errCh := make(chan error, workers*2)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			name := fmt.Sprintf("item-r87-%02d.bin", id)
			payload := bytes.Repeat([]byte(fmt.Sprintf("dummy-r87-%02d-", id)), 8)
			for i := 0; i < 20; i++ {
				if err := badStore.Put(ctx, KindCovers, name, payload, "application/octet-stream"); err == nil {
					errCh <- fmt.Errorf("worker %d: invalid bucket Put accepted", id)
					return
				}
				if got := sanitizeGCSETag(`"a,b;c"`); got != "" {
					errCh <- fmt.Errorf("worker %d: delimiter etag accepted: %q", id, got)
					return
				}
				if err := g.Put(ctx, KindCovers, name, payload, "application/octet-stream"); err != nil {
					errCh <- fmt.Errorf("worker %d: Put: %w", id, err)
					return
				}
				if _, _, err := g.Get(ctx, KindCovers, name); err != nil {
					errCh <- fmt.Errorf("worker %d: Get: %w", id, err)
					return
				}
				if i%3 == 0 {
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
	if tr.reqs.Load() == 0 {
		t.Fatal("expected valid GCS requests to be processed")
	}
}

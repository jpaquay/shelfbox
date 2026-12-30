package blob

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestLocalStoreContextCancellationAndOpenReaderLimit(t *testing.T) {
	dir := t.TempDir()
	ls := NewLocalStore(dir)
	ctx := context.Background()

	payload := []byte(strings.Repeat("cover-bytes-", 10))
	if err := ls.Put(ctx, KindCovers, "existing.jpg", payload, "image/jpeg"); err != nil {
		t.Fatalf("seed Put: %v", err)
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()

	if err := ls.Put(canceled, KindCovers, "should-not-exist.jpg", payload, "image/jpeg"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Put canceled: got %v, want context.Canceled", err)
	}
	if ls.Exists(ctx, KindCovers, "should-not-exist.jpg") {
		t.Fatal("Put with canceled context should not persist blob")
	}
	if _, _, err := ls.Get(canceled, KindCovers, "existing.jpg"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Get canceled: got %v, want context.Canceled", err)
	}
	if _, err := ls.Stat(canceled, KindCovers, "existing.jpg"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Stat canceled: got %v, want context.Canceled", err)
	}
	if _, _, err := ls.OpenReader(canceled, KindCovers, "existing.jpg"); !errors.Is(err, context.Canceled) {
		t.Fatalf("OpenReader canceled: got %v, want context.Canceled", err)
	}
	if ls.Exists(canceled, KindCovers, "existing.jpg") {
		t.Fatal("Exists canceled: expected false")
	}
	if err := ls.Delete(canceled, KindCovers, "existing.jpg"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Delete canceled: got %v, want context.Canceled", err)
	}
	if !ls.Exists(ctx, KindCovers, "existing.jpg") {
		t.Fatal("Delete with canceled context should not remove blob")
	}

	// OpenReader rejects sparse files exceeding maxBlobReadBytes without buffering.
	bigPath := filepath.Join(dir, KindCovers, "sparse-big.bin")
	f, err := os.Create(bigPath)
	if err != nil {
		t.Fatalf("create sparse file: %v", err)
	}
	if err := f.Truncate(maxBlobReadBytes + 1); err != nil {
		_ = f.Close()
		t.Fatalf("truncate sparse file: %v", err)
	}
	_ = f.Close()

	if _, _, err := ls.OpenReader(ctx, KindCovers, "sparse-big.bin"); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("expected OpenReader size limit error, got %v", err)
	}

	// Invalid raw UTF-8 rejected in validateKindAndBase.
	if _, _, err := validateKindAndBase(KindCovers, "bad\xffname.jpg"); err == nil {
		t.Fatal("expected invalid UTF-8 filename rejection")
	}
}

func TestLocalStoreConcurrentMixedCancellationRace(t *testing.T) {
	ls := NewLocalStore(t.TempDir())
	activeCtx := context.Background()
	canceledCtx, cancel := context.WithCancel(activeCtx)
	cancel()

	data := []byte(strings.Repeat("x", 128))
	var wg sync.WaitGroup
	for g := 0; g < 10; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			name := "item.jpg"
			if id%2 == 0 {
				_ = ls.Put(activeCtx, KindCovers, name, data, "image/jpeg")
				_ = ls.Exists(activeCtx, KindCovers, name)
				if _, err := ls.Stat(activeCtx, KindCovers, name); err == nil {
					if rc, _, rErr := ls.OpenReader(activeCtx, KindCovers, name); rErr == nil {
						_, _ = io.ReadAll(rc)
						_ = rc.Close()
					}
				}
				_ = ls.Delete(activeCtx, KindCovers, name)
			} else {
				_ = ls.Put(canceledCtx, KindCovers, name, data, "image/jpeg")
				_, _, _ = ls.Get(canceledCtx, KindCovers, name)
				_, _ = ls.Stat(canceledCtx, KindCovers, name)
				_, _, _ = ls.OpenReader(canceledCtx, KindCovers, name)
				_ = ls.Exists(canceledCtx, KindCovers, name)
				_ = ls.Delete(canceledCtx, KindCovers, name)
			}
		}(g)
	}
	wg.Wait()
}

func TestGCSStoreContentTypeInjectionAndOpenReaderLimit(t *testing.T) {
	g, tr := newTestGCSStore(t)
	ctx := context.Background()

	before := tr.reqs.Load()
	for _, badCT := range []string{"image/jpeg\r\nX-Injected: 1", "image/png\n", "text/plain\x00", strings.Repeat("a", 300)} {
		if err := g.Put(ctx, KindCovers, "badct.jpg", []byte("data"), badCT); err == nil {
			t.Fatalf("expected Put rejection for bad content type %q", badCT)
		}
	}
	if tr.reqs.Load() != before {
		t.Fatalf("expected 0 HTTP requests on invalid content type")
	}

	// OpenReader rejects oversized objects both with and without ContentType.
	for _, ct := range []string{"application/octet-stream", ""} {
		tr.customReadBody = func(string) (io.ReadCloser, int64, string) {
			return &zeroLimitReader{remaining: maxBlobReadBytes + 1}, maxBlobReadBytes + 1, ct
		}
		if _, _, err := g.OpenReader(ctx, KindCovers, "too-big.bin"); err == nil || !strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("OpenReader(ct=%q): expected size limit error, got %v", ct, err)
		}
	}

	// Get rejects oversized object early based on Attrs.Size.
	tr.customReadBody = func(string) (io.ReadCloser, int64, string) {
		return &zeroLimitReader{remaining: maxBlobReadBytes + 1}, maxBlobReadBytes + 1, "application/octet-stream"
	}
	if _, _, err := g.Get(ctx, KindCovers, "too-big.bin"); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("Get: expected size limit error, got %v", err)
	}
}

package blob

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/jpaquay/shelfbox/internal/db"
)

func TestBlobHardenR77_RejectFormatAndSeparatorRunes(t *testing.T) {
	ctx := context.Background()
	ls := NewLocalStore(t.TempDir())
	g, tr := newTestGCSStore(t)
	before := tr.reqs.Load()

	unsafeRunes := []struct {
		label string
		r     rune
	}{
		{"zwsp", '\u200b'},
		{"rtlo", '\u202e'},
		{"lsep", '\u2028'},
		{"psep", '\u2029'},
		{"bom", '\ufeff'},
		{"lri", '\u2066'},
	}

	payload := bytes.Repeat([]byte("dummy-r77-"), 8)
	for _, tc := range unsafeRunes {
		badName := "cover" + string(tc.r) + "r77.jpg"
		if _, _, err := validateKindAndBase(KindCovers, badName); err == nil {
			t.Errorf("validateKindAndBase accepted %s filename %q", tc.label, badName)
		}
		if err := ls.Put(ctx, KindCovers, badName, payload, "image/jpeg"); err == nil {
			t.Errorf("LocalStore.Put accepted %s filename %q", tc.label, badName)
		}
		if _, err := g.objectKey(ctx, KindCovers, badName); err == nil {
			t.Errorf("GCSStore.objectKey accepted %s filename %q", tc.label, badName)
		}

		badBucket := "dummy-bucket" + string(tc.r) + "r77"
		if isValidBucketName(badBucket) {
			t.Errorf("isValidBucketName accepted %s bucket %q", tc.label, badBucket)
		}
		if gs, err := NewGCSStore(ctx, badBucket); err == nil {
			_ = gs.Close()
			t.Errorf("NewGCSStore accepted %s bucket %q", tc.label, badBucket)
		}

		badUID := "tenant" + string(tc.r) + "r77"
		if isValidTenantUID(badUID) {
			t.Errorf("isValidTenantUID accepted %s uid %q", tc.label, badUID)
		}
		if _, err := g.objectKey(db.WithUserID(ctx, badUID), KindCovers, "valid-r77.jpg"); err == nil {
			t.Errorf("GCSStore.objectKey accepted %s uid %q", tc.label, badUID)
		}
	}

	if tr.reqs.Load() != before {
		t.Fatalf("expected 0 HTTP requests for rejected format/separator inputs, got %d", tr.reqs.Load()-before)
	}
}

func TestBlobHardenR77_GCSContentTypeRequiresValidMediaType(t *testing.T) {
	ctx := context.Background()
	g, tr := newTestGCSStore(t)
	payload := append([]byte("%PDF-1.7\n"), bytes.Repeat([]byte("x"), 64)...)
	wantSniffed := http.DetectContentType(payload)

	validCTs := []string{
		"image/png",
		"  image/jpeg  ",
		"image/svg+xml",
		"text/plain; charset=utf-8",
		"application/octet-stream",
		"   ",
	}
	for _, ct := range validCTs {
		if !isValidGCSContentType(ct) {
			t.Errorf("isValidGCSContentType(%q) = false, want true", ct)
		}
	}

	badCTs := []string{
		"image/",
		"/png",
		"image/png/extra",
		"image/png, text/html",
		"image/png\u2028",
		"image/png\u2029",
		"image/png\u200b",
		"image/png\ufeff",
		"image/png\u00a0",
		"image png",
		"<script>alert(1)</script>",
		"; charset=utf-8",
	}
	before := tr.reqs.Load()
	for i, badCT := range badCTs {
		if isValidGCSContentType(badCT) {
			t.Errorf("isValidGCSContentType(%q) = true, want false", badCT)
		}
		name := fmt.Sprintf("bad-ct-r77-%d.pdf", i)
		if err := g.Put(ctx, KindCovers, name, payload, badCT); err == nil {
			t.Errorf("GCS Put accepted malformed content type %q", badCT)
		}
	}
	if tr.reqs.Load() != before {
		t.Fatalf("expected 0 HTTP requests on rejected Put content types, got %d", tr.reqs.Load()-before)
	}

	// Metadata sanitization falls back to empty (Stat) and sniffing (Get/OpenReader).
	for i, badCT := range badCTs {
		name := fmt.Sprintf("meta-badct-r77-%d.pdf", i)
		tr.setObject("covers/"+name, &fakeGCSObject{
			data:        payload,
			contentType: badCT,
			etag:        fmt.Sprintf(`"etag-r77-%d"`, i),
			size:        int64(len(payload)),
			sizeSet:     true,
		})
		meta, err := g.Stat(ctx, KindCovers, name)
		if err != nil {
			t.Fatalf("Stat(%q): %v", badCT, err)
		}
		if meta.ContentType != "" {
			t.Fatalf("Stat(%q) ContentType = %q, want empty", badCT, meta.ContentType)
		}

		ctCopy := badCT
		tr.customReadBody = func(string) (io.ReadCloser, int64, string) {
			return io.NopCloser(bytes.NewReader(payload)), int64(len(payload)), ctCopy
		}
		_, gotCT, err := g.Get(ctx, KindCovers, name)
		if err != nil || gotCT != wantSniffed {
			t.Fatalf("Get(%q) got (ct=%q, err=%v), want (%q, nil)", badCT, gotCT, err, wantSniffed)
		}
		rc, rmeta, err := g.OpenReader(ctx, KindCovers, name)
		if err != nil {
			t.Fatalf("OpenReader(%q): %v", badCT, err)
		}
		_, readErr := io.Copy(io.Discard, rc)
		_ = rc.Close()
		if readErr != nil || rmeta.ContentType != wantSniffed {
			t.Fatalf("OpenReader(%q) got (ct=%q, err=%v), want (%q, nil)", badCT, rmeta.ContentType, readErr, wantSniffed)
		}
	}
	tr.customReadBody = nil
}

func TestBlobHardenR77_GCSStatRejectsNegativeSizeAndSanitizesETag(t *testing.T) {
	ctx := context.Background()
	g, tr := newTestGCSStore(t)

	// Negative object size in Stat metadata must fail closed.
	tr.setObject("covers/neg-size-r77.bin", &fakeGCSObject{
		contentType: "application/octet-stream",
		etag:        `"etag-neg-r77"`,
		size:        -42,
		sizeSet:     true,
	})
	if _, err := g.Stat(ctx, KindCovers, "neg-size-r77.bin"); err == nil || !strings.Contains(err.Error(), "size") {
		t.Fatalf("Stat(negative size) = %v, want invalid size error", err)
	}

	// SanitizeETag unit cases.
	badETags := []string{
		"",
		`""`,
		`"`,
		`"""`,
		`"bad"quote"`,
		`"bad\slash"`,
		`"has space"`,
		"\"crlf\"\r\nX-Injected: 1",
		"\"nel\u0085\"",
		"\"lsep\u2028\"",
		"\"zwsp\u200b\"",
		"bad\xffutf8",
		strings.Repeat("e", 257),
	}
	for _, raw := range badETags {
		if got := sanitizeGCSETag(raw); got != "" {
			t.Errorf("sanitizeGCSETag(%q) = %q, want empty", raw, got)
		}
	}
	if got := sanitizeGCSETag(`"clean-etag-r77"`); got != "clean-etag-r77" {
		t.Errorf("sanitizeGCSETag(valid quoted) = %q, want clean-etag-r77", got)
	}
	if got := sanitizeGCSETag("  clean-raw-r77  "); got != "clean-raw-r77" {
		t.Errorf("sanitizeGCSETag(valid raw) = %q, want clean-raw-r77", got)
	}

	// Stat drops unsafe ETag and falls back to Generation when present.
	tr.setObject("covers/bad-etag-r77.bin", &fakeGCSObject{
		contentType: "image/png",
		etag:        "\"bad\"\r\nX-Injected: 1",
		size:        128,
		sizeSet:     true,
	})
	meta, err := g.Stat(ctx, KindCovers, "bad-etag-r77.bin")
	if err != nil {
		t.Fatalf("Stat(bad etag): %v", err)
	}
	if strings.ContainsAny(meta.ETag, "\"\r\n\\ \t") {
		t.Fatalf("Stat(bad etag) leaked unsafe ETag %q", meta.ETag)
	}
}

func TestBlobHardenR77_ConcurrentValidationAndSanitizationRace(t *testing.T) {
	ctx := context.Background()
	ls := NewLocalStore(t.TempDir())
	g, tr := newTestGCSStore(t)

	tr.setObject("covers/neg-race-r77.bin", &fakeGCSObject{
		contentType: "application/octet-stream",
		size:        -1,
		sizeSet:     true,
	})

	const workers = 8
	var wg sync.WaitGroup
	errCh := make(chan error, workers*2)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			name := fmt.Sprintf("item-r77-%02d.bin", id)
			payload := bytes.Repeat([]byte(fmt.Sprintf("dummy-r77-%02d-", id)), 8)
			for i := 0; i < 25; i++ {
				if _, _, err := validateKindAndBase(KindCovers, "bad\u202e"+name); err == nil {
					errCh <- fmt.Errorf("worker %d: RTLO filename accepted", id)
					return
				}
				if isValidGCSContentType("image/png\u2028") || isValidGCSContentType("image/png, text/html") {
					errCh <- fmt.Errorf("worker %d: malformed content type accepted", id)
					return
				}
				if got := sanitizeGCSETag("\"x\"\r\n"); got != "" {
					errCh <- fmt.Errorf("worker %d: unsafe etag accepted: %q", id, got)
					return
				}
				if _, err := g.Stat(ctx, KindCovers, "neg-race-r77.bin"); err == nil {
					errCh <- fmt.Errorf("worker %d: negative size accepted", id)
					return
				}
				if err := ls.Put(ctx, KindCovers, name, payload, "image/png"); err != nil {
					errCh <- fmt.Errorf("worker %d: local Put: %w", id, err)
					return
				}
				if err := g.Put(ctx, KindCovers, name, payload, "image/png; charset=binary"); err != nil {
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

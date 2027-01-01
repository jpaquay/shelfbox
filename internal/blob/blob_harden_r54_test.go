package blob

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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

func TestBlobHardenR54_C1ControlAndUnicodeWhitespaceRejected(t *testing.T) {
	c1Names := []string{
		"cover.jpg\u0085", // NEL stripped by strings.TrimSpace
		"\u0085cover.jpg",
		"cover\u0080.jpg",
		"cover\u009b[31m.jpg", // CSI escape sequence
	}
	for _, name := range c1Names {
		if _, _, err := validateKindAndBase(KindCovers, name); err == nil {
			t.Errorf("validateKindAndBase accepted C1 control filename %q", name)
		}
	}

	badIDs := []string{
		"bucket\u0085name",
		"bucket\u009bname",
		"bucket\vname",
		"bucket\fname",
		"bucket\u00a0name",
		"bucket\u2003name",
	}
	for _, id := range badIDs {
		if isValidBucketName(id) {
			t.Errorf("isValidBucketName accepted %q", id)
		}
		if isValidTenantUID(id) {
			t.Errorf("isValidTenantUID accepted %q", id)
		}
	}

	g, tr := newTestGCSStore(t)
	before := tr.reqs.Load()
	for _, badCT := range []string{"image/jpeg\u0085", "image/png\u009b[0m", "text/plain\u0080"} {
		if isValidGCSContentType(badCT) {
			t.Errorf("isValidGCSContentType accepted %q", badCT)
		}
		if err := g.Put(context.Background(), KindCovers, "c1-r54.bin", []byte("dummy-key-r54"), badCT); err == nil {
			t.Errorf("GCS Put accepted C1 content type %q", badCT)
		}
	}
	if tr.reqs.Load() != before {
		t.Fatalf("expected 0 HTTP requests for rejected C1 content types, got %d", tr.reqs.Load()-before)
	}
}

func TestBlobHardenR54_LocalStoreStatMatchesHashedSize(t *testing.T) {
	ls := NewLocalStore(t.TempDir())
	ctx := context.Background()

	cases := []struct {
		name string
		data []byte
	}{
		{"empty-r54.bin", nil},
		{"exact-512-r54.bin", bytes.Repeat([]byte("A"), 512)},
		{"over-512-r54.bin", append(bytes.Repeat([]byte("B"), 512), []byte("-dummy-key-r54")...)},
	}
	for _, tc := range cases {
		if err := ls.Put(ctx, KindCovers, tc.name, tc.data, "application/octet-stream"); err != nil {
			t.Fatalf("Put(%s): %v", tc.name, err)
		}
		meta, err := ls.Stat(ctx, KindCovers, tc.name)
		if err != nil {
			t.Fatalf("Stat(%s): %v", tc.name, err)
		}
		sum := sha256.Sum256(tc.data)
		wantETag := hex.EncodeToString(sum[:])
		if meta.Size != int64(len(tc.data)) {
			t.Fatalf("Stat(%s) Size = %d, want %d", tc.name, meta.Size, len(tc.data))
		}
		if meta.ETag != wantETag {
			t.Fatalf("Stat(%s) ETag = %q, want %q", tc.name, meta.ETag, wantETag)
		}
		if meta.ContentType != http.DetectContentType(tc.data) {
			t.Fatalf("Stat(%s) ContentType = %q, want %q", tc.name, meta.ContentType, http.DetectContentType(tc.data))
		}
	}
}

func TestBlobHardenR54_GCSWhitespaceOnlyContentTypeSniffs(t *testing.T) {
	g, tr := newTestGCSStore(t)
	ctx := context.Background()
	pdfPayload := append([]byte("%PDF-1.7\n"), bytes.Repeat([]byte("x"), 80)...)
	wantCT := http.DetectContentType(pdfPayload)

	tr.customReadBody = func(string) (io.ReadCloser, int64, string) {
		return io.NopCloser(bytes.NewReader(pdfPayload)), int64(len(pdfPayload)), "   \t  "
	}

	got, ct, err := g.Get(ctx, KindCovers, "ws-ct-r54.pdf")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !bytes.Equal(got, pdfPayload) || ct != wantCT {
		t.Fatalf("Get got (len=%d, ct=%q), want (len=%d, ct=%q)", len(got), ct, len(pdfPayload), wantCT)
	}

	rc, meta, err := g.OpenReader(ctx, KindCovers, "ws-ct-r54.pdf")
	if err != nil {
		t.Fatalf("OpenReader: %v", err)
	}
	streamed, readErr := io.ReadAll(rc)
	_ = rc.Close()
	if readErr != nil || !bytes.Equal(streamed, pdfPayload) || meta.ContentType != wantCT {
		t.Fatalf("OpenReader got (len=%d, ct=%q, err=%v), want (len=%d, ct=%q, nil)",
			len(streamed), meta.ContentType, readErr, len(pdfPayload), wantCT)
	}
}

func TestBlobHardenR54_GCSAndLocalConcurrentMultiKindRace(t *testing.T) {
	rootDir := t.TempDir()
	ls := NewLocalStore(rootDir)
	g, _ := newTestGCSStore(t)
	kinds := []string{KindCovers, KindSharedCovers, KindScans}

	const workers = 9
	const iters = 10
	var wg sync.WaitGroup
	errCh := make(chan error, workers*2)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			kind := kinds[id%len(kinds)]
			ctx := db.WithUserID(context.Background(), fmt.Sprintf("tenant-r54-%02d", id))
			name := fmt.Sprintf("obj-r54-%02d.bin", id)
			payload := []byte(fmt.Sprintf("dummy-key-r54-%02d-%s", id, strings.Repeat("p", 80)))

			for i := 0; i < iters; i++ {
				if err := ls.Put(ctx, kind, name, payload, "application/octet-stream"); err != nil {
					errCh <- fmt.Errorf("local Put: %w", err)
					return
				}
				if meta, err := ls.Stat(ctx, kind, name); err != nil || meta.Size != int64(len(payload)) {
					errCh <- fmt.Errorf("local Stat: meta=%+v err=%v", meta, err)
					return
				}
				if rc, _, err := ls.OpenReader(ctx, kind, name); err != nil {
					errCh <- fmt.Errorf("local OpenReader: %w", err)
					return
				} else {
					b, rErr := io.ReadAll(rc)
					_ = rc.Close()
					if rErr != nil || !bytes.Equal(b, payload) {
						errCh <- fmt.Errorf("local OpenReader mismatch: len=%d err=%v", len(b), rErr)
						return
					}
				}
				if err := g.Put(ctx, kind, name, payload, "application/octet-stream"); err != nil {
					errCh <- fmt.Errorf("gcs Put: %w", err)
					return
				}
				if got, _, err := g.Get(ctx, kind, name); err != nil || !bytes.Equal(got, payload) {
					errCh <- fmt.Errorf("gcs Get mismatch: len=%d err=%v", len(got), err)
					return
				}
				if i%2 == 1 {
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

	for _, relDir := range []string{KindCovers, filepath.Join("shared", "covers"), KindScans} {
		entries, err := os.ReadDir(filepath.Join(rootDir, relDir))
		if err != nil {
			t.Fatalf("ReadDir(%s): %v", relDir, err)
		}
		for _, e := range entries {
			if strings.Contains(e.Name(), ".tmp-") {
				t.Fatalf("leftover temp file in %s: %s", relDir, e.Name())
			}
		}
	}
}

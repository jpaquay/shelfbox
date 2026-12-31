package blob

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"cloud.google.com/go/storage"
	"github.com/jpaquay/shelfbox/internal/db"
	"google.golang.org/api/option"
)

func TestBlobEdgesR3_ValidateKindAndBaseBoundaries(t *testing.T) {
	name200 := strings.Repeat("a", maxBlobFilenameLen)
	name201 := strings.Repeat("a", maxBlobFilenameLen+1)
	// 101 two-byte UTF-8 runes = 202 bytes > maxBlobFilenameLen.
	utf8Over200 := strings.Repeat("é", 101)
	if len(utf8Over200) <= maxBlobFilenameLen {
		t.Fatalf("test setup error: len=%d", len(utf8Over200))
	}

	valid := []struct {
		kind string
		name string
		want string
	}{
		{KindCovers, "  cover.jpg  ", "cover.jpg"},
		{KindSharedCovers, name200, name200},
		{KindScans, "scan-001.webp", "scan-001.webp"},
	}
	for _, tc := range valid {
		gotK, gotBase, err := validateKindAndBase(tc.kind, tc.name)
		if err != nil {
			t.Fatalf("validateKindAndBase(%q, len=%d) unexpected err: %v", tc.kind, len(tc.name), err)
		}
		if gotK != tc.kind || gotBase != tc.want {
			t.Fatalf("got (%q, %q), want (%q, %q)", gotK, gotBase, tc.kind, tc.want)
		}
	}

	invalidKinds := []string{"", "shared", "covers/", "COVERS", "scans/x", "avatars"}
	for _, k := range invalidKinds {
		if _, _, err := validateKindAndBase(k, "ok.jpg"); err == nil {
			t.Fatalf("expected error for invalid kind %q", k)
		}
	}

	invalidNames := []string{
		"",
		"   ",
		".",
		"..",
		"a/b.jpg",
		"a\\b.jpg",
		name201,
		utf8Over200,
		"\xff\xfe",
		"bad\x80utf8.jpg",
		"lead\ttab.jpg",
		"trail.jpg\n",
		"mid\rreturn.jpg",
		"vtab\v.jpg",
		"ff\f.jpg",
		"nul\x00.jpg",
		"del\x7f.jpg",
	}
	for _, name := range invalidNames {
		if _, _, err := validateKindAndBase(KindCovers, name); err == nil {
			t.Fatalf("expected error for invalid filename %q (len=%d)", name, len(name))
		}
	}
}

func TestBlobEdgesR3_LocalStoreGuardsAndBoundaries(t *testing.T) {
	ctx := context.Background()

	t.Run("nil and misconfigured LocalStore", func(t *testing.T) {
		var nilStore *LocalStore
		if err := nilStore.Close(); err != nil {
			t.Fatalf("nil Close: %v", err)
		}
		for _, st := range []*LocalStore{nil, NewLocalStore(""), NewLocalStore("   "), NewLocalStore("bad\x00dir")} {
			if err := st.Put(ctx, KindCovers, "a.jpg", []byte("x"), "image/jpeg"); err == nil {
				t.Fatalf("expected Put error for store %+v", st)
			}
			if _, _, err := st.Get(ctx, KindCovers, "a.jpg"); err == nil {
				t.Fatalf("expected Get error for store %+v", st)
			}
			if _, err := st.Stat(ctx, KindCovers, "a.jpg"); err == nil {
				t.Fatalf("expected Stat error for store %+v", st)
			}
			if _, _, err := st.OpenReader(ctx, KindCovers, "a.jpg"); err == nil {
				t.Fatalf("expected OpenReader error for store %+v", st)
			}
			if st.Exists(ctx, KindCovers, "a.jpg") {
				t.Fatalf("expected Exists=false for store %+v", st)
			}
			if err := st.Delete(ctx, KindCovers, "a.jpg"); err == nil {
				t.Fatalf("expected Delete error for store %+v", st)
			}
		}
	})

	t.Run("non-existent dataDir and dataDir pointing to file", func(t *testing.T) {
		missing := NewLocalStore(filepath.Join(t.TempDir(), "does-not-exist"))
		if err := missing.Delete(ctx, KindCovers, "a.jpg"); err != nil {
			t.Fatalf("Delete on missing dataDir should succeed, got %v", err)
		}
		if missing.Exists(ctx, KindCovers, "a.jpg") {
			t.Fatal("expected Exists=false on missing dataDir")
		}
		if _, _, err := missing.Get(ctx, KindCovers, "a.jpg"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected ErrNotExist on missing dataDir Get, got %v", err)
		}
		if _, err := missing.Stat(ctx, KindCovers, "a.jpg"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected ErrNotExist on missing dataDir Stat, got %v", err)
		}
		if _, _, err := missing.OpenReader(ctx, KindCovers, "a.jpg"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected ErrNotExist on missing dataDir OpenReader, got %v", err)
		}

		filePath := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(filePath, []byte("plain"), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		fileStore := NewLocalStore(filePath)
		if err := fileStore.Put(ctx, KindCovers, "a.jpg", []byte("x"), "image/jpeg"); err == nil {
			t.Fatal("expected Put error when dataDir is a file")
		}
		if fileStore.Exists(ctx, KindCovers, "a.jpg") {
			t.Fatal("expected Exists=false when dataDir is a file")
		}
		if err := fileStore.Delete(ctx, KindCovers, "a.jpg"); err == nil {
			t.Fatal("expected Delete error when dataDir is a file")
		}
	})

	t.Run("Exists 59 vs 60 byte threshold and non-regular target", func(t *testing.T) {
		dir := t.TempDir()
		st := NewLocalStore(dir)

		if err := st.Put(ctx, KindCovers, "b59.bin", bytes.Repeat([]byte("A"), 59), ""); err != nil {
			t.Fatalf("Put 59: %v", err)
		}
		if st.Exists(ctx, KindCovers, "b59.bin") {
			t.Fatal("expected Exists=false for 59-byte file")
		}
		if err := st.Put(ctx, KindCovers, "b60.bin", bytes.Repeat([]byte("A"), 60), ""); err != nil {
			t.Fatalf("Put 60: %v", err)
		}
		if !st.Exists(ctx, KindCovers, "b60.bin") {
			t.Fatal("expected Exists=true for 60-byte file")
		}

		// Directory at target blob path is rejected as non-regular.
		if err := os.MkdirAll(filepath.Join(dir, KindCovers, "adir.bin"), 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		if st.Exists(ctx, KindCovers, "adir.bin") {
			t.Fatal("expected Exists=false for directory blob")
		}
		if _, _, err := st.Get(ctx, KindCovers, "adir.bin"); err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("expected non-regular error on Get, got %v", err)
		}
		if _, err := st.Stat(ctx, KindCovers, "adir.bin"); err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("expected non-regular error on Stat, got %v", err)
		}
		if _, _, err := st.OpenReader(ctx, KindCovers, "adir.bin"); err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("expected non-regular error on OpenReader, got %v", err)
		}
	})

	t.Run("Stat and OpenReader header sniff boundaries 0 128 512 1024", func(t *testing.T) {
		dir := t.TempDir()
		st := NewLocalStore(dir)

		for _, tc := range []struct {
			kind string
			size int
		}{
			{KindCovers, 0},
			{KindSharedCovers, 128},
			{KindScans, 512},
			{KindSharedCovers, 1024},
		} {
			name := fmt.Sprintf("sz-%d.bin", tc.size)
			payload := make([]byte, tc.size)
			for i := range payload {
				payload[i] = byte('a' + (i % 26))
			}
			if err := st.Put(ctx, tc.kind, name, payload, ""); err != nil {
				t.Fatalf("Put(%s, %d): %v", tc.kind, tc.size, err)
			}
			sum := sha256.Sum256(payload)
			wantETag := hex.EncodeToString(sum[:])

			meta, err := st.Stat(ctx, tc.kind, name)
			if err != nil {
				t.Fatalf("Stat(%s, %d): %v", tc.kind, tc.size, err)
			}
			if meta.Size != int64(tc.size) || meta.ETag != wantETag {
				t.Fatalf("Stat(%d): got size=%d etag=%s, want size=%d etag=%s",
					tc.size, meta.Size, meta.ETag, tc.size, wantETag)
			}

			rc, rmeta, err := st.OpenReader(ctx, tc.kind, name)
			if err != nil {
				t.Fatalf("OpenReader(%s, %d): %v", tc.kind, tc.size, err)
			}
			got, readErr := io.ReadAll(rc)
			closeErr := rc.Close()
			if readErr != nil || closeErr != nil {
				t.Fatalf("OpenReader(%d) readErr=%v closeErr=%v", tc.size, readErr, closeErr)
			}
			if !bytes.Equal(got, payload) || rmeta.Size != int64(tc.size) {
				t.Fatalf("OpenReader(%d) payload mismatch: len=%d meta.Size=%d", tc.size, len(got), rmeta.Size)
			}
		}

		// Delete is idempotent and leaves no temp files behind.
		if err := st.Delete(ctx, KindCovers, "sz-0.bin"); err != nil {
			t.Fatalf("Delete existing: %v", err)
		}
		if err := st.Delete(ctx, KindCovers, "sz-0.bin"); err != nil {
			t.Fatalf("Delete missing again: %v", err)
		}
		entries, err := os.ReadDir(filepath.Join(dir, KindCovers))
		if err != nil {
			t.Fatalf("ReadDir: %v", err)
		}
		for _, e := range entries {
			if strings.Contains(e.Name(), ".tmp-") {
				t.Fatalf("leaked temp file: %s", e.Name())
			}
		}
	})

	t.Run("sparse oversized file rejected immediately by OpenReader", func(t *testing.T) {
		dir := t.TempDir()
		st := NewLocalStore(dir)
		coversDir := filepath.Join(dir, KindCovers)
		if err := os.MkdirAll(coversDir, 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		sparsePath := filepath.Join(coversDir, "sparse-big.bin")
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
		if _, _, err := st.OpenReader(ctx, KindCovers, "sparse-big.bin"); err == nil || !strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("expected OpenReader size limit error, got %v", err)
		}
	})

	t.Run("symlink directory rejected across all ops", func(t *testing.T) {
		dir := t.TempDir()
		outside := t.TempDir()
		targetFile := filepath.Join(outside, "secret.bin")
		if err := os.WriteFile(targetFile, bytes.Repeat([]byte("S"), 80), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		if err := os.Symlink(outside, filepath.Join(dir, KindCovers)); err != nil {
			t.Fatalf("Symlink: %v", err)
		}
		st := NewLocalStore(dir)
		if err := st.Put(ctx, KindCovers, "secret.bin", []byte("overwrite"), ""); err == nil {
			t.Fatal("expected Put symlink error")
		}
		if _, _, err := st.Get(ctx, KindCovers, "secret.bin"); err == nil {
			t.Fatal("expected Get symlink error")
		}
		if _, err := st.Stat(ctx, KindCovers, "secret.bin"); err == nil {
			t.Fatal("expected Stat symlink error")
		}
		if _, _, err := st.OpenReader(ctx, KindCovers, "secret.bin"); err == nil {
			t.Fatal("expected OpenReader symlink error")
		}
		if st.Exists(ctx, KindCovers, "secret.bin") {
			t.Fatal("expected Exists=false for symlink dir")
		}
		if err := st.Delete(ctx, KindCovers, "secret.bin"); err == nil {
			t.Fatal("expected Delete symlink error")
		}
	})
}

func TestBlobEdgesR3_GCSValidationAndMalformedResponses(t *testing.T) {
	ctx := context.Background()

	t.Run("nil GCSStore and nil client guards", func(t *testing.T) {
		var nilG *GCSStore
		if err := nilG.Close(); err != nil {
			t.Fatalf("nil Close: %v", err)
		}
		for _, g := range []*GCSStore{nil, {}} {
			if err := g.Put(ctx, KindCovers, "a.jpg", []byte("x"), "image/jpeg"); err == nil {
				t.Fatal("expected Put error for uninitialized GCSStore")
			}
			if _, _, err := g.Get(ctx, KindCovers, "a.jpg"); err == nil {
				t.Fatal("expected Get error for uninitialized GCSStore")
			}
			if _, err := g.Stat(ctx, KindCovers, "a.jpg"); err == nil {
				t.Fatal("expected Stat error for uninitialized GCSStore")
			}
			if _, _, err := g.OpenReader(ctx, KindCovers, "a.jpg"); err == nil {
				t.Fatal("expected OpenReader error for uninitialized GCSStore")
			}
			if g.Exists(ctx, KindCovers, "a.jpg") {
				t.Fatal("expected Exists=false for uninitialized GCSStore")
			}
			if err := g.Delete(ctx, KindCovers, "a.jpg"); err == nil {
				t.Fatal("expected Delete error for uninitialized GCSStore")
			}
		}
	})

	t.Run("bucket UID and contentType validation boundaries", func(t *testing.T) {
		if !isValidBucketName("abc") || !isValidBucketName(strings.Repeat("b", 222)) {
			t.Fatal("expected len 3 and len 222 buckets valid")
		}
		badBuckets := []string{
			"", "ab", strings.Repeat("b", 223), "bad..bucket", ".lead", "trail.", "-lead", "trail-",
			"a/b", "a\\b", "a b", "a\tb", "a\rb", "a\nb", "a?b", "a#b", "a@b", "a%b", "a\x00b", "a\x7fb", "\xff\xfe",
		}
		for _, b := range badBuckets {
			if isValidBucketName(b) {
				t.Fatalf("expected invalid bucket %q", b)
			}
		}

		if !isValidTenantUID("u") || !isValidTenantUID(strings.Repeat("u", 128)) {
			t.Fatal("expected len 1 and len 128 UIDs valid")
		}
		badUIDs := []string{
			"", strings.Repeat("u", 129), ".", "..", "a..b", "a/b", "a\\b", "a b",
			"a\tb", "a\rb", "a\nb", "a?b", "a#b", "a@b", "a%b", "a\x00b", "a\x7fb", "\xff",
		}
		for _, u := range badUIDs {
			if isValidTenantUID(u) {
				t.Fatalf("expected invalid uid %q", u)
			}
		}

		if !isValidGCSContentType("image/jpeg") || !isValidGCSContentType(strings.Repeat("a", 256)) {
			t.Fatal("expected valid content types")
		}
		badCTs := []string{"", strings.Repeat("a", 257), "image/jpeg\r\nX-Injected: 1", "image/jpeg\x00", "image/\x7f", "\xff"}
		for _, ct := range badCTs {
			if isValidGCSContentType(ct) {
				t.Fatalf("expected invalid content type %q", ct)
			}
		}
	})

	t.Run("RequireTenantUID allows shared covers and rejects default user", func(t *testing.T) {
		g, tr := newTestGCSStore(t)
		g.RequireTenantUID = true
		before := tr.reqs.Load()

		if err := g.Put(ctx, KindCovers, "c.jpg", []byte("data"), "image/jpeg"); err == nil {
			t.Fatal("expected tenant uid required error for covers")
		}
		if err := g.Put(db.WithUserID(ctx, db.DefaultUserID), KindScans, "s.jpg", []byte("data"), "image/jpeg"); err == nil {
			t.Fatal("expected tenant uid required error for default user scans")
		}
		if tr.reqs.Load() != before {
			t.Fatal("expected 0 HTTP requests on missing tenant UID")
		}

		// Shared covers do not require tenant UID.
		if err := g.Put(ctx, KindSharedCovers, "shared.jpg", []byte("shared-bytes"), "  image/webp  "); err != nil {
			t.Fatalf("Put shared cover: %v", err)
		}
		if got := tr.getLastKey(); got != "shared/covers/shared.jpg" {
			t.Fatalf("unexpected shared key: %q", got)
		}
		obj, ok := tr.getObject("shared/covers/shared.jpg")
		if !ok || obj.contentType != "image/webp" {
			t.Fatalf("expected trimmed contentType image/webp, got ok=%v obj=%+v", ok, obj)
		}

		// Tenant scans live under scans/<uid>/<file>.
		tCtx := db.WithUserID(ctx, "tenant-42")
		if err := g.Put(tCtx, KindScans, "shelf.jpg", []byte("scan-bytes"), "   "); err != nil {
			t.Fatalf("Put tenant scan: %v", err)
		}
		if got := tr.getLastKey(); got != "scans/tenant-42/shelf.jpg" {
			t.Fatalf("unexpected tenant scan key: %q", got)
		}
	})

	t.Run("deceptive streaming Get over maxBlobReadBytes rejected", func(t *testing.T) {
		g, tr := newTestGCSStore(t)
		// size = -1 forces chunked/unknown length so r.Attrs.Size <= maxBlobReadBytes,
		// exercising the post-read LimitReader size guard inside GCSStore.Get.
		chunk := bytes.Repeat([]byte("x"), 64<<10)
		tr.customReadBody = func(string) (io.ReadCloser, int64, string) {
			return &r3FastStreamReader{remaining: maxBlobReadBytes + 1, chunk: chunk}, -1, "application/octet-stream"
		}
		_, _, err := g.Get(ctx, KindCovers, "deceptive-big.bin")
		if err == nil || !strings.Contains(err.Error(), "exceeds") || !strings.Contains(err.Error(), "byte limit") {
			t.Fatalf("expected streaming size limit error, got %v", err)
		}
	})

	t.Run("OpenReader rejects oversized Attrs.Size and sniffs empty ContentType", func(t *testing.T) {
		g, tr := newTestGCSStore(t)
		tr.customReadBody = func(string) (io.ReadCloser, int64, string) {
			return &zeroLimitReader{remaining: 16}, maxBlobReadBytes + 1, "application/octet-stream"
		}
		if _, _, err := g.OpenReader(ctx, KindCovers, "attr-too-big.bin"); err == nil || !strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("expected OpenReader Attrs.Size limit error, got %v", err)
		}

		for _, size := range []int{0, 100, 512, 700} {
			payload := bytes.Repeat([]byte("Z"), size)
			tr.customReadBody = func(string) (io.ReadCloser, int64, string) {
				return io.NopCloser(bytes.NewReader(payload)), int64(size), ""
			}
			rc, meta, err := g.OpenReader(ctx, KindCovers, fmt.Sprintf("sniff-%d.bin", size))
			if err != nil {
				t.Fatalf("OpenReader(size=%d): %v", size, err)
			}
			got, rErr := io.ReadAll(rc)
			cErr := rc.Close()
			if rErr != nil || cErr != nil {
				t.Fatalf("OpenReader(size=%d) read=%v close=%v", size, rErr, cErr)
			}
			if !bytes.Equal(got, payload) || meta.Size != int64(size) || meta.ContentType == "" {
				t.Fatalf("OpenReader(size=%d) mismatch: len=%d meta=%+v", size, len(got), meta)
			}
		}
	})

	t.Run("malformed 200 JSON responses and transport error propagate cleanly", func(t *testing.T) {
		g, tr := newTestGCSStore(t)
		tr.beforeRoundTrip = func(req *http.Request) (*http.Response, error) {
			return jsonResp(http.StatusOK, `{truncated-json`), nil
		}
		if err := g.Put(ctx, KindCovers, "m.jpg", []byte("payload"), "image/jpeg"); err == nil {
			t.Fatal("expected Put error on malformed 200 JSON")
		}
		if _, err := g.Stat(ctx, KindCovers, "m.jpg"); err == nil || errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected Stat parse error (not ErrNotExist), got %v", err)
		}
		if g.Exists(ctx, KindCovers, "m.jpg") {
			t.Fatal("expected Exists=false on malformed JSON")
		}

		// Direct transport error across all operations.
		offlineErr := errors.New("offline transport failure")
		tr.beforeRoundTrip = func(req *http.Request) (*http.Response, error) {
			return nil, offlineErr
		}
		if err := g.Put(ctx, KindCovers, "t.jpg", []byte("payload"), "image/jpeg"); err == nil {
			t.Fatal("expected Put transport error")
		}
		if _, _, err := g.Get(ctx, KindCovers, "t.jpg"); err == nil || errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected Get transport error, got %v", err)
		}
		if _, err := g.Stat(ctx, KindCovers, "t.jpg"); err == nil || errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected Stat transport error, got %v", err)
		}
		if _, _, err := g.OpenReader(ctx, KindCovers, "t.jpg"); err == nil || errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected OpenReader transport error, got %v", err)
		}
		if g.Exists(ctx, KindCovers, "t.jpg") {
			t.Fatal("expected Exists=false on transport error")
		}
		if err := g.Delete(ctx, KindCovers, "t.jpg"); err == nil {
			t.Fatal("expected Delete transport error")
		}
	})

	t.Run("404 mapping and RetryNever single-attempt behavior on 503", func(t *testing.T) {
		g, tr := newTestGCSStore(t)
		tr.beforeRoundTrip = func(req *http.Request) (*http.Response, error) {
			return jsonResp(http.StatusNotFound, `{"error":{"code":404,"message":"No such object"}}`), nil
		}
		if _, _, err := g.Get(ctx, KindCovers, "missing.jpg"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("Get 404 = %v, want os.ErrNotExist", err)
		}
		if _, err := g.Stat(ctx, KindCovers, "missing.jpg"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("Stat 404 = %v, want os.ErrNotExist", err)
		}
		if _, _, err := g.OpenReader(ctx, KindCovers, "missing.jpg"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("OpenReader 404 = %v, want os.ErrNotExist", err)
		}
		if g.Exists(ctx, KindCovers, "missing.jpg") {
			t.Fatal("Exists 404 should be false")
		}
		if err := g.Delete(ctx, KindCovers, "missing.jpg"); err != nil {
			t.Fatalf("Delete 404 should be nil, got %v", err)
		}

		var attempts atomic.Int32
		tr.beforeRoundTrip = func(req *http.Request) (*http.Response, error) {
			attempts.Add(1)
			return jsonResp(http.StatusServiceUnavailable, `{"error":{"code":503,"message":"unavailable"}}`), nil
		}
		if _, err := g.Stat(ctx, KindCovers, "retry-bound.jpg"); err == nil {
			t.Fatal("expected 503 error")
		}
		if got := attempts.Load(); got != 1 {
			t.Fatalf("expected 1 attempt with RetryNever, got %d", got)
		}
	})

	t.Run("oversized Put rejected before HTTP request", func(t *testing.T) {
		g, tr := newTestGCSStore(t)
		before := tr.reqs.Load()
		oversized := make([]byte, maxBlobWriteBytes+1)
		if err := g.Put(ctx, KindCovers, "huge.bin", oversized, "application/octet-stream"); err == nil || !strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("expected Put size limit error, got %v", err)
		}
		if err := g.Put(ctx, KindCovers, "badct.bin", []byte("ok"), "image/jpeg\r\nBad: 1"); err == nil {
			t.Fatal("expected invalid content type error")
		}
		if tr.reqs.Load() != before {
			t.Fatal("expected 0 HTTP requests for rejected oversized/bad-ct Put")
		}
	})
}

func TestBlobEdgesR3_LocalStoreConcurrentHotKeyRace(t *testing.T) {
	ctx := context.Background()
	st := NewLocalStore(t.TempDir())
	defer st.Close()

	const workers = 10
	const iters = 30
	const hotKey = "hot-cover.bin"

	validPayloads := make(map[string]struct{}, workers)
	payloads := make([][]byte, workers)
	for w := 0; w < workers; w++ {
		p := bytes.Repeat([]byte(fmt.Sprintf("W%02d-", w)), 24) // 96 bytes (>= 60)
		payloads[w] = p
		validPayloads[string(p)] = struct{}{}
	}

	var wg sync.WaitGroup
	errCh := make(chan error, workers*iters)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			p := payloads[id]
			for i := 0; i < iters; i++ {
				if err := st.Put(ctx, KindCovers, hotKey, p, "application/octet-stream"); err != nil {
					errCh <- fmt.Errorf("w%d Put: %w", id, err)
					continue
				}
				if data, _, err := st.Get(ctx, KindCovers, hotKey); err == nil {
					if _, ok := validPayloads[string(data)]; !ok {
						errCh <- fmt.Errorf("w%d torn read on hotKey len=%d", id, len(data))
					}
				} else if !errors.Is(err, os.ErrNotExist) {
					errCh <- fmt.Errorf("w%d Get: %w", id, err)
				}
				if rc, _, err := st.OpenReader(ctx, KindCovers, hotKey); err == nil {
					data, rErr := io.ReadAll(rc)
					_ = rc.Close()
					if rErr != nil {
						errCh <- fmt.Errorf("w%d OpenReader read: %w", id, rErr)
					} else if _, ok := validPayloads[string(data)]; !ok {
						errCh <- fmt.Errorf("w%d torn OpenReader len=%d", id, len(data))
					}
				} else if !errors.Is(err, os.ErrNotExist) {
					errCh <- fmt.Errorf("w%d OpenReader: %w", id, err)
				}
				_ = st.Exists(ctx, KindCovers, hotKey)
				if i%7 == 0 {
					if err := st.Delete(ctx, KindCovers, hotKey); err != nil {
						errCh <- fmt.Errorf("w%d Delete: %w", id, err)
					}
				}
				// Concurrent invalid path rejection.
				if _, _, err := st.Get(ctx, KindCovers, "../escape"); err == nil {
					errCh <- fmt.Errorf("w%d traversal unexpectedly succeeded", id)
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

func TestBlobEdgesR3_GCSStoreConcurrentMultiTenantFaultRace(t *testing.T) {
	g, tr := newTestGCSStore(t)

	var reqCount atomic.Int64
	tr.beforeRoundTrip = func(req *http.Request) (*http.Response, error) {
		n := reqCount.Add(1)
		if strings.Contains(req.URL.Path, "fault-") && n%5 == 0 {
			return jsonResp(http.StatusInternalServerError, `{"error":{"code":500,"message":"injected"}}`), nil
		}
		return nil, nil
	}

	const workers = 10
	const iters = 25
	var wg sync.WaitGroup
	errCh := make(chan error, workers*iters)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			tCtx := db.WithUserID(context.Background(), fmt.Sprintf("tenant-%02d", id))
			kind := KindCovers
			if id%2 == 1 {
				kind = KindScans
			}
			fname := fmt.Sprintf("item-%02d.jpg", id)
			payload := bytes.Repeat([]byte(fmt.Sprintf("T%02d:", id)), 20) // 80 bytes

			for i := 0; i < iters; i++ {
				if err := g.Put(tCtx, kind, fname, payload, "image/jpeg"); err != nil {
					errCh <- fmt.Errorf("w%d Put: %w", id, err)
					continue
				}
				got, _, err := g.Get(tCtx, kind, fname)
				if err != nil {
					errCh <- fmt.Errorf("w%d Get: %w", id, err)
					continue
				}
				if !bytes.Equal(got, payload) {
					errCh <- fmt.Errorf("w%d tenant isolation mismatch", id)
					continue
				}
				if meta, err := g.Stat(tCtx, kind, fname); err != nil || meta.Size != int64(len(payload)) {
					errCh <- fmt.Errorf("w%d Stat meta=%+v err=%v", id, meta, err)
				}
				if !g.Exists(tCtx, kind, fname) {
					errCh <- fmt.Errorf("w%d Exists=false", id)
				}
				// Exercise injected 500 path concurrently without failing on expected fault.
				_, _ = g.Stat(tCtx, kind, fmt.Sprintf("fault-%02d.jpg", id))
			}
			if err := g.Delete(tCtx, kind, fname); err != nil {
				errCh <- fmt.Errorf("w%d Delete: %w", id, err)
			}
		}(w)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}

func (f r3FastStreamReader) Close() error { return nil }

type r3FastStreamReader struct {
	remaining int64
	chunk     []byte
}

func (f *r3FastStreamReader) Read(p []byte) (int, error) {
	if f.remaining <= 0 {
		return 0, io.EOF
	}
	want := len(p)
	if int64(want) > f.remaining {
		want = int(f.remaining)
	}
	n := copy(p[:want], f.chunk)
	if n == 0 {
		n = want
	}
	f.remaining -= int64(n)
	return n, nil
}

func BenchmarkR3ValidateKindAndBase(b *testing.B) {
	cases := []struct {
		kind string
		name string
	}{
		{KindCovers, "cover-photo-12345.jpg"},
		{KindSharedCovers, "shared-cover-98765.webp"},
		{KindScans, "bad\tcontrol.jpg"},
		{"invalid", "cover.jpg"},
		{KindCovers, strings.Repeat("x", maxBlobFilenameLen+1)},
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		c := cases[i%len(cases)]
		_, _, _ = validateKindAndBase(c.kind, c.name)
	}
}

func BenchmarkR3GCSValidationHelpers(b *testing.B) {
	buckets := []string{"shelfbox-prod", "ab", "bad..bucket"}
	uids := []string{"tenant-uid-12345", "bad/uid", ".."}
	cts := []string{"image/jpeg", "image/webp", "image/jpeg\r\nX: 1"}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		j := i % 3
		_ = isValidBucketName(buckets[j])
		_ = isValidTenantUID(uids[j])
		_ = isValidGCSContentType(cts[j])
	}
}

func BenchmarkR3GCSObjectKey(b *testing.B) {
	g := &GCSStore{bucket: "bench-bucket"}
	ctxs := []context.Context{
		context.Background(),
		db.WithUserID(context.Background(), "tenant-bench-42"),
	}
	kinds := []string{KindSharedCovers, KindCovers, KindScans}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = g.objectKey(ctxs[i&1], kinds[i%len(kinds)], "photo-001.jpg")
	}
}

func BenchmarkR3LocalStoreStatAndOpenReader(b *testing.B) {
	ctx := context.Background()
	st := NewLocalStore(b.TempDir())
	defer st.Close()
	payload := bytes.Repeat([]byte("S"), 4096)
	if err := st.Put(ctx, KindCovers, "bench-stream.bin", payload, "application/octet-stream"); err != nil {
		b.Fatalf("Put: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := st.Stat(ctx, KindCovers, "bench-stream.bin"); err != nil {
			b.Fatalf("Stat: %v", err)
		}
		rc, _, err := st.OpenReader(ctx, KindCovers, "bench-stream.bin")
		if err != nil {
			b.Fatalf("OpenReader: %v", err)
		}
		_, _ = io.Copy(io.Discard, rc)
		_ = rc.Close()
	}
}

func BenchmarkR3GCSStoreInMemoryPutGetStat(b *testing.B) {
	tr := newFakeGCSTransport(testGCSBucket)
	client, err := storage.NewClient(
		context.Background(),
		option.WithHTTPClient(&http.Client{Transport: tr}),
		option.WithEndpoint("https://storage.example.test/storage/v1/"),
		option.WithoutAuthentication(),
	)
	if err != nil {
		b.Fatalf("storage.NewClient: %v", err)
	}
	client.SetRetry(storage.WithMaxAttempts(1), storage.WithPolicy(storage.RetryNever))
	g := &GCSStore{client: client, bucket: testGCSBucket}
	b.Cleanup(func() { _ = g.Close() })

	ctx := db.WithUserID(context.Background(), "bench-tenant")
	payload := bytes.Repeat([]byte("G"), 1024)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := g.Put(ctx, KindCovers, "bench.bin", payload, "application/octet-stream"); err != nil {
			b.Fatalf("Put: %v", err)
		}
		if _, _, err := g.Get(ctx, KindCovers, "bench.bin"); err != nil {
			b.Fatalf("Get: %v", err)
		}
		if _, err := g.Stat(ctx, KindCovers, "bench.bin"); err != nil {
			b.Fatalf("Stat: %v", err)
		}
	}
}

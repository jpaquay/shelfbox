package blob

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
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

func TestBlobR148_LocalStorePaddingEmptyAndThresholdEdges(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dataDir := t.TempDir()
	store := NewLocalStore(dataDir)

	// ASCII-space padding around valid filenames canonicalizes consistently across all ops.
	padded := "  cover-r148.bin  "
	canonical := "cover-r148.bin"
	payload := bytes.Repeat([]byte("R"), 64)
	if err := store.Put(ctx, KindCovers, padded, payload, ""); err != nil {
		t.Fatalf("Put(padded): %v", err)
	}
	got, _, err := store.Get(ctx, KindCovers, canonical)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("Get(canonical) = (len=%d, err=%v)", len(got), err)
	}
	if !store.Exists(ctx, KindCovers, padded) || !store.Exists(ctx, KindCovers, canonical) {
		t.Fatal("Exists mismatch for padded/canonical filename")
	}

	// Exact maxBlobFilenameLen (200) allowed even with outer ASCII spaces; 201 rejected.
	name200 := strings.Repeat("k", maxBlobFilenameLen)
	if err := store.Put(ctx, KindScans, " "+name200+" ", payload, ""); err != nil {
		t.Fatalf("Put(padded len=200): %v", err)
	}
	if !store.Exists(ctx, KindScans, name200) {
		t.Fatal("Exists(len=200) = false")
	}
	if err := store.Put(ctx, KindScans, name200+"x", payload, ""); err == nil {
		t.Fatal("Put(len=201) succeeded, want error")
	}

	// Overwriting a larger blob with a smaller blob truncates cleanly and preserves mode 0644.
	if err := store.Put(ctx, KindCovers, canonical, bytes.Repeat([]byte("A"), 2048), ""); err != nil {
		t.Fatalf("Put(large): %v", err)
	}
	if err := store.Put(ctx, KindCovers, canonical, []byte("tiny"), ""); err != nil {
		t.Fatalf("Put(tiny): %v", err)
	}
	tiny, _, err := store.Get(ctx, KindCovers, canonical)
	if err != nil || string(tiny) != "tiny" {
		t.Fatalf("Get(after shrink) = (%q, %v)", string(tiny), err)
	}
	fi, err := os.Stat(filepath.Join(dataDir, KindCovers, canonical))
	if err != nil || fi.Mode().Perm() != 0o644 {
		t.Fatalf("Stat mode = %v, err = %v", fi.Mode().Perm(), err)
	}

	// 0-byte, 59-byte, and 60-byte Exists threshold and Stat ETag verification.
	emptyHash := sha256.Sum256(nil)
	for _, tc := range []struct {
		name       string
		size       int
		wantExists bool
		wantETag   string
	}{
		{"empty.bin", 0, false, hex.EncodeToString(emptyHash[:])},
		{"b59.bin", 59, false, ""},
		{"b60.bin", 60, true, ""},
	} {
		data := bytes.Repeat([]byte("E"), tc.size)
		if err := store.Put(ctx, KindCovers, tc.name, data, ""); err != nil {
			t.Fatalf("Put(%s): %v", tc.name, err)
		}
		if got := store.Exists(ctx, KindCovers, tc.name); got != tc.wantExists {
			t.Fatalf("Exists(%s) = %v, want %v", tc.name, got, tc.wantExists)
		}
		meta, err := store.Stat(ctx, KindCovers, tc.name)
		if err != nil {
			t.Fatalf("Stat(%s): %v", tc.name, err)
		}
		if meta.Size != int64(tc.size) {
			t.Fatalf("Stat(%s).Size = %d, want %d", tc.name, meta.Size, tc.size)
		}
		sum := sha256.Sum256(data)
		wantETag := hex.EncodeToString(sum[:])
		if tc.wantETag != "" {
			wantETag = tc.wantETag
		}
		if meta.ETag != wantETag {
			t.Fatalf("Stat(%s).ETag = %q, want %q", tc.name, meta.ETag, wantETag)
		}
		rc, rmeta, err := store.OpenReader(ctx, KindCovers, tc.name)
		if err != nil {
			t.Fatalf("OpenReader(%s): %v", tc.name, err)
		}
		readAll, rErr := io.ReadAll(rc)
		_ = rc.Close()
		if rErr != nil || !bytes.Equal(readAll, data) || rmeta.Size != int64(tc.size) {
			t.Fatalf("OpenReader(%s) mismatch: len=%d size=%d err=%v", tc.name, len(readAll), rmeta.Size, rErr)
		}
	}

	// Exact 513-byte boundary for LocalStore.Stat and OpenReader.
	data513 := bytes.Repeat([]byte("Q"), 513)
	if err := store.Put(ctx, KindScans, "s513.txt", data513, ""); err != nil {
		t.Fatalf("Put(s513): %v", err)
	}
	meta513, err := store.Stat(ctx, KindScans, "s513.txt")
	sum513 := sha256.Sum256(data513)
	if err != nil || meta513.Size != 513 || meta513.ETag != hex.EncodeToString(sum513[:]) {
		t.Fatalf("Stat(s513) = (%+v, %v)", meta513, err)
	}

	// Delete with padded filename removes canonical file cleanly.
	if err := store.Delete(ctx, KindCovers, padded); err != nil {
		t.Fatalf("Delete(padded): %v", err)
	}
	if store.Exists(ctx, KindCovers, canonical) {
		t.Fatal("file still exists after Delete(padded)")
	}

	// Concurrent KindScans operations leave zero temporary files behind.
	raceDir := t.TempDir()
	raceStore := NewLocalStore(raceDir)
	var wg sync.WaitGroup
	for g := range 6 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			buf := bytes.Repeat([]byte{byte('a' + id)}, 96)
			for i := range 25 {
				name := fmt.Sprintf("scan-%d.bin", i%2)
				if err := raceStore.Put(ctx, KindScans, name, buf, ""); err != nil {
					t.Errorf("Put: %v", err)
					return
				}
				if rc, _, err := raceStore.OpenReader(ctx, KindScans, name); err == nil {
					_, _ = io.ReadAll(rc)
					_ = rc.Close()
				}
				_, _ = raceStore.Stat(ctx, KindScans, name)
				_ = raceStore.Exists(ctx, KindScans, name)
				if i%7 == 0 {
					if err := raceStore.Delete(ctx, KindScans, name); err != nil && !errors.Is(err, os.ErrNotExist) {
						t.Errorf("Delete: %v", err)
						return
					}
				}
			}
		}(g)
	}
	wg.Wait()
	if entries, err := os.ReadDir(filepath.Join(raceDir, KindScans)); err == nil {
		for _, e := range entries {
			if strings.Contains(e.Name(), ".tmp-") {
				t.Fatalf("leftover temp file in scans: %s", e.Name())
			}
		}
	}
}

func TestBlobR148_LocalStoreNilContextDataDirAndProbeError(t *testing.T) {
	t.Parallel()

	// CleanKind exact acceptance/rejection matrix.
	for _, valid := range []string{KindCovers, KindSharedCovers, KindScans} {
		if got, err := CleanKind(valid); err != nil || got != valid {
			t.Fatalf("CleanKind(%q) = (%q, %v)", valid, got, err)
		}
	}
	for _, bad := range []string{"", "covers/", "shared", "users/u/covers", "COVERS", " covers"} {
		if _, err := CleanKind(bad); err == nil {
			t.Fatalf("CleanKind(%q) succeeded, want error", bad)
		}
	}

	// dataDir with non-ASCII edge spaces or invalid UTF-8 is rejected.
	for _, badDir := range []string{"   ", "\u00a0/tmp/x", "/tmp/x\u3000", "/tmp/\xffx"} {
		s := NewLocalStore(badDir)
		if err := s.Put(context.Background(), KindCovers, "a.bin", []byte("x"), ""); err == nil {
			t.Fatalf("Put(badDir=%q) succeeded, want error", badDir)
		}
	}

	// Nil context is accepted on all LocalStore methods.
	var nilCtx context.Context
	s := NewLocalStore(t.TempDir())
	payload := bytes.Repeat([]byte("N"), 72)
	if err := s.Put(nilCtx, KindSharedCovers, "nil.bin", payload, ""); err != nil {
		t.Fatalf("Put(nilCtx): %v", err)
	}
	if _, _, err := s.Get(nilCtx, KindSharedCovers, "nil.bin"); err != nil {
		t.Fatalf("Get(nilCtx): %v", err)
	}
	if _, err := s.Stat(nilCtx, KindSharedCovers, "nil.bin"); err != nil {
		t.Fatalf("Stat(nilCtx): %v", err)
	}
	rc, _, err := s.OpenReader(nilCtx, KindSharedCovers, "nil.bin")
	if err != nil {
		t.Fatalf("OpenReader(nilCtx): %v", err)
	}
	_ = rc.Close()
	if !s.Exists(nilCtx, KindSharedCovers, "nil.bin") {
		t.Fatal("Exists(nilCtx) = false")
	}
	if err := s.Delete(nilCtx, KindSharedCovers, "nil.bin"); err != nil {
		t.Fatalf("Delete(nilCtx): %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// boundedReadCloser propagates custom error during remaining==0 probe without latching EOF.
	probeErr := errors.New("probe-io-err-r148")
	src := &r140ScriptedReader{
		steps: []r140Step{
			{data: nil, err: probeErr},
			{data: nil, err: io.EOF},
		},
	}
	brc := &boundedReadCloser{r: src, c: src, remaining: 0, errMsg: "over-r148"}
	buf := make([]byte, 8)
	if n, err := brc.Read(buf); n != 0 || !errors.Is(err, probeErr) {
		t.Fatalf("probe custom err = (%d, %v), want %v", n, err, probeErr)
	}
	if n, err := brc.Read(buf); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("probe EOF after error = (%d, %v), want io.EOF", n, err)
	}
	if err := brc.Close(); err != nil {
		t.Fatalf("Close brc: %v", err)
	}
}

func TestBlobR148_GCSStoreChunkWriteErrorAndMetadataEdges(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	g, transport := newTestGCSStore(t)
	tenantCtx := db.WithUserID(ctx, "tenant-r148")

	// Exceeding the default 16 MiB storage.Writer chunk size forces a flush during w.Write,
	// exercising GCSStore.Put's write-error cancel/close path.
	sentinel := errors.New("chunk-write-fault-r148")
	transport.beforeRoundTrip = func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPost && strings.Contains(req.URL.Path, "/upload/") {
			return nil, sentinel
		}
		return nil, nil
	}
	big := make([]byte, (16<<20)+1024)
	if err := g.Put(tenantCtx, KindCovers, "chunk-fail.bin", big, "application/octet-stream"); err == nil {
		t.Fatal("GCSStore.Put(chunk fail) succeeded, want error")
	}
	transport.beforeRoundTrip = nil

	// Whitespace-only contentType of length 256 passes and falls back to sniffing; 257 is rejected;
	// duplicate MIME parameter is rejected by mime.ParseMediaType.
	if err := g.Put(tenantCtx, KindCovers, "ws256.txt", bytes.Repeat([]byte("W"), 64), strings.Repeat(" ", 256)); err != nil {
		t.Fatalf("Put(256 spaces) failed: %v", err)
	}
	if err := g.Put(tenantCtx, KindCovers, "ws257.txt", []byte("x"), strings.Repeat(" ", 257)); err == nil {
		t.Fatal("Put(257 spaces) succeeded, want error")
	}
	if err := g.Put(tenantCtx, KindCovers, "dup-param.txt", []byte("x"), "text/plain; charset=utf-8; charset=latin1"); err == nil {
		t.Fatal("Put(duplicate MIME param) succeeded, want error")
	}

	// Stat ETag precedence: MD5 > valid Etag > positive Generation; invalid ContentType clears to "".
	md5Bytes := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	transport.setObject("users/tenant-r148/covers/etag-md5.bin", &fakeGCSObject{
		data:        bytes.Repeat([]byte("D"), 80),
		contentType: "image/png\r\nBad: 1",
		md5Hash:     base64.StdEncoding.EncodeToString(md5Bytes),
		etag:        `"ignored-etag"`,
		generation:  42,
	})
	metaMD5, err := g.Stat(tenantCtx, KindCovers, "etag-md5.bin")
	if err != nil {
		t.Fatalf("Stat(etag-md5): %v", err)
	}
	if metaMD5.ETag != hex.EncodeToString(md5Bytes) || metaMD5.ContentType != "" {
		t.Fatalf("Stat(etag-md5) = %+v, want md5 hex and empty sanitized ContentType", metaMD5)
	}

	transport.setObject("users/tenant-r148/covers/etag-weak.bin", &fakeGCSObject{
		data:        bytes.Repeat([]byte("W"), 80),
		contentType: "image/webp",
		etag:        `W/"weak-1"`,
		generation:  77,
	})
	metaWeak, err := g.Stat(tenantCtx, KindCovers, "etag-weak.bin")
	if err != nil || metaWeak.ETag != "77" {
		t.Fatalf("Stat(etag-weak) = (%+v, %v), want ETag=77 fallback", metaWeak, err)
	}

	// OpenReader with invalid upstream ContentType and chunked size == -1 falls back to content sniffing.
	transport.setObject("scans/tenant-r148/chunked.txt", &fakeGCSObject{
		data:        []byte("hello chunked r148"),
		contentType: "text/plain\u0085",
		size:        -1,
		sizeSet:     true,
	})
	rc, metaChunk, err := g.OpenReader(tenantCtx, KindScans, "chunked.txt")
	if err != nil {
		t.Fatalf("OpenReader(chunked): %v", err)
	}
	got, rErr := io.ReadAll(rc)
	if rErr != nil || string(got) != "hello chunked r148" || !strings.HasPrefix(metaChunk.ContentType, "text/plain") {
		t.Fatalf("OpenReader(chunked) = (%q, %+v, %v)", string(got), metaChunk, rErr)
	}
	if err := rc.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	_ = rc.Close()

	// Concurrent shared/covers and scans operations under -race.
	var wg sync.WaitGroup
	for i := range 6 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			tCtx := db.WithUserID(ctx, fmt.Sprintf("r148-u%d", id))
			data := bytes.Repeat([]byte{byte('0' + id)}, 72)
			for j := range 10 {
				kind := KindSharedCovers
				if j%2 == 0 {
					kind = KindScans
				}
				name := fmt.Sprintf("obj-%d.bin", j%3)
				if err := g.Put(tCtx, kind, name, data, "application/octet-stream"); err != nil {
					t.Errorf("Put(%s/%s): %v", kind, name, err)
					return
				}
				if _, err := g.Stat(tCtx, kind, name); err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Errorf("Stat(%s/%s): %v", kind, name, err)
					return
				}
				if r, _, err := g.OpenReader(tCtx, kind, name); err == nil {
					_, _ = io.ReadAll(r)
					_ = r.Close()
				}
				_ = g.Exists(tCtx, kind, name)
				if j%5 == 0 {
					_ = g.Delete(tCtx, kind, name)
				}
			}
		}(i)
	}
	wg.Wait()
}

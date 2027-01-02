package blob

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/db"
)

func TestBlobR144_NilAndUninitializedStoreGuards(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var nilLocal *LocalStore
	if err := nilLocal.Put(ctx, KindCovers, "a.bin", []byte("data"), ""); err == nil {
		t.Fatal("nil LocalStore.Put succeeded")
	}
	if _, _, err := nilLocal.Get(ctx, KindCovers, "a.bin"); err == nil {
		t.Fatal("nil LocalStore.Get succeeded")
	}
	if _, err := nilLocal.Stat(ctx, KindCovers, "a.bin"); err == nil {
		t.Fatal("nil LocalStore.Stat succeeded")
	}
	if _, _, err := nilLocal.OpenReader(ctx, KindCovers, "a.bin"); err == nil {
		t.Fatal("nil LocalStore.OpenReader succeeded")
	}
	if nilLocal.Exists(ctx, KindCovers, "a.bin") {
		t.Fatal("nil LocalStore.Exists = true")
	}
	if err := nilLocal.Delete(ctx, KindCovers, "a.bin"); err == nil {
		t.Fatal("nil LocalStore.Delete succeeded")
	}
	if err := nilLocal.Close(); err != nil {
		t.Fatalf("nil LocalStore.Close = %v, want nil", err)
	}

	for _, badDir := range []string{"", "   ", "\t", "dir\x00x", "dir\u00a0", "\u200bdir", "dir\u2028", "dir\u2029", "dir\xff"} {
		s := NewLocalStore(badDir)
		if err := s.Put(ctx, KindCovers, "a.bin", []byte("data"), ""); err == nil {
			t.Fatalf("Put(badDir=%q) succeeded", badDir)
		}
		if _, _, err := s.Get(ctx, KindCovers, "a.bin"); err == nil {
			t.Fatalf("Get(badDir=%q) succeeded", badDir)
		}
		if _, err := s.Stat(ctx, KindCovers, "a.bin"); err == nil {
			t.Fatalf("Stat(badDir=%q) succeeded", badDir)
		}
		if _, _, err := s.OpenReader(ctx, KindCovers, "a.bin"); err == nil {
			t.Fatalf("OpenReader(badDir=%q) succeeded", badDir)
		}
		if s.Exists(ctx, KindCovers, "a.bin") {
			t.Fatalf("Exists(badDir=%q) = true", badDir)
		}
		if err := s.Delete(ctx, KindCovers, "a.bin"); err == nil {
			t.Fatalf("Delete(badDir=%q) succeeded", badDir)
		}
	}

	var nilGCS *GCSStore
	if _, err := nilGCS.objectKey(ctx, KindCovers, "a.bin"); err == nil {
		t.Fatal("nil GCSStore.objectKey succeeded")
	}
	if err := nilGCS.Put(ctx, KindCovers, "a.bin", []byte("data"), "image/png"); err == nil {
		t.Fatal("nil GCSStore.Put succeeded")
	}
	if _, _, err := nilGCS.Get(ctx, KindCovers, "a.bin"); err == nil {
		t.Fatal("nil GCSStore.Get succeeded")
	}
	if _, err := nilGCS.Stat(ctx, KindCovers, "a.bin"); err == nil {
		t.Fatal("nil GCSStore.Stat succeeded")
	}
	if _, _, err := nilGCS.OpenReader(ctx, KindCovers, "a.bin"); err == nil {
		t.Fatal("nil GCSStore.OpenReader succeeded")
	}
	if nilGCS.Exists(ctx, KindCovers, "a.bin") {
		t.Fatal("nil GCSStore.Exists = true")
	}
	if err := nilGCS.Delete(ctx, KindCovers, "a.bin"); err == nil {
		t.Fatal("nil GCSStore.Delete succeeded")
	}
	if err := nilGCS.Close(); err != nil {
		t.Fatalf("nil GCSStore.Close = %v, want nil", err)
	}

	zeroGCS := &GCSStore{}
	if _, err := zeroGCS.objectKey(ctx, KindCovers, "a.bin"); err == nil {
		t.Fatal("zero GCSStore.objectKey succeeded")
	}
	if err := zeroGCS.Close(); err != nil {
		t.Fatalf("zero GCSStore.Close = %v, want nil", err)
	}
	badBucketGCS := &GCSStore{bucket: "ab"}
	if _, err := badBucketGCS.objectKey(ctx, KindCovers, "a.bin"); err == nil {
		t.Fatal("short-bucket GCSStore.objectKey succeeded")
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := NewGCSStore(canceledCtx, "valid-bucket-r144"); !errors.Is(err, context.Canceled) {
		t.Fatalf("NewGCSStore(canceled) = %v, want context.Canceled", err)
	}
	for _, badBucket := range []string{
		"",
		"   ",
		"ab",
		strings.Repeat("b", 223),
		".bucket",
		"bucket.",
		"-bucket",
		"bucket-",
		"buck..et",
		"buck/et",
		`buck\et`,
		"buck?et",
		"buck#et",
		"buck@et",
		"buck%et",
		"buck&et",
		"buck;et",
		"buck:et",
		"buck=et",
		"buck\x00et",
		"buck\u200bet",
		"buck\u00a0et",
		"buck et",
		"buck\xffet",
	} {
		if _, err := NewGCSStore(ctx, badBucket); err == nil {
			t.Fatalf("NewGCSStore(%q) succeeded, want error", badBucket)
		}
	}
}

func TestBlobR144_GCSStorePutWriteErrorStatSizesAndTenantEdges(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	g, transport := newTestGCSStore(t)
	tenantCtx := db.WithUserID(ctx, "tenant-r144")

	// Inject upload transport error to exercise GCSStore.Put write/close failure path.
	sentinel := errors.New("upload-fault-r144")
	transport.beforeRoundTrip = func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPost && strings.Contains(req.URL.Path, "/upload/") {
			return nil, sentinel
		}
		return nil, nil
	}
	if err := g.Put(tenantCtx, KindCovers, "fail.bin", bytes.Repeat([]byte("Z"), 1024), "application/octet-stream"); err == nil {
		t.Fatal("GCSStore.Put with injected upload failure succeeded")
	}
	transport.beforeRoundTrip = nil

	// Put with nil context, valid charset media type, and rejected malformed media types.
	var nilCtx context.Context
	if err := g.Put(nilCtx, KindCovers, "nilctx.bin", bytes.Repeat([]byte("N"), 64), "image/jpeg; charset=binary"); err != nil {
		t.Fatalf("Put(nil ctx, valid ct) failed: %v", err)
	}
	for _, badCT := range []string{
		"image/png/extra",
		"; charset=utf-8",
		"image/png\r\nX-Test: 1",
		"image/png\u0085",
		"image/png\u200b",
		"image/png\t",
		strings.Repeat("a", 257),
	} {
		if err := g.Put(tenantCtx, KindCovers, "badct.bin", []byte("x"), badCT); err == nil {
			t.Fatalf("Put(badCT=%q) succeeded, want error", badCT)
		}
	}

	// DeadlineExceeded context fails fast without hitting transport.
	dlCtx, dlCancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer dlCancel()
	if err := g.Put(dlCtx, KindCovers, "dl.bin", []byte("x"), "image/png"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Put(deadline) = %v, want DeadlineExceeded", err)
	}
	if _, _, err := g.Get(dlCtx, KindCovers, "dl.bin"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Get(deadline) = %v, want DeadlineExceeded", err)
	}
	if _, err := g.Stat(dlCtx, KindCovers, "dl.bin"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Stat(deadline) = %v, want DeadlineExceeded", err)
	}
	if _, _, err := g.OpenReader(dlCtx, KindCovers, "dl.bin"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("OpenReader(deadline) = %v, want DeadlineExceeded", err)
	}
	if g.Exists(dlCtx, KindCovers, "dl.bin") {
		t.Fatal("Exists(deadline) = true")
	}
	if err := g.Delete(dlCtx, KindCovers, "dl.bin"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Delete(deadline) = %v, want DeadlineExceeded", err)
	}

	// Stat rejects negative sizes (including -1) and >maxBlobReadBytes; empty MD5/etag/gen yields empty ETag.
	for _, badSize := range []int64{-1, -5, maxBlobReadBytes + 1} {
		key := fmt.Sprintf("users/tenant-r144/covers/stat-size-%d.bin", badSize)
		transport.setObject(key, &fakeGCSObject{
			data:        []byte("small"),
			contentType: "application/octet-stream",
			size:        badSize,
			sizeSet:     true,
		})
		if _, err := g.Stat(tenantCtx, KindCovers, fmt.Sprintf("stat-size-%d.bin", badSize)); err == nil {
			t.Fatalf("Stat(size=%d) succeeded, want error", badSize)
		}
	}

	// Return raw metadata JSON with generation=0, empty md5Hash, and empty etag.
	transport.beforeRoundTrip = func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet && strings.Contains(req.URL.Path, "empty-etag.bin") {
			body, _ := json.Marshal(map[string]any{
				"bucket":      testGCSBucket,
				"name":        "users/tenant-r144/covers/empty-etag.bin",
				"size":        "12",
				"contentType": "image/webp",
				"generation":  "0",
			})
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(bytes.NewReader(body)),
				Request:    req,
			}, nil
		}
		return nil, nil
	}
	metaEmpty, err := g.Stat(tenantCtx, KindCovers, "empty-etag.bin")
	transport.beforeRoundTrip = nil
	if err != nil || metaEmpty.ETag != "" || metaEmpty.Size != 12 || metaEmpty.ContentType != "image/webp" {
		t.Fatalf("Stat(empty-etag) = (%+v, %v), want size=12 etag=\"\" ct=image/webp", metaEmpty, err)
	}

	// OpenReader exact 511 / 512 / 513-byte boundary when upstream contentType is blank.
	for _, n := range []int{511, 512, 513} {
		payload := bytes.Repeat([]byte("M"), n)
		fname := fmt.Sprintf("sniff-%d.txt", n)
		transport.setObject("users/tenant-r144/covers/"+fname, &fakeGCSObject{
			data:        payload,
			contentType: "",
		})
		rc, meta, err := g.OpenReader(tenantCtx, KindCovers, fname)
		if err != nil {
			t.Fatalf("OpenReader(%d) err = %v", n, err)
		}
		got, rErr := io.ReadAll(rc)
		_ = rc.Close()
		if rErr != nil || !bytes.Equal(got, payload) || meta.Size != int64(n) || !strings.HasPrefix(meta.ContentType, "text/plain") {
			t.Fatalf("OpenReader(%d) = (len=%d size=%d ct=%q err=%v)", n, len(got), meta.Size, meta.ContentType, rErr)
		}
	}

	// Tenant UID validation boundaries.
	valid128 := strings.Repeat("u", 128)
	if got, err := g.objectKey(db.WithUserID(ctx, valid128), KindCovers, "a.bin"); err != nil || got != "users/"+valid128+"/covers/a.bin" {
		t.Fatalf("objectKey(128) = (%q, %v)", got, err)
	}
	for _, badUID := range []string{
		strings.Repeat("u", 129),
		".",
		"..",
		"a..b",
		"a/b",
		`a\b`,
		"a?b",
		"a#b",
		"a@b",
		"a%b",
		"a&b",
		"a;b",
		"a:b",
		"a=b",
		"a\x00b",
		"a\u200bb",
		"a b",
		"a\xffb",
	} {
		if _, err := g.objectKey(db.WithUserID(ctx, badUID), KindCovers, "a.bin"); err == nil {
			t.Fatalf("objectKey(badUID=%q) succeeded, want error", badUID)
		}
	}
}

func TestBlobR144_LocalStoreExact512BoundaryAndNonDirRoot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	store := NewLocalStore(t.TempDir())
	for _, n := range []int{511, 512, 513} {
		payload := bytes.Repeat([]byte{byte('0' + (n % 10))}, n)
		fname := fmt.Sprintf("hdr-%d.txt", n)
		if err := store.Put(ctx, KindCovers, fname, payload, ""); err != nil {
			t.Fatalf("Put(%d): %v", n, err)
		}
		if !store.Exists(ctx, KindCovers, fname) {
			t.Fatalf("Exists(%d) = false, want true", n)
		}
		wantSum := sha256.Sum256(payload)
		meta, err := store.Stat(ctx, KindCovers, fname)
		if err != nil || meta.Size != int64(n) || meta.ETag != hex.EncodeToString(wantSum[:]) {
			t.Fatalf("Stat(%d) = (%+v, %v)", n, meta, err)
		}
		rc, rmeta, err := store.OpenReader(ctx, KindCovers, fname)
		if err != nil || rmeta.Size != int64(n) {
			t.Fatalf("OpenReader(%d) = (%+v, %v)", n, rmeta, err)
		}
		var out bytes.Buffer
		chunk := make([]byte, 7)
		for {
			if z, zErr := rc.Read(nil); z != 0 || zErr != nil {
				_ = rc.Close()
				t.Fatalf("Read(nil) = (%d, %v)", z, zErr)
			}
			nr, rErr := rc.Read(chunk)
			if nr > 0 {
				out.Write(chunk[:nr])
			}
			if errors.Is(rErr, io.EOF) {
				break
			}
			if rErr != nil {
				_ = rc.Close()
				t.Fatalf("Read chunk(%d): %v", n, rErr)
			}
		}
		if err := rc.Close(); err != nil {
			t.Fatalf("Close(%d): %v", n, err)
		}
		if _, err := rc.Read(chunk); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("Read after Close(%d) = %v, want os.ErrClosed", n, err)
		}
		if !bytes.Equal(out.Bytes(), payload) {
			t.Fatalf("streamed mismatch for %d bytes", n)
		}
	}

	// Regular file as dataDir fails cleanly across all methods.
	fileRoot := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(fileRoot, []byte("root-file"), 0o644); err != nil {
		t.Fatalf("WriteFile fileRoot: %v", err)
	}
	badStore := NewLocalStore(fileRoot)
	if err := badStore.Put(ctx, KindCovers, "a.bin", bytes.Repeat([]byte("a"), 64), ""); err == nil {
		t.Fatal("Put with regular-file dataDir succeeded")
	}
	if _, _, err := badStore.Get(ctx, KindCovers, "a.bin"); err == nil {
		t.Fatal("Get with regular-file dataDir succeeded")
	}
	if _, err := badStore.Stat(ctx, KindCovers, "a.bin"); err == nil {
		t.Fatal("Stat with regular-file dataDir succeeded")
	}
	if _, _, err := badStore.OpenReader(ctx, KindCovers, "a.bin"); err == nil {
		t.Fatal("OpenReader with regular-file dataDir succeeded")
	}
	if badStore.Exists(ctx, KindCovers, "a.bin") {
		t.Fatal("Exists with regular-file dataDir = true")
	}
	if err := badStore.Delete(ctx, KindCovers, "a.bin"); err == nil {
		t.Fatal("Delete with regular-file dataDir succeeded")
	}

	// Nil context and expired deadline handling.
	var nilCtx context.Context
	if err := store.Put(nilCtx, KindScans, "nilctx-r144.bin", bytes.Repeat([]byte("x"), 64), ""); err != nil {
		t.Fatalf("Put(nil ctx): %v", err)
	}
	if !store.Exists(nilCtx, KindScans, "nilctx-r144.bin") {
		t.Fatal("Exists(nil ctx) = false")
	}
	dlCtx, dlCancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer dlCancel()
	if err := store.Put(dlCtx, KindScans, "dl.bin", []byte("x"), ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Put(deadline) = %v", err)
	}
	if _, _, err := store.Get(dlCtx, KindScans, "nilctx-r144.bin"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Get(deadline) = %v", err)
	}
	if _, err := store.Stat(dlCtx, KindScans, "nilctx-r144.bin"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Stat(deadline) = %v", err)
	}
	if _, _, err := store.OpenReader(dlCtx, KindScans, "nilctx-r144.bin"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("OpenReader(deadline) = %v", err)
	}
	if store.Exists(dlCtx, KindScans, "nilctx-r144.bin") {
		t.Fatal("Exists(deadline) = true")
	}
	if err := store.Delete(dlCtx, KindScans, "nilctx-r144.bin"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Delete(deadline) = %v", err)
	}
}

func TestBlobR144_GCSStoreConcurrentMultiTenantRace(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	g, _ := newTestGCSStore(t)

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			tCtx := db.WithUserID(ctx, fmt.Sprintf("tenant-%d", id))
			payload := bytes.Repeat([]byte{byte('A' + id)}, 96)
			for j := 0; j < 12; j++ {
				fname := fmt.Sprintf("item-%d.bin", j%3)
				if err := g.Put(tCtx, KindCovers, fname, payload, "application/octet-stream"); err != nil {
					t.Errorf("Put tenant-%d: %v", id, err)
					return
				}
				got, _, err := g.Get(tCtx, KindCovers, fname)
				if err != nil {
					t.Errorf("Get tenant-%d: %v", id, err)
					return
				}
				if !bytes.Equal(got, payload) {
					t.Errorf("tenant-%d isolation broken: got %x want %x", id, got[:1], payload[:1])
					return
				}
				if !g.Exists(tCtx, KindCovers, fname) {
					t.Errorf("Exists tenant-%d returned false", id)
					return
				}
				if _, err := g.Stat(tCtx, KindCovers, fname); err != nil {
					t.Errorf("Stat tenant-%d: %v", id, err)
					return
				}
				if j%4 == 3 {
					if err := g.Delete(tCtx, KindCovers, fname); err != nil {
						t.Errorf("Delete tenant-%d: %v", id, err)
						return
					}
				}
			}
		}(i)
	}
	wg.Wait()
}

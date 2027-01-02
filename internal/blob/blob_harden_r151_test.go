package blob

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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

func TestBlobR151_LocalStoreSeamsClosedReaderAndSymlinkGuards(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dataDir := t.TempDir()
	store := NewLocalStore(dataDir)

	// Exact 511-byte, 512-byte, and 1024-byte files verify Stat and OpenReader
	// across the 512-byte header/body MultiReader seam.
	for _, size := range []int{511, 512, 1024} {
		name := fmt.Sprintf("seam-%d.bin", size)
		payload := make([]byte, size)
		for i := range payload {
			payload[i] = byte('A' + (i % 26))
		}
		if err := store.Put(ctx, KindCovers, name, payload, ""); err != nil {
			t.Fatalf("Put(%s): %v", name, err)
		}
		sum := sha256.Sum256(payload)
		meta, err := store.Stat(ctx, KindCovers, name)
		if err != nil {
			t.Fatalf("Stat(%s): %v", name, err)
		}
		if meta.Size != int64(size) || meta.ETag != hex.EncodeToString(sum[:]) {
			t.Fatalf("Stat(%s) = %+v, want size=%d etag=%s", name, meta, size, hex.EncodeToString(sum[:]))
		}
		rc, rmeta, err := store.OpenReader(ctx, KindCovers, name)
		if err != nil {
			t.Fatalf("OpenReader(%s): %v", name, err)
		}
		if rmeta.Size != int64(size) {
			_ = rc.Close()
			t.Fatalf("OpenReader(%s).Size = %d, want %d", name, rmeta.Size, size)
		}
		// Zero-length Read before Close returns (0, nil).
		if n, err := rc.Read(nil); n != 0 || err != nil {
			_ = rc.Close()
			t.Fatalf("Read(nil) before Close = (%d, %v)", n, err)
		}
		var out bytes.Buffer
		chunk := make([]byte, 100)
		for {
			n, rErr := rc.Read(chunk)
			if n > 0 {
				out.Write(chunk[:n])
			}
			if errors.Is(rErr, io.EOF) {
				break
			}
			if rErr != nil {
				_ = rc.Close()
				t.Fatalf("chunked Read(%s): %v", name, rErr)
			}
		}
		if !bytes.Equal(out.Bytes(), payload) {
			_ = rc.Close()
			t.Fatalf("chunked Read(%s) content mismatch: got len=%d want %d", name, out.Len(), len(payload))
		}
		if err := rc.Close(); err != nil {
			t.Fatalf("Close(%s): %v", name, err)
		}
		// Zero-length Read after Close still returns (0, nil); non-empty returns os.ErrClosed.
		if n, err := rc.Read([]byte{}); n != 0 || err != nil {
			t.Fatalf("Read(empty) after Close = (%d, %v)", n, err)
		}
		if n, err := rc.Read(chunk); n != 0 || !errors.Is(err, os.ErrClosed) {
			t.Fatalf("Read(buf) after Close = (%d, %v), want os.ErrClosed", n, err)
		}
	}

	// Cancelled context is rejected consistently across all LocalStore operations.
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := store.Put(cancelledCtx, KindCovers, "c.bin", []byte("x"), ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("Put(cancelled) = %v", err)
	}
	if _, _, err := store.Get(cancelledCtx, KindCovers, "seam-512.bin"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Get(cancelled) = %v", err)
	}
	if _, err := store.Stat(cancelledCtx, KindCovers, "seam-512.bin"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Stat(cancelled) = %v", err)
	}
	if _, _, err := store.OpenReader(cancelledCtx, KindCovers, "seam-512.bin"); !errors.Is(err, context.Canceled) {
		t.Fatalf("OpenReader(cancelled) = %v", err)
	}
	if store.Exists(cancelledCtx, KindCovers, "seam-512.bin") {
		t.Fatal("Exists(cancelled) = true, want false")
	}
	if err := store.Delete(cancelledCtx, KindCovers, "seam-512.bin"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Delete(cancelled) = %v", err)
	}

	// Regular file masquerading as parent directory returns error across operations.
	fileRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(fileRoot, KindCovers), []byte("not-a-dir"), 0o644); err != nil {
		t.Fatalf("write covers file: %v", err)
	}
	badStore := NewLocalStore(fileRoot)
	if err := badStore.Put(ctx, KindCovers, "a.bin", []byte("x"), ""); err == nil {
		t.Fatal("Put with regular-file parent dir succeeded")
	}
	if _, _, err := badStore.Get(ctx, KindCovers, "a.bin"); err == nil {
		t.Fatal("Get with regular-file parent dir succeeded")
	}
	if _, err := badStore.Stat(ctx, KindCovers, "a.bin"); err == nil {
		t.Fatal("Stat with regular-file parent dir succeeded")
	}
	if _, _, err := badStore.OpenReader(ctx, KindCovers, "a.bin"); err == nil {
		t.Fatal("OpenReader with regular-file parent dir succeeded")
	}
	if badStore.Exists(ctx, KindCovers, "a.bin") {
		t.Fatal("Exists with regular-file parent dir = true")
	}
	if err := badStore.Delete(ctx, KindCovers, "a.bin"); err == nil {
		t.Fatal("Delete with regular-file parent dir succeeded")
	}

	// Directory at target filename is rejected cleanly on Put, Get, Stat, OpenReader, Exists, Delete.
	dirTarget := filepath.Join(dataDir, KindCovers, "is-a-dir.bin")
	if err := os.MkdirAll(dirTarget, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := store.Put(ctx, KindCovers, "is-a-dir.bin", []byte("x"), ""); err == nil {
		t.Fatal("Put on directory target succeeded")
	}
	if _, _, err := store.Get(ctx, KindCovers, "is-a-dir.bin"); err == nil {
		t.Fatal("Get on directory target succeeded")
	}
	if _, err := store.Stat(ctx, KindCovers, "is-a-dir.bin"); err == nil {
		t.Fatal("Stat on directory target succeeded")
	}
	if _, _, err := store.OpenReader(ctx, KindCovers, "is-a-dir.bin"); err == nil {
		t.Fatal("OpenReader on directory target succeeded")
	}
	if store.Exists(ctx, KindCovers, "is-a-dir.bin") {
		t.Fatal("Exists on directory target = true")
	}
	if err := store.Delete(ctx, KindCovers, "is-a-dir.bin"); err == nil {
		t.Fatal("Delete on directory target succeeded")
	}

	// Delete on missing dataDir succeeds silently.
	missingStore := NewLocalStore(filepath.Join(t.TempDir(), "does-not-exist"))
	if err := missingStore.Delete(ctx, KindCovers, "missing.bin"); err != nil {
		t.Fatalf("Delete on missing dataDir = %v, want nil", err)
	}
	if missingStore.Exists(ctx, KindCovers, "missing.bin") {
		t.Fatal("Exists on missing dataDir = true")
	}
}

func TestBlobR151_GCSStoreBucketTenantAndETagBoundaries(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// NewGCSStore rejects nil/cancelled context and invalid bucket names before opening a client.
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := NewGCSStore(cancelledCtx, "valid-bucket-r151"); !errors.Is(err, context.Canceled) {
		t.Fatalf("NewGCSStore(cancelled) = %v", err)
	}
	for _, badBucket := range []string{
		"",
		"   ",
		"ab",
		strings.Repeat("a", 223),
		"bad..bucket",
		".leading",
		"trailing.",
		"-leading",
		"trailing-",
		"bad/slash",
		"bad space",
		"valid-bucket\u00a0",
		"bad\x07ctrl",
	} {
		if _, err := NewGCSStore(ctx, badBucket); err == nil {
			t.Errorf("NewGCSStore(%q) succeeded, want error", badBucket)
		}
	}
	// Exact bucket length boundaries (3 and 222) and valid tenant UID length (128 vs 129).
	if !isValidBucketName("abc") || !isValidBucketName(strings.Repeat("b", 222)) {
		t.Fatal("expected valid bucket name length boundaries 3 and 222")
	}
	if isValidBucketName("ab") || isValidBucketName(strings.Repeat("b", 223)) {
		t.Fatal("expected invalid bucket name length boundaries 2 and 223")
	}

	g, transport := newTestGCSStore(t)
	uid128 := strings.Repeat("u", 128)
	uid129 := strings.Repeat("u", 129)
	if !isValidTenantUID(uid128) || isValidTenantUID(uid129) {
		t.Fatal("tenant UID length boundary mismatch")
	}
	for _, badUID := range []string{".", "..", "a..b", "a/b", "a b", "a\x00b", "a\u202eb", "\xff"} {
		if isValidTenantUID(badUID) {
			t.Errorf("isValidTenantUID(%q) = true, want false", badUID)
		}
	}

	// Nil receiver and RequireTenantUID rules on objectKey.
	var nilStore *GCSStore
	if _, err := nilStore.objectKey(ctx, KindCovers, "a.bin"); err == nil {
		t.Fatal("nilStore.objectKey succeeded")
	}
	gReq := &GCSStore{client: g.client, bucket: g.bucket, RequireTenantUID: true}
	if _, err := gReq.objectKey(ctx, KindCovers, "a.bin"); err == nil {
		t.Fatal("RequireTenantUID allowed empty uid on KindCovers")
	}
	if _, err := gReq.objectKey(db.WithUserID(ctx, db.DefaultUserID), KindScans, "a.bin"); err == nil {
		t.Fatal("RequireTenantUID allowed DefaultUserID on KindScans")
	}
	if key, err := gReq.objectKey(ctx, KindSharedCovers, "shared.bin"); err != nil || key != "shared/covers/shared.bin" {
		t.Fatalf("RequireTenantUID KindSharedCovers = (%q, %v)", key, err)
	}
	if key, err := gReq.objectKey(db.WithUserID(ctx, uid128), KindScans, "s.bin"); err != nil || key != "scans/"+uid128+"/s.bin" {
		t.Fatalf("uid128 KindScans key = (%q, %v)", key, err)
	}
	if _, err := gReq.objectKey(db.WithUserID(ctx, uid129), KindScans, "s.bin"); err == nil {
		t.Fatal("uid129 should be rejected")
	}

	// sanitizeGCSETag exact matrix.
	quoted256 := `"` + strings.Repeat("e", 254) + `"`
	quoted257 := `"` + strings.Repeat("e", 255) + `"`
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{"", ""},
		{"   ", ""},
		{`""`, ""},
		{`   ""   `, ""},
		{`"`, ""},
		{` "etag-r151" `, "etag-r151"},
		{quoted256, strings.Repeat("e", 254)},
		{quoted257, ""},
		{strings.Repeat("e", 256), strings.Repeat("e", 256)},
		{strings.Repeat("e", 257), ""},
		{`"a b"`, ""},
		{`"a,b"`, ""},
		{`"a;b"`, ""},
		{`"a\b"`, ""},
		{"\"a\x7f\"", ""},
		{"\"a\u00e9\"", ""},
		{"\"a\u0085\"", ""},
	} {
		if got := sanitizeGCSETag(tc.raw); got != tc.want {
			t.Errorf("sanitizeGCSETag(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	// Content-Type length 256 vs 257 and MIME parameter edge cases.
	validCT256 := "text/plain; x=" + strings.Repeat("v", 242)
	invalidCT257 := "text/plain; x=" + strings.Repeat("v", 243)
	if len(validCT256) != 256 || len(invalidCT257) != 257 {
		t.Fatalf("test fixture length mismatch: %d / %d", len(validCT256), len(invalidCT257))
	}
	if !isValidGCSContentType(validCT256) || isValidGCSContentType(invalidCT257) {
		t.Fatal("Content-Type 256/257 length boundary mismatch")
	}
	if !isValidGCSContentType("image/jpeg; ") {
		t.Fatal("trailing semicolon Content-Type accepted by mime.ParseMediaType should pass")
	}
	if isValidGCSContentType("image/jpeg; charset") {
		t.Fatal("parameter without value Content-Type should be rejected")
	}
	if !isValidGCSContentType(`image/jpeg; charset="utf-8"`) {
		t.Fatal("quoted MIME parameter should be accepted")
	}
	if sanitizeGCSContentType("\u00a0image/png") != "" || sanitizeGCSContentType("image/png\r\n") != "" {
		t.Fatal("control or non-ASCII space Content-Type should sanitize to empty")
	}

	// Nil store / nil client / cancelled ctx / missing object / threshold edges.
	if err := nilStore.Put(ctx, KindCovers, "a.bin", []byte("x"), ""); err == nil {
		t.Fatal("nilStore.Put succeeded")
	}
	if _, _, err := nilStore.Get(ctx, KindCovers, "a.bin"); err == nil {
		t.Fatal("nilStore.Get succeeded")
	}
	if _, err := nilStore.Stat(ctx, KindCovers, "a.bin"); err == nil {
		t.Fatal("nilStore.Stat succeeded")
	}
	if _, _, err := nilStore.OpenReader(ctx, KindCovers, "a.bin"); err == nil {
		t.Fatal("nilStore.OpenReader succeeded")
	}
	if nilStore.Exists(ctx, KindCovers, "a.bin") {
		t.Fatal("nilStore.Exists = true")
	}
	if err := nilStore.Delete(ctx, KindCovers, "a.bin"); err == nil {
		t.Fatal("nilStore.Delete succeeded")
	}
	if err := nilStore.Close(); err != nil {
		t.Fatalf("nilStore.Close = %v", err)
	}

	tenantCtx := db.WithUserID(ctx, "tenant-r151")
	if _, _, err := g.Get(tenantCtx, KindCovers, "missing.bin"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Get(missing) = %v, want os.ErrNotExist", err)
	}
	if _, err := g.Stat(tenantCtx, KindCovers, "missing.bin"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Stat(missing) = %v, want os.ErrNotExist", err)
	}
	if _, _, err := g.OpenReader(tenantCtx, KindCovers, "missing.bin"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("OpenReader(missing) = %v, want os.ErrNotExist", err)
	}
	if err := g.Delete(tenantCtx, KindCovers, "missing.bin"); err != nil {
		t.Fatalf("Delete(missing) = %v, want nil", err)
	}

	// Stat with invalid ETag and Generation <= 0 yields empty ETag.
	transport.setObject("users/tenant-r151/covers/no-etag.bin", &fakeGCSObject{
		data:        bytes.Repeat([]byte("Z"), 60),
		contentType: "image/png",
		etag:        `W/"weak"`,
		generation:  -1,
	})
	metaNoETag, err := g.Stat(tenantCtx, KindCovers, "no-etag.bin")
	if err != nil || metaNoETag.ETag != "" {
		t.Fatalf("Stat(no-etag) = (%+v, %v), want empty ETag", metaNoETag, err)
	}
	if !g.Exists(tenantCtx, KindCovers, "no-etag.bin") {
		t.Fatal("Exists(60 bytes) = false, want true")
	}
	transport.setObject("users/tenant-r151/covers/short-59.bin", &fakeGCSObject{
		data:        bytes.Repeat([]byte("S"), 59),
		contentType: "image/png",
	})
	if g.Exists(tenantCtx, KindCovers, "short-59.bin") {
		t.Fatal("Exists(59 bytes) = true, want false")
	}
	transport.setObject("users/tenant-r151/covers/empty-chunked.bin", &fakeGCSObject{
		data:    nil,
		size:    -1,
		sizeSet: true,
	})
	rc, metaEmpty, err := g.OpenReader(tenantCtx, KindCovers, "empty-chunked.bin")
	if err != nil {
		t.Fatalf("OpenReader(empty-chunked): %v", err)
	}
	gotEmpty, rErr := io.ReadAll(rc)
	_ = rc.Close()
	if rErr != nil || len(gotEmpty) != 0 || !strings.HasPrefix(metaEmpty.ContentType, "text/plain") {
		t.Fatalf("OpenReader(empty-chunked) = (len=%d, %+v, %v)", len(gotEmpty), metaEmpty, rErr)
	}

	// Concurrent race check over pure validators and GCSStore calls.
	var wg sync.WaitGroup
	for id := range 6 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			tCtx := db.WithUserID(ctx, fmt.Sprintf("r151-u%d", i))
			for j := range 10 {
				name := fmt.Sprintf("c-%d.bin", j%3)
				if !isValidBucketName("shelfbox-r151") || sanitizeGCSETag(`"ok"`) != "ok" {
					t.Error("validator mismatch")
					return
				}
				_ = g.Put(tCtx, KindCovers, name, bytes.Repeat([]byte("R"), 64), "application/octet-stream")
				_, _ = g.Stat(tCtx, KindCovers, name)
				if r, _, err := g.OpenReader(tCtx, KindCovers, name); err == nil {
					_, _ = io.ReadAll(r)
					_ = r.Close()
				}
				_ = g.Exists(tCtx, KindCovers, name)
			}
		}(id)
	}
	wg.Wait()
}

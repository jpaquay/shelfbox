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
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/db"
)

func assertNoTempFilesR131(t *testing.T, root string) {
	t.Helper()
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.Contains(d.Name(), ".tmp-") {
			return fmt.Errorf("leftover temp file found: %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestBlobR131_CleanKindAndLocalStoreValidationEdges(t *testing.T) {
	t.Parallel()

	for _, valid := range []string{KindCovers, KindSharedCovers, KindScans} {
		got, err := CleanKind(valid)
		if err != nil || got != valid {
			t.Fatalf("CleanKind(%q) = (%q, %v), want (%q, nil)", valid, got, err, valid)
		}
	}
	for _, invalid := range []string{
		"",
		" ",
		" covers",
		"covers ",
		"COVERS",
		"shared",
		"shared/scans",
		"covers/sub",
		`covers\sub`,
		"covers\x00",
		"covers\u200b",
		"covers\xff",
	} {
		if got, err := CleanKind(invalid); err == nil || got != "" {
			t.Fatalf("CleanKind(%q) = (%q, %v), want (\"\", error)", invalid, got, err)
		}
	}

	ctx := context.Background()
	expired, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer cancel()

	// Invalid dataDir values rejected across every LocalStore method.
	for _, badDir := range []string{
		"",
		"   ",
		"/tmp/bad\x00dir",
		"/tmp/bad\u202edir",
		"/tmp/bad\u00a0dir",
		"/tmp/bad\xffdir",
	} {
		ls := NewLocalStore(badDir)
		if err := ls.Put(ctx, KindCovers, "r131.bin", []byte("data"), ""); err == nil {
			t.Errorf("Put(badDir=%q) succeeded, want error", badDir)
		}
		if _, _, err := ls.Get(ctx, KindCovers, "r131.bin"); err == nil {
			t.Errorf("Get(badDir=%q) succeeded, want error", badDir)
		}
		if _, err := ls.Stat(ctx, KindCovers, "r131.bin"); err == nil {
			t.Errorf("Stat(badDir=%q) succeeded, want error", badDir)
		}
		if rc, _, err := ls.OpenReader(ctx, KindCovers, "r131.bin"); err == nil {
			_ = rc.Close()
			t.Errorf("OpenReader(badDir=%q) succeeded, want error", badDir)
		}
		if ls.Exists(ctx, KindCovers, "r131.bin") {
			t.Errorf("Exists(badDir=%q) = true, want false", badDir)
		}
		if err := ls.Delete(ctx, KindCovers, "r131.bin"); err == nil {
			t.Errorf("Delete(badDir=%q) succeeded, want error", badDir)
		}
	}

	dir := t.TempDir()
	ls := NewLocalStore(dir)
	defer ls.Close()

	// Pre-expired context returns context.DeadlineExceeded across operations.
	if err := ls.Put(expired, KindCovers, "r131.bin", []byte("x"), ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Put(expired) = %v, want DeadlineExceeded", err)
	}
	if _, _, err := ls.Get(expired, KindCovers, "r131.bin"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Get(expired) = %v, want DeadlineExceeded", err)
	}
	if _, err := ls.Stat(expired, KindCovers, "r131.bin"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Stat(expired) = %v, want DeadlineExceeded", err)
	}
	if rc, _, err := ls.OpenReader(expired, KindCovers, "r131.bin"); !errors.Is(err, context.DeadlineExceeded) {
		if rc != nil {
			_ = rc.Close()
		}
		t.Fatalf("OpenReader(expired) = %v, want DeadlineExceeded", err)
	}
	if ls.Exists(expired, KindCovers, "r131.bin") {
		t.Fatal("Exists(expired) = true, want false")
	}
	if err := ls.Delete(expired, KindCovers, "r131.bin"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Delete(expired) = %v, want DeadlineExceeded", err)
	}

	// Unsafe filenames rejected before trimming.
	for _, badName := range []string{
		"",
		"   ",
		".",
		"..",
		"a/b",
		`a\b`,
		"bad\x00name",
		"bad\u202ename",
		"bad\u200bname",
		"bad\u2028name",
		"bad\u2029name",
		"bad\u00a0name",
		"bad\u3000name",
		"bad\xffname",
	} {
		if err := ls.Put(ctx, KindCovers, badName, []byte("x"), ""); err == nil {
			t.Errorf("Put(badName=%q) succeeded, want error", badName)
		}
		if err := ls.Delete(ctx, KindCovers, badName); err == nil {
			t.Errorf("Delete(badName=%q) succeeded, want error", badName)
		}
	}

	// Delete is idempotent on missing dataDir and missing nested directories.
	missingRoot := filepath.Join(dir, "does-not-exist")
	missingStore := NewLocalStore(missingRoot)
	for _, kind := range []string{KindCovers, KindSharedCovers, KindScans} {
		if err := missingStore.Delete(ctx, kind, "missing.bin"); err != nil {
			t.Fatalf("Delete(%s, missing dataDir) = %v, want nil", kind, err)
		}
	}

	// dataDir pointing to a regular file fails Put and Delete (not swallowed as ErrNotExist).
	regRoot := filepath.Join(dir, "regular-root")
	if err := os.WriteFile(regRoot, []byte("not-a-dir"), 0o600); err != nil {
		t.Fatalf("WriteFile regRoot: %v", err)
	}
	regStore := NewLocalStore(regRoot)
	if err := regStore.Put(ctx, KindCovers, "r131.bin", []byte("data"), ""); err == nil {
		t.Fatal("Put(regular dataDir) succeeded, want error")
	}
	if err := regStore.Delete(ctx, KindCovers, "r131.bin"); err == nil {
		t.Fatal("Delete(regular dataDir) succeeded, want error")
	}

	// Leading/trailing ASCII spaces are trimmed; internal ASCII spaces round-trip cleanly.
	spacedPayload := bytes.Repeat([]byte("r131-spaced-"), 8)
	if err := ls.Put(ctx, KindCovers, "  r131 cover file.bin  ", spacedPayload, ""); err != nil {
		t.Fatalf("Put(spaced name): %v", err)
	}
	got, _, err := ls.Get(ctx, KindCovers, "r131 cover file.bin")
	if err != nil || !bytes.Equal(got, spacedPayload) {
		t.Fatalf("Get(trimmed spaced name) = (len=%d, %v), want len=%d", len(got), err, len(spacedPayload))
	}
	if !ls.Exists(ctx, KindCovers, " r131 cover file.bin ") {
		t.Fatal("Exists(spaced name) = false, want true")
	}
	sum := sha256.Sum256(spacedPayload)
	if meta, err := ls.Stat(ctx, KindCovers, "r131 cover file.bin"); err != nil || meta.ETag != hex.EncodeToString(sum[:]) {
		t.Fatalf("Stat(spaced name) = (%+v, %v), want etag=%s", meta, err, hex.EncodeToString(sum[:]))
	}
	rc, _, err := ls.OpenReader(ctx, KindCovers, "r131 cover file.bin")
	if err != nil {
		t.Fatalf("OpenReader(spaced name): %v", err)
	}
	if err := rc.Close(); err != nil {
		t.Fatalf("OpenReader early Close: %v", err)
	}
	var one [1]byte
	if _, err := rc.Read(one[:]); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("Read after early Close = %v, want os.ErrClosed", err)
	}

	// Cross-kind isolation: identical filenames do not collide across covers, shared/covers, and scans.
	sharedName := "r131-shared-name.bin"
	payloads := map[string][]byte{
		KindCovers:       bytes.Repeat([]byte("C"), 70),
		KindSharedCovers: bytes.Repeat([]byte("H"), 70),
		KindScans:        bytes.Repeat([]byte("S"), 70),
	}
	for kind, p := range payloads {
		if err := ls.Put(ctx, kind, sharedName, p, ""); err != nil {
			t.Fatalf("Put(%s): %v", kind, err)
		}
	}
	if err := ls.Delete(ctx, KindSharedCovers, sharedName); err != nil {
		t.Fatalf("Delete(KindSharedCovers): %v", err)
	}
	if ls.Exists(ctx, KindSharedCovers, sharedName) {
		t.Fatal("KindSharedCovers still exists after Delete")
	}
	for _, kind := range []string{KindCovers, KindScans} {
		data, _, err := ls.Get(ctx, kind, sharedName)
		if err != nil || !bytes.Equal(data, payloads[kind]) {
			t.Fatalf("Get(%s) after deleting other kind = (len=%d, %v)", kind, len(data), err)
		}
	}
	assertNoTempFilesR131(t, dir)
}

func TestBlobR131_GCSStoreBoundariesTenantIsolationAndETag(t *testing.T) {
	t.Parallel()

	// NewGCSStore rejects nil/cancelled context and malformed bucket names before dialing GCS.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := NewGCSStore(cancelled, "valid-bucket-r131"); !errors.Is(err, context.Canceled) {
		t.Fatalf("NewGCSStore(cancelled) = %v, want context.Canceled", err)
	}
	for _, badBucket := range []string{
		"",
		"   ",
		"ab",
		strings.Repeat("b", 223),
		"bad..bucket",
		".leading-dot",
		"trailing-dot.",
		"-leading-dash",
		"trailing-dash-",
		"bad/slash",
		`bad\slash`,
		"bad?query",
		"bad#frag",
		"bad%20pct",
		"bad\x00ctrl",
		"bad\u200bzwsp",
		"bad\u00a0nbsp",
		"bad\xffutf8",
	} {
		if _, err := NewGCSStore(nil, badBucket); err == nil {
			t.Errorf("NewGCSStore(%q) succeeded, want error", badBucket)
		}
	}

	g, tr := newTestGCSStore(t)
	g.RequireTenantUID = true
	ctx := context.Background()
	payload := bytes.Repeat([]byte("r131-gcs-"), 12) // 108 bytes

	// RequireTenantUID blocks default/empty UID on covers and scans, but still permits shared/covers.
	for _, kind := range []string{KindCovers, KindScans} {
		for _, noTenant := range []context.Context{ctx, db.WithUserID(ctx, db.DefaultUserID)} {
			if err := g.Put(noTenant, kind, "r131.bin", payload, "application/octet-stream"); err == nil {
				t.Errorf("Put(%s, no tenant) succeeded, want error", kind)
			}
			if _, _, err := g.Get(noTenant, kind, "r131.bin"); err == nil {
				t.Errorf("Get(%s, no tenant) succeeded, want error", kind)
			}
			if _, err := g.Stat(noTenant, kind, "r131.bin"); err == nil {
				t.Errorf("Stat(%s, no tenant) succeeded, want error", kind)
			}
			if rc, _, err := g.OpenReader(noTenant, kind, "r131.bin"); err == nil {
				_ = rc.Close()
				t.Errorf("OpenReader(%s, no tenant) succeeded, want error", kind)
			}
			if g.Exists(noTenant, kind, "r131.bin") {
				t.Errorf("Exists(%s, no tenant) = true, want false", kind)
			}
			if err := g.Delete(noTenant, kind, "r131.bin"); err == nil {
				t.Errorf("Delete(%s, no tenant) succeeded, want error", kind)
			}
		}
	}
	if err := g.Put(ctx, KindSharedCovers, "public-r131.bin", payload, "application/octet-stream"); err != nil {
		t.Fatalf("Put(KindSharedCovers, RequireTenantUID=true, no uid): %v", err)
	}

	// Exact tenant UID length boundary (128 accepted, 129 rejected) and invalid UID characters.
	maxUID := strings.Repeat("u", 128)
	if err := g.Put(db.WithUserID(ctx, maxUID), KindCovers, "edge.bin", payload, "application/octet-stream"); err != nil {
		t.Fatalf("Put(128-byte UID): %v", err)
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
		"a%2fb",
		"a\u200bb",
		"a b",
		"a\xffb",
	} {
		if err := g.Put(db.WithUserID(ctx, badUID), KindCovers, "bad.bin", payload, "application/octet-stream"); err == nil {
			t.Errorf("Put(badUID=%q) succeeded, want error", badUID)
		}
	}

	// Strict tenant isolation for covers and scans.
	ctxA := db.WithUserID(ctx, "tenant-a-r131")
	ctxB := db.WithUserID(ctx, "tenant-b-r131")
	payloadA := bytes.Repeat([]byte("A"), 80)
	payloadB := bytes.Repeat([]byte("B"), 80)
	for _, kind := range []string{KindCovers, KindScans} {
		if err := g.Put(ctxA, kind, "iso.bin", payloadA, "application/octet-stream"); err != nil {
			t.Fatalf("Put(A, %s): %v", kind, err)
		}
		if g.Exists(ctxB, kind, "iso.bin") {
			t.Fatalf("tenant B saw tenant A %s object", kind)
		}
		if _, _, err := g.Get(ctxB, kind, "iso.bin"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("Get(B, %s) = %v, want os.ErrNotExist", kind, err)
		}
		if err := g.Put(ctxB, kind, "iso.bin", payloadB, "application/octet-stream"); err != nil {
			t.Fatalf("Put(B, %s): %v", kind, err)
		}
		if err := g.Delete(ctxA, kind, "iso.bin"); err != nil {
			t.Fatalf("Delete(A, %s): %v", kind, err)
		}
		if gotB, _, err := g.Get(ctxB, kind, "iso.bin"); err != nil || !bytes.Equal(gotB, payloadB) {
			t.Fatalf("Get(B, %s) after A delete = (len=%d, %v)", kind, len(gotB), err)
		}
	}
	// Missing Delete is idempotent.
	if err := g.Delete(ctxA, KindCovers, "never-existed.bin"); err != nil {
		t.Fatalf("Delete(missing) = %v, want nil", err)
	}

	// isValidGCSContentType / sanitizeGCSETag exact boundaries.
	exactCT := "application/octet-stream; p=" + strings.Repeat("v", 256-len("application/octet-stream; p="))
	if !isValidGCSContentType(exactCT) {
		t.Fatalf("isValidGCSContentType(len=%d) = false, want true", len(exactCT))
	}
	if isValidGCSContentType(exactCT + "x") {
		t.Fatalf("isValidGCSContentType(len=%d) = true, want false", len(exactCT)+1)
	}

	exactETag := strings.Repeat("e", 256)
	if got := sanitizeGCSETag(exactETag); got != exactETag {
		t.Fatalf("sanitizeGCSETag(256) len=%d, want 256", len(got))
	}
	if got := sanitizeGCSETag(`"` + strings.Repeat("e", 254) + `"`); got != strings.Repeat("e", 254) {
		t.Fatalf("sanitizeGCSETag(quoted 256) len=%d, want 254", len(got))
	}
	for _, badETag := range []string{
		strings.Repeat("e", 257),
		`"` + strings.Repeat("e", 255) + `"`,
		`W/"weak"`,
		`""`,
		`"`,
		`"a"b"`,
		`"a\b"`,
		"a,b",
		"a;b",
		"a b",
		"abc\x7f",
		"abc\u00e9",
	} {
		if got := sanitizeGCSETag(badETag); got != "" {
			t.Errorf("sanitizeGCSETag(%q) = %q, want empty", badETag, got)
		}
	}

	// Stat with invalid weak ETag rejects the weak ETag and falls back to the fake server's decimal Generation;
	// size -2 is rejected across Get/Stat/OpenReader.
	tr.setObject("shared/covers/empty-etag.bin", &fakeGCSObject{
		data:        payload,
		contentType: "application/octet-stream",
		etag:        `W/"weak"`,
		generation:  0,
	})
	if m, err := g.Stat(ctx, KindSharedCovers, "empty-etag.bin"); err != nil || m.ETag == "" || strings.Contains(m.ETag, "weak") {
		t.Fatalf("Stat(weak etag, gen=0) = (%+v, %v), want decimal generation fallback", m, err)
	}
	tr.customReadBody = func(key string) (io.ReadCloser, int64, string) {
		if key == "shared/covers/neg2.bin" {
			return io.NopCloser(bytes.NewReader(payload)), -2, "application/octet-stream"
		}
		return nil, 0, ""
	}
	tr.setObject("shared/covers/neg2.bin", &fakeGCSObject{
		data:    payload,
		size:    -2,
		sizeSet: true,
	})
	if _, _, err := g.Get(ctx, KindSharedCovers, "neg2.bin"); err == nil {
		t.Fatal("Get(size=-2) succeeded, want error")
	}
	if _, err := g.Stat(ctx, KindSharedCovers, "neg2.bin"); err == nil {
		t.Fatal("Stat(size=-2) succeeded, want error")
	}
	if rc, _, err := g.OpenReader(ctx, KindSharedCovers, "neg2.bin"); err == nil {
		_ = rc.Close()
		t.Fatal("OpenReader(size=-2) succeeded, want error")
	}
	tr.customReadBody = nil

	// OpenReader sniffing on 0, 1, 511, 512, 513 bytes with empty ContentType.
	for _, size := range []int{0, 1, 511, 512, 513} {
		data := bytes.Repeat([]byte("Z"), size)
		name := fmt.Sprintf("sniff-r131-%d.txt", size)
		tr.setObject("shared/covers/"+name, &fakeGCSObject{data: data})
		rc, meta, err := g.OpenReader(ctx, KindSharedCovers, name)
		if err != nil {
			t.Fatalf("OpenReader(%s): %v", name, err)
		}
		got, rErr := io.ReadAll(rc)
		_ = rc.Close()
		wantCT := http.DetectContentType(data[:min(len(data), 512)])
		if rErr != nil || !bytes.Equal(got, data) || meta.ContentType != wantCT || meta.Size != int64(size) {
			t.Fatalf("OpenReader(%s) = (err=%v len=%d meta=%+v), want len=%d ct=%q", name, rErr, len(got), meta, size, wantCT)
		}
	}

	// Direct struct with invalid bucket name fails objectKey even with valid client.
	badBucketStore := &GCSStore{client: g.client, bucket: "invalid..bucket"}
	if err := badBucketStore.Put(ctx, KindSharedCovers, "r131.bin", payload, ""); err == nil {
		t.Fatal("Put(invalid struct bucket) succeeded, want error")
	}
}

func TestBlobR131_BoundedReadCloserAndConcurrentRace(t *testing.T) {
	t.Parallel()

	// Zero-byte Read(nil)/Read(buf[:0]) always returns (0, nil) without probing.
	probeErr := errors.New("probe fault r131")
	src := &scriptedReader{
		steps: []scriptReadResult{
			{data: []byte("abc"), err: nil},
			{data: nil, err: nil},      // (0, nil) probe when remaining == 0 must not latch
			{data: nil, err: probeErr}, // transient probe error must not latch
			{data: []byte("x"), err: io.EOF},
		},
	}
	rc := &boundedReadCloser{r: src, c: src, remaining: 3, errMsg: "r131 limit exceeded"}
	if n, err := rc.Read(nil); n != 0 || err != nil {
		t.Fatalf("Read(nil) = (%d, %v), want (0, nil)", n, err)
	}
	buf := make([]byte, 8)
	if n, err := rc.Read(buf); n != 3 || string(buf[:n]) != "abc" || err != nil {
		t.Fatalf("Read(abc) = (%d, %q, %v)", n, string(buf[:n]), err)
	}
	if n, err := rc.Read(buf[:0]); n != 0 || err != nil || src.idx != 1 {
		t.Fatalf("Read(empty) at remaining=0 = (%d, %v, idx=%d), want (0, nil, 1)", n, err, src.idx)
	}
	if n, err := rc.Read(buf); n != 0 || err != nil {
		t.Fatalf("probe (0, nil) = (%d, %v), want (0, nil)", n, err)
	}
	if n, err := rc.Read(buf); n != 0 || !errors.Is(err, probeErr) {
		t.Fatalf("probe (0, err) = (%d, %v), want probeErr", n, err)
	}
	if n, err := rc.Read(buf); n != 0 || err == nil || err.Error() != "r131 limit exceeded" {
		t.Fatalf("probe (1, EOF) = (%d, %v), want exceeded error", n, err)
	}
	if n, err := rc.Read(buf); n != 0 || err == nil || err.Error() != "r131 limit exceeded" || src.idx != 4 {
		t.Fatalf("post-exceeded = (%d, %v, idx=%d), want latched exceeded error", n, err, src.idx)
	}
	if n, err := rc.Read(nil); n != 0 || err != nil {
		t.Fatalf("Read(nil) after exceeded = (%d, %v), want (0, nil)", n, err)
	}
	_ = rc.Close()

	// Concurrent mixed LocalStore and GCSStore operations under -race.
	ctx := context.Background()
	localDir := t.TempDir()
	ls := NewLocalStore(localDir)
	defer ls.Close()

	g, _ := newTestGCSStore(t)
	g.RequireTenantUID = true
	kinds := []string{KindCovers, KindSharedCovers, KindScans}

	var wg sync.WaitGroup
	errCh := make(chan error, 32)
	for w := 0; w < 6; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			tCtx := db.WithUserID(ctx, fmt.Sprintf("r131-tenant-%d", id%3))
			data := bytes.Repeat([]byte{byte('a' + id)}, 96)
			for i := 0; i < 20; i++ {
				kind := kinds[(id+i)%len(kinds)]
				name := fmt.Sprintf("race-r131-%d.bin", i%4)
				if err := ls.Put(ctx, kind, name, data, ""); err != nil {
					errCh <- fmt.Errorf("local Put: %w", err)
					return
				}
				if err := g.Put(tCtx, kind, name, data, "application/octet-stream"); err != nil {
					errCh <- fmt.Errorf("gcs Put: %w", err)
					return
				}
				_ = ls.Exists(ctx, kind, name)
				_ = g.Exists(tCtx, kind, name)
				if r, _, err := ls.OpenReader(ctx, kind, name); err == nil {
					_, _ = io.ReadAll(r)
					_ = r.Close()
				}
				if r, _, err := g.OpenReader(tCtx, kind, name); err == nil {
					_, _ = io.ReadAll(r)
					_ = r.Close()
				}
				if i%5 == 0 {
					if err := ls.Delete(ctx, kind, name); err != nil {
						errCh <- fmt.Errorf("local Delete: %w", err)
						return
					}
					if err := g.Delete(tCtx, kind, name); err != nil {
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
		t.Fatal(err)
	}
	assertNoTempFilesR131(t, localDir)
}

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

	"cloud.google.com/go/storage"
	"github.com/jpaquay/shelfbox/internal/db"
)

type scriptReadResult struct {
	data []byte
	err  error
}

type scriptedReader struct {
	steps  []scriptReadResult
	idx    int
	closed bool
}

func (s *scriptedReader) Read(p []byte) (int, error) {
	if s.idx >= len(s.steps) {
		return 0, io.EOF
	}
	step := s.steps[s.idx]
	s.idx++
	n := copy(p, step.data)
	return n, step.err
}

func (s *scriptedReader) Close() error {
	s.closed = true
	return nil
}

func TestBlobR122_BoundedReadCloserEdgeContracts(t *testing.T) {
	t.Parallel()

	// Exact boundary with EOF latches EOF so subsequent reads do not probe again.
	exactSrc := &scriptedReader{
		steps: []scriptReadResult{
			{data: []byte("abcd"), err: io.EOF},
			{data: []byte("unexpected"), err: nil},
		},
	}
	exactRC := &boundedReadCloser{r: exactSrc, c: exactSrc, remaining: 4, errMsg: "limit exceeded"}
	buf := make([]byte, 8)
	n, err := exactRC.Read(buf)
	if n != 4 || string(buf[:n]) != "abcd" || !errors.Is(err, io.EOF) {
		t.Fatalf("exact read = (%d, %q, %v), want (4, abcd, EOF)", n, string(buf[:n]), err)
	}
	// Zero-length read is a no-op even after EOF.
	if n0, err0 := exactRC.Read(nil); n0 != 0 || err0 != nil {
		t.Fatalf("zero-len read after EOF = (%d, %v), want (0, nil)", n0, err0)
	}
	if n2, err2 := exactRC.Read(buf); n2 != 0 || !errors.Is(err2, io.EOF) || exactSrc.idx != 1 {
		t.Fatalf("post-EOF read = (%d, %v, idx=%d), want (0, EOF, idx=1)", n2, err2, exactSrc.idx)
	}
	_ = exactRC.Close()
	if !exactSrc.closed {
		t.Fatal("expected underlying closer to be called")
	}

	// Probe returning (0, nil) neither latches EOF nor exceeded; transient probe error propagates without latching.
	transientErr := errors.New("temporary read failure")
	probeSrc := &scriptedReader{
		steps: []scriptReadResult{
			{data: nil, err: nil},
			{data: nil, err: transientErr},
			{data: []byte("x"), err: io.EOF},
		},
	}
	probeRC := &boundedReadCloser{r: probeSrc, c: probeSrc, remaining: 0, errMsg: "limit exceeded"}
	if n, err := probeRC.Read(buf); n != 0 || err != nil {
		t.Fatalf("probe (0, nil) = (%d, %v), want (0, nil)", n, err)
	}
	if n, err := probeRC.Read(buf); n != 0 || !errors.Is(err, transientErr) {
		t.Fatalf("probe transient = (%d, %v), want (0, transientErr)", n, err)
	}
	if n, err := probeRC.Read(buf); n != 0 || err == nil || !strings.Contains(err.Error(), "limit exceeded") {
		t.Fatalf("probe overflow = (%d, %v), want limit exceeded", n, err)
	}
	// Exceeded error remains latched for subsequent non-empty reads while zero-len Read returns (0, nil).
	if n0, err0 := probeRC.Read(buf[:0]); n0 != 0 || err0 != nil {
		t.Fatalf("zero-len read after exceeded = (%d, %v), want (0, nil)", n0, err0)
	}
	if n, err := probeRC.Read(buf); n != 0 || err == nil || !strings.Contains(err.Error(), "limit exceeded") {
		t.Fatalf("latched exceeded read = (%d, %v), want limit exceeded", n, err)
	}

	// Partial multi-chunk read clamps p to remaining.
	chunkSrc := &scriptedReader{
		steps: []scriptReadResult{
			{data: []byte("123456"), err: nil},
			{data: []byte("78"), err: nil},
			{data: nil, err: io.EOF},
		},
	}
	chunkRC := &boundedReadCloser{r: chunkSrc, c: chunkSrc, remaining: 5, errMsg: "limit exceeded"}
	n1, err1 := chunkRC.Read(buf)
	if n1 != 5 || string(buf[:n1]) != "12345" || err1 != nil {
		t.Fatalf("clamped read = (%d, %q, %v), want (5, 12345, nil)", n1, string(buf[:n1]), err1)
	}
	n2, err2 := chunkRC.Read(buf)
	if n2 != 0 || err2 == nil || !strings.Contains(err2.Error(), "limit exceeded") {
		t.Fatalf("overflow read = (%d, %v), want limit exceeded", n2, err2)
	}
}

func TestBlobR122_LocalStoreSizeAndPathGuards(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dir := t.TempDir()
	ls := NewLocalStore(dir)
	defer ls.Close()

	// Exact header-sniffing boundaries for Stat and OpenReader.
	for _, size := range []int{0, 511, 512, 513} {
		data := bytes.Repeat([]byte("R"), size)
		name := fmt.Sprintf("r122-size-%d.txt", size)
		if err := ls.Put(ctx, KindCovers, name, data, "text/plain"); err != nil {
			t.Fatalf("Put(%s): %v", name, err)
		}
		meta, err := ls.Stat(ctx, KindCovers, name)
		if err != nil {
			t.Fatalf("Stat(%s): %v", name, err)
		}
		sum := sha256.Sum256(data)
		wantCT := http.DetectContentType(data[:min(len(data), 512)])
		if meta.Size != int64(size) || meta.ETag != hex.EncodeToString(sum[:]) || meta.ContentType != wantCT {
			t.Fatalf("Stat(%s) = %+v, want size=%d ct=%q etag=%q", name, meta, size, wantCT, hex.EncodeToString(sum[:]))
		}
		rc, rMeta, err := ls.OpenReader(ctx, KindCovers, name)
		if err != nil {
			t.Fatalf("OpenReader(%s): %v", name, err)
		}
		got, rErr := io.ReadAll(rc)
		_ = rc.Close()
		if rErr != nil || !bytes.Equal(got, data) || rMeta.Size != int64(size) || rMeta.ContentType != wantCT {
			t.Fatalf("OpenReader(%s) mismatch: rErr=%v len=%d meta=%+v", name, rErr, len(got), rMeta)
		}
	}

	// Missing dataDir Delete returns nil cleanly.
	missingDirStore := NewLocalStore(filepath.Join(t.TempDir(), "does-not-exist"))
	if err := missingDirStore.Delete(ctx, KindCovers, "r122-none.bin"); err != nil {
		t.Fatalf("Delete on missing dataDir = %v, want nil", err)
	}

	// dataDir pointing to a regular file fails Put.
	regularDataDir := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(regularDataDir, []byte("file"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	fileDirStore := NewLocalStore(regularDataDir)
	if err := fileDirStore.Put(ctx, KindCovers, "r122.bin", []byte("abc"), ""); err == nil {
		t.Fatal("Put with regular-file dataDir succeeded, want error")
	}

	// checkNoSymlinkComponents rejects non-directory intermediate path via Lstat/ENOTDIR or handles dots.
	rootDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(rootDir, "covers"), []byte("blocker"), 0o600); err != nil {
		t.Fatalf("WriteFile covers blocker: %v", err)
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer root.Close()
	if err := checkNoSymlinkComponents(root, "./covers/r122.bin"); err == nil {
		t.Fatal("checkNoSymlinkComponents succeeded with regular-file intermediate component, want error")
	}

	// LocalStore operations fail when intermediate kind path is a regular file or target is a directory.
	blockerStore := NewLocalStore(rootDir)
	if _, _, err := blockerStore.Get(ctx, KindCovers, "r122.bin"); err == nil {
		t.Fatal("Get with file intermediate component succeeded, want error")
	}
	if _, err := blockerStore.Stat(ctx, KindCovers, "r122.bin"); err == nil {
		t.Fatal("Stat with file intermediate component succeeded, want error")
	}
	if rc, _, err := blockerStore.OpenReader(ctx, KindCovers, "r122.bin"); err == nil {
		_ = rc.Close()
		t.Fatal("OpenReader with file intermediate component succeeded, want error")
	}
	if err := blockerStore.Delete(ctx, KindCovers, "r122.bin"); err == nil {
		t.Fatal("Delete with file intermediate component succeeded, want error")
	}

	targetDir := filepath.Join(dir, "covers", "dir-target")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("MkdirAll targetDir: %v", err)
	}
	if err := ls.Put(ctx, KindCovers, "dir-target", []byte("abc"), ""); err == nil {
		t.Fatal("Put over directory target succeeded, want error")
	}
	if err := ls.Delete(ctx, KindCovers, "dir-target"); err == nil {
		t.Fatal("Delete on directory target succeeded, want error")
	}
	if _, _, err := ls.Get(ctx, KindCovers, "dir-target"); err == nil {
		t.Fatal("Get on directory target succeeded, want error")
	}
}

func TestBlobR122_GCSStoreValidatorsAndFaultPaths(t *testing.T) {
	t.Parallel()

	// Bucket name validation boundaries.
	bucketCases := []struct {
		name string
		want bool
	}{
		{"ab", false},
		{"abc", true},
		{strings.Repeat("b", 222), true},
		{strings.Repeat("b", 223), false},
		{".bucket", false},
		{"bucket.", false},
		{"-bucket", false},
		{"bucket-", false},
		{"bad..bucket", false},
		{"bad/bucket", false},
		{"bad?bucket", false},
		{"bad bucket", false},
		{"bad\u200bbucket", false},
		{string([]byte{0xff, 'a', 'b', 'c'}), false},
	}
	for _, tc := range bucketCases {
		if got := isValidBucketName(tc.name); got != tc.want {
			t.Errorf("isValidBucketName(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}

	// Tenant UID validation boundaries.
	uidCases := []struct {
		uid  string
		want bool
	}{
		{"", false},
		{"u", true},
		{strings.Repeat("u", 128), true},
		{strings.Repeat("u", 129), false},
		{".", false},
		{"..", false},
		{"a..b", false},
		{"u/1", false},
		{"u:1", false},
		{"u 1", false},
		{"u\u202e1", false},
		{string([]byte{0xff, 'u'}), false},
	}
	for _, tc := range uidCases {
		if got := isValidTenantUID(tc.uid); got != tc.want {
			t.Errorf("isValidTenantUID(%q) = %v, want %v", tc.uid, got, tc.want)
		}
	}

	// ETag sanitization boundaries.
	etagCases := []struct {
		raw  string
		want string
	}{
		{"", ""},
		{`""`, ""},
		{"   ", ""},
		{`"clean-etag"`, "clean-etag"},
		{"unquoted-etag", "unquoted-etag"},
		{strings.Repeat("e", 256), strings.Repeat("e", 256)},
		{strings.Repeat("e", 257), ""},
		{"bad etag", ""},
		{"bad,etag", ""},
		{"bad;etag", ""},
		{`bad\etag`, ""},
		{"bad\x7fetag", ""},
		{"bad\u00a0etag", ""},
		{string([]byte{0xff, 'e'}), ""},
	}
	for _, tc := range etagCases {
		if got := sanitizeGCSETag(tc.raw); got != tc.want {
			t.Errorf("sanitizeGCSETag(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	ctx := context.Background()
	g, tr := newTestGCSStore(t)
	g.RequireTenantUID = true

	// Shared covers bypass RequireTenantUID; tenant-scoped kinds require valid non-default UID.
	payload := bytes.Repeat([]byte("dummy-r122-gcs-"), 5)
	if err := g.Put(ctx, KindSharedCovers, "shared-r122.png", payload, "Image/PNG; charset=binary"); err != nil {
		t.Fatalf("Put shared cover with RequireTenantUID=true: %v", err)
	}
	if err := g.Put(ctx, KindCovers, "denied-r122.png", payload, "image/png"); err == nil {
		t.Fatal("Put KindCovers without tenant UID succeeded with RequireTenantUID=true")
	}
	if err := g.Put(ctx, KindScans, "denied-r122.png", payload, "image/png"); err == nil {
		t.Fatal("Put KindScans without tenant UID succeeded with RequireTenantUID=true")
	}

	// Stat with no MD5, no ETag, and Generation 0 returns empty ETag.
	tr.setObject("shared/covers/no-etag.bin", &fakeGCSObject{
		data:       payload,
		generation: 0,
	})
	// Force generation back to 0 after setObject assigns one.
	tr.mu.Lock()
	tr.objects["shared/covers/no-etag.bin"].generation = 0
	tr.mu.Unlock()
	noETagMeta, err := g.Stat(ctx, KindSharedCovers, "no-etag.bin")
	if err != nil {
		t.Fatalf("Stat no-etag: %v", err)
	}
	if noETagMeta.ETag != "" {
		t.Fatalf("Stat no-etag ETag = %q, want empty", noETagMeta.ETag)
	}

	// Missing object behavior: Get/Stat/OpenReader -> os.ErrNotExist; Delete -> nil.
	if _, _, err := g.Get(ctx, KindSharedCovers, "missing-r122.bin"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Get missing = %v, want os.ErrNotExist", err)
	}
	if _, err := g.Stat(ctx, KindSharedCovers, "missing-r122.bin"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Stat missing = %v, want os.ErrNotExist", err)
	}
	if rc, _, err := g.OpenReader(ctx, KindSharedCovers, "missing-r122.bin"); !errors.Is(err, os.ErrNotExist) {
		if rc != nil {
			_ = rc.Close()
		}
		t.Fatalf("OpenReader missing = %v, want os.ErrNotExist", err)
	}
	if err := g.Delete(ctx, KindSharedCovers, "missing-r122.bin"); err != nil {
		t.Fatalf("Delete missing = %v, want nil", err)
	}

	// OpenReader with chunked/unknown size (-1) succeeds cleanly within limit.
	tr.setObject("shared/covers/chunked-r122.bin", &fakeGCSObject{
		data:        payload,
		contentType: "application/octet-stream",
		size:        -1,
		sizeSet:     true,
	})
	tr.customReadBody = func(key string) (io.ReadCloser, int64, string) {
		if key == "shared/covers/chunked-r122.bin" {
			return io.NopCloser(bytes.NewReader(payload)), -1, "application/octet-stream"
		}
		return nil, 0, ""
	}
	rc, cMeta, err := g.OpenReader(ctx, KindSharedCovers, "chunked-r122.bin")
	if err != nil {
		t.Fatalf("OpenReader chunked: %v", err)
	}
	gotChunked, rErr := io.ReadAll(rc)
	_ = rc.Close()
	if rErr != nil || !bytes.Equal(gotChunked, payload) || cMeta.Size != -1 {
		t.Fatalf("OpenReader chunked mismatch: rErr=%v len=%d meta=%+v", rErr, len(gotChunked), cMeta)
	}

	// Put surfaces transport error cleanly during upload.
	tr.beforeRoundTrip = func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPost || req.Method == http.MethodPut {
			return nil, errors.New("injected upload failure")
		}
		return nil, nil
	}
	defer func() { tr.beforeRoundTrip = nil }()
	if err := g.Put(ctx, KindSharedCovers, "fail-r122.bin", payload, "application/octet-stream"); err == nil {
		t.Fatal("Put with failing transport succeeded, want error")
	}

	// Ensure storage sentinel stays aligned with package handling.
	if errors.Is(os.ErrNotExist, storage.ErrObjectNotExist) {
		t.Fatal("unexpected sentinel aliasing between os.ErrNotExist and storage.ErrObjectNotExist")
	}
}

func TestBlobR122_LocalAndGCSConcurrentTenantRace(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	ls := NewLocalStore(t.TempDir())
	defer ls.Close()

	gTenant, _ := newTestGCSStore(t)
	gTenant.RequireTenantUID = true
	gDefault, _ := newTestGCSStore(t)

	kinds := []string{KindCovers, KindSharedCovers, KindScans}

	var wg sync.WaitGroup
	errCh := make(chan error, 32)

	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			tenantCtx := db.WithUserID(ctx, fmt.Sprintf("tenant-r122-%d", id))
			payload := bytes.Repeat([]byte(fmt.Sprintf("r122-race-%d-", id)), 7)

			for i := 0; i < 20; i++ {
				kind := kinds[(id+i)%len(kinds)]
				name := fmt.Sprintf("obj-r122-%d-%d.bin", id, i%3)

				if err := ls.Put(tenantCtx, kind, name, payload, ""); err != nil {
					errCh <- fmt.Errorf("local Put: %w", err)
					return
				}
				rc, meta, err := ls.OpenReader(tenantCtx, kind, name)
				if err != nil {
					errCh <- fmt.Errorf("local OpenReader: %w", err)
					return
				}
				var out bytes.Buffer
				small := make([]byte, 13)
				for {
					n, rErr := rc.Read(small)
					if n > 0 {
						out.Write(small[:n])
					}
					if errors.Is(rErr, io.EOF) {
						break
					}
					if rErr != nil {
						_ = rc.Close()
						errCh <- fmt.Errorf("local Read: %w", rErr)
						return
					}
				}
				_ = rc.Close()
				if !bytes.Equal(out.Bytes(), payload) || meta.Size != int64(len(payload)) {
					errCh <- fmt.Errorf("local stream mismatch for %s/%s", kind, name)
					return
				}

				if err := gTenant.Put(tenantCtx, kind, name, payload, "application/octet-stream"); err != nil {
					errCh <- fmt.Errorf("gcs tenant Put: %w", err)
					return
				}
				if got, _, err := gTenant.Get(tenantCtx, kind, name); err != nil || !bytes.Equal(got, payload) {
					errCh <- fmt.Errorf("gcs tenant Get mismatch: %v", err)
					return
				}
				if err := gDefault.Put(ctx, kind, name, payload, "application/octet-stream"); err != nil {
					errCh <- fmt.Errorf("gcs default Put: %w", err)
					return
				}
				if !gDefault.Exists(ctx, kind, name) {
					errCh <- fmt.Errorf("gcs default Exists false for %s/%s", kind, name)
					return
				}
				if i%3 == 0 {
					if err := ls.Delete(tenantCtx, kind, name); err != nil {
						errCh <- fmt.Errorf("local Delete: %w", err)
						return
					}
					if err := gTenant.Delete(tenantCtx, kind, name); err != nil {
						errCh <- fmt.Errorf("gcs tenant Delete: %w", err)
						return
					}
					if err := gDefault.Delete(ctx, kind, name); err != nil {
						errCh <- fmt.Errorf("gcs default Delete: %w", err)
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
}

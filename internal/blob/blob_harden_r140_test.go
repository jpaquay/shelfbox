package blob

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/jpaquay/shelfbox/internal/db"
)

type r140Step struct {
	data []byte
	err  error
}

type r140ScriptedReader struct {
	mu     sync.Mutex
	steps  []r140Step
	idx    int
	calls  atomic.Int64
	closed atomic.Bool
}

func (r *r140ScriptedReader) Read(p []byte) (int, error) {
	r.calls.Add(1)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.idx >= len(r.steps) {
		return 0, io.EOF
	}
	step := r.steps[r.idx]
	r.idx++
	n := copy(p, step.data)
	return n, step.err
}

func (r *r140ScriptedReader) Close() error {
	r.closed.Store(true)
	return nil
}

func TestBlobR140_LocalStoreBoundarySizesCancelAndSymlinkDir(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Exact Exists threshold: 59 bytes -> false, 60 bytes -> true; empty 0-byte blob lifecycle.
	store := NewLocalStore(t.TempDir())
	data0 := []byte{}
	data59 := bytes.Repeat([]byte("a"), 59)
	data60 := bytes.Repeat([]byte("b"), 60)

	if err := store.Put(ctx, KindCovers, "empty.bin", data0, ""); err != nil {
		t.Fatalf("Put empty: %v", err)
	}
	if store.Exists(ctx, KindCovers, "empty.bin") {
		t.Fatal("Exists(0 bytes) = true, want false")
	}
	got0, ct0, err := store.Get(ctx, KindCovers, "empty.bin")
	if err != nil || len(got0) != 0 || ct0 == "" {
		t.Fatalf("Get(empty) = (len=%d ct=%q err=%v), want empty with sniffed type", len(got0), ct0, err)
	}
	meta0, err := store.Stat(ctx, KindCovers, "empty.bin")
	emptySum := sha256.Sum256(nil)
	if err != nil || meta0.Size != 0 || meta0.ETag != hex.EncodeToString(emptySum[:]) {
		t.Fatalf("Stat(empty) = (%+v err=%v), want size=0 and empty sha256", meta0, err)
	}
	rc0, rmeta0, err := store.OpenReader(ctx, KindCovers, "empty.bin")
	if err != nil || rmeta0.Size != 0 {
		t.Fatalf("OpenReader(empty) = (%+v err=%v), want size=0", rmeta0, err)
	}
	body0, err := io.ReadAll(rc0)
	_ = rc0.Close()
	if err != nil || len(body0) != 0 {
		t.Fatalf("ReadAll(empty) = (len=%d err=%v), want 0 bytes", len(body0), err)
	}
	if err := store.Delete(ctx, KindCovers, "empty.bin"); err != nil {
		t.Fatalf("Delete(empty): %v", err)
	}

	if err := store.Put(ctx, KindCovers, "size59.bin", data59, ""); err != nil {
		t.Fatalf("Put 59: %v", err)
	}
	if store.Exists(ctx, KindCovers, "size59.bin") {
		t.Fatal("Exists(59 bytes) = true, want false")
	}
	if err := store.Put(ctx, KindCovers, "size60.bin", data60, ""); err != nil {
		t.Fatalf("Put 60: %v", err)
	}
	if !store.Exists(ctx, KindCovers, "size60.bin") {
		t.Fatal("Exists(60 bytes) = false, want true")
	}

	// Put with canceled ctx or oversized payload must not create dataDir.
	cancelDir := filepath.Join(t.TempDir(), "not-created-cancel")
	cancelStore := NewLocalStore(cancelDir)
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := cancelStore.Put(canceledCtx, KindCovers, "a.bin", data60, ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("Put(canceled) = %v, want context.Canceled", err)
	}
	if _, err := os.Stat(cancelDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cancelDir should not exist after canceled Put, stat err=%v", err)
	}

	oversizeDir := filepath.Join(t.TempDir(), "not-created-oversize")
	oversizeStore := NewLocalStore(oversizeDir)
	if err := oversizeStore.Put(ctx, KindCovers, "big.bin", make([]byte, maxBlobWriteBytes+1), ""); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("Put(oversize) = %v, want exceeds error", err)
	}
	if _, err := os.Stat(oversizeDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("oversizeDir should not exist after rejected oversize Put, stat err=%v", err)
	}

	// Delete on non-existent dataDir is a clean no-op.
	if err := NewLocalStore(filepath.Join(t.TempDir(), "missing-root")).Delete(ctx, KindScans, "none.bin"); err != nil {
		t.Fatalf("Delete(missing dataDir) = %v, want nil", err)
	}

	// ASCII space-trimmed filename writes to trimmed base; non-ASCII/format/line-sep rejected.
	if err := store.Put(ctx, KindSharedCovers, "  padded-r140.bin  ", data60, ""); err != nil {
		t.Fatalf("Put(padded ASCII): %v", err)
	}
	if !store.Exists(ctx, KindSharedCovers, "padded-r140.bin") {
		t.Fatal("expected trimmed shared cover to exist")
	}
	for _, bad := range []string{"\tbad.bin", "\u00a0bad.bin", "\u200bbad.bin", "\u2028bad.bin", "\u2029bad.bin", "bad\x00.bin", "bad/sub.bin", `bad\sub.bin`, ".", "..", strings.Repeat("a", maxBlobFilenameLen+1)} {
		if err := store.Put(ctx, KindCovers, bad, data60, ""); err == nil {
			t.Fatalf("Put(bad=%q) succeeded, want error", bad)
		}
	}

	// Intermediate path component replaced by a regular file fails with ENOTDIR.
	fileParentDir := t.TempDir()
	sharedFile := filepath.Join(fileParentDir, "shared")
	if err := os.WriteFile(sharedFile, []byte("not-a-dir"), 0o644); err != nil {
		t.Fatalf("WriteFile shared: %v", err)
	}
	fileParentStore := NewLocalStore(fileParentDir)
	if _, _, err := fileParentStore.Get(ctx, KindSharedCovers, "x.bin"); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("Get(shared is regular file) = %v, want ENOTDIR", err)
	}
	if _, err := fileParentStore.Stat(ctx, KindSharedCovers, "x.bin"); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("Stat(shared is regular file) = %v, want ENOTDIR", err)
	}
	if err := fileParentStore.Delete(ctx, KindSharedCovers, "x.bin"); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("Delete(shared is regular file) = %v, want ENOTDIR", err)
	}

	// Overwriting an existing symlink or directory target fails without leaving temp files.
	guardDir := t.TempDir()
	coversDir := filepath.Join(guardDir, KindCovers)
	if err := os.MkdirAll(coversDir, 0o755); err != nil {
		t.Fatalf("MkdirAll covers: %v", err)
	}
	outside := filepath.Join(guardDir, "outside.txt")
	if err := os.WriteFile(outside, []byte("keep-r140"), 0o644); err != nil {
		t.Fatalf("WriteFile outside: %v", err)
	}
	symPath := filepath.Join(coversDir, "sym.bin")
	if err := os.Symlink(outside, symPath); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	dirTarget := filepath.Join(coversDir, "dir.bin")
	if err := os.Mkdir(dirTarget, 0o755); err != nil {
		t.Fatalf("Mkdir target: %v", err)
	}
	guardStore := NewLocalStore(guardDir)
	if err := guardStore.Put(ctx, KindCovers, "sym.bin", data60, ""); err == nil {
		t.Fatal("Put over symlink succeeded, want error")
	}
	if err := guardStore.Put(ctx, KindCovers, "dir.bin", data60, ""); err == nil {
		t.Fatal("Put over directory succeeded, want error")
	}
	if err := guardStore.Delete(ctx, KindCovers, "sym.bin"); err == nil {
		t.Fatal("Delete symlink succeeded, want error")
	}
	if err := guardStore.Delete(ctx, KindCovers, "dir.bin"); err == nil {
		t.Fatal("Delete directory succeeded, want error")
	}
	entries, err := os.ReadDir(coversDir)
	if err != nil {
		t.Fatalf("ReadDir covers: %v", err)
	}
	for _, ent := range entries {
		if strings.Contains(ent.Name(), ".tmp-") {
			t.Fatalf("unexpected leftover temp file: %s", ent.Name())
		}
	}
	gotOutside, err := os.ReadFile(outside)
	if err != nil || string(gotOutside) != "keep-r140" {
		t.Fatalf("outside file mutated: got=%q err=%v", string(gotOutside), err)
	}
}

func TestBlobR140_BoundedReadCloserContractEdges(t *testing.T) {
	t.Parallel()

	// Exact remaining delivered together with io.EOF latches EOF without probing again.
	r1 := &r140ScriptedReader{
		steps: []r140Step{
			{data: []byte("12345"), err: io.EOF},
			{data: []byte("X"), err: nil},
		},
	}
	b1 := &boundedReadCloser{r: r1, c: r1, remaining: 5, errMsg: "limit exceeded"}
	if n, err := b1.Read(nil); n != 0 || err != nil {
		t.Fatalf("Read(nil) = (%d, %v), want (0, nil)", n, err)
	}
	buf := make([]byte, 16)
	n, err := b1.Read(buf)
	if n != 5 || !errors.Is(err, io.EOF) {
		t.Fatalf("Read exact+EOF = (%d, %v), want (5, io.EOF)", n, err)
	}
	if n2, err2 := b1.Read(buf); n2 != 0 || !errors.Is(err2, io.EOF) {
		t.Fatalf("Read after EOF = (%d, %v), want (0, io.EOF)", n2, err2)
	}
	if got := r1.calls.Load(); got != 1 {
		t.Fatalf("underlying Read calls = %d, want 1 (no extra probe after EOF)", got)
	}
	if err := b1.Close(); err != nil {
		t.Fatalf("Close b1: %v", err)
	}
	if n, err := b1.Read(buf[:0]); n != 0 || err != nil {
		t.Fatalf("Read(empty after Close) = (%d, %v), want (0, nil)", n, err)
	}
	if n, err := b1.Read(buf); n != 0 || !errors.Is(err, os.ErrClosed) {
		t.Fatalf("Read(after Close) = (%d, %v), want (0, os.ErrClosed)", n, err)
	}

	// (0, nil) at remaining==0 does not latch EOF or exceeded; subsequent (1, io.EOF) latches exceeded.
	r2 := &r140ScriptedReader{
		steps: []r140Step{
			{data: []byte("abcd"), err: nil},
			{data: nil, err: nil},
			{data: []byte("z"), err: io.EOF},
		},
	}
	b2 := &boundedReadCloser{r: r2, c: r2, remaining: 4, errMsg: "over-limit-r140"}
	if n, err := b2.Read(buf); n != 4 || err != nil {
		t.Fatalf("Read 4 = (%d, %v), want (4, nil)", n, err)
	}
	if n, err := b2.Read(buf); n != 0 || err != nil {
		t.Fatalf("Read (0,nil) probe = (%d, %v), want (0, nil)", n, err)
	}
	if n, err := b2.Read(buf); n != 0 || err == nil || err.Error() != "over-limit-r140" {
		t.Fatalf("Read (1,EOF) probe = (%d, %v), want over-limit-r140", n, err)
	}
	if n, err := b2.Read(buf); n != 0 || err == nil || err.Error() != "over-limit-r140" {
		t.Fatalf("Read after exceeded = (%d, %v), want latched over-limit-r140", n, err)
	}
	if got := r2.calls.Load(); got != 3 {
		t.Fatalf("r2 calls = %d, want 3 (latched exceeded should not call underlying reader)", got)
	}

	// Custom upstream error propagates without latching EOF.
	sentinel := errors.New("transient-r140")
	r3 := &r140ScriptedReader{
		steps: []r140Step{
			{data: nil, err: sentinel},
			{data: []byte("ok"), err: io.EOF},
		},
	}
	b3 := &boundedReadCloser{r: r3, c: r3, remaining: 4, errMsg: "over"}
	if _, err := b3.Read(buf); !errors.Is(err, sentinel) {
		t.Fatalf("Read custom err = %v, want %v", err, sentinel)
	}
	if n, err := b3.Read(buf); n != 2 || string(buf[:n]) != "ok" || !errors.Is(err, io.EOF) {
		t.Fatalf("Read recovery after custom err = (%d, %q, %v), want (2, ok, EOF)", n, string(buf[:n]), err)
	}

	// Concurrent Close while reading from a thread-safe underlying reader is race-free.
	r4 := &r140ScriptedReader{steps: []r140Step{{data: []byte("hello"), err: nil}}}
	b4 := &boundedReadCloser{r: r4, c: r4, remaining: 5, errMsg: "over"}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		tmp := make([]byte, 4)
		for i := 0; i < 20; i++ {
			_, _ = b4.Read(tmp)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			_ = b4.Close()
		}
	}()
	wg.Wait()
	if !r4.closed.Load() {
		t.Fatal("expected underlying reader to be closed")
	}
}

func TestBlobR140_GCSStoreObjectKeyContentTypeAndETagEdges(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// sanitizeGCSETag boundary matrix.
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{"", ""},
		{`""`, ""},
		{`"`, ""},
		{`"""foo"""`, ""},
		{`W/"abc"`, ""},
		{`  "abc-123"  `, "abc-123"},
		{"abc\x7fdef", ""},
		{"abc\u00e9", ""},
		{"abc def", ""},
		{"abc;def", ""},
		{"abc,def", ""},
		{"abc\\def", ""},
		{"\u00a0abc", ""},
		{"abc\r\n", ""},
		{strings.Repeat("e", 256), strings.Repeat("e", 256)},
		{strings.Repeat("e", 257), ""},
	} {
		if got := sanitizeGCSETag(tc.raw); got != tc.want {
			t.Fatalf("sanitizeGCSETag(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	g, transport := newTestGCSStore(t)
	g.RequireTenantUID = true

	// RequireTenantUID blocks covers/scans with empty or default UID, yet allows shared/covers even with invalid UID.
	if err := g.Put(ctx, KindCovers, "c.bin", []byte("x"), "image/png"); err == nil {
		t.Fatal("Put covers without tenant UID succeeded with RequireTenantUID=true")
	}
	if err := g.Put(db.WithUserID(ctx, db.DefaultUserID), KindScans, "s.bin", []byte("x"), "image/jpeg"); err == nil {
		t.Fatal("Put scans with default UID succeeded with RequireTenantUID=true")
	}
	invalidUIDCtx := db.WithUserID(ctx, "../escape")
	if err := g.Put(invalidUIDCtx, KindSharedCovers, "shared-r140.bin", bytes.Repeat([]byte("S"), 64), "   "); err != nil {
		t.Fatalf("Put shared/covers with invalid UID in ctx failed: %v", err)
	}
	if gotKey := transport.getLastKey(); gotKey != "shared/covers/shared-r140.bin" {
		t.Fatalf("lastKey = %q, want shared/covers/shared-r140.bin", gotKey)
	}

	// Whitespace-only ASCII contentType stored as sniffed type and Get/OpenReader sniff cleanly when upstream CT is blank/invalid.
	tenantCtx := db.WithUserID(ctx, "tenant-r140")
	transport.setObject("users/tenant-r140/covers/sniff.txt", &fakeGCSObject{
		data:        []byte("plain-text-r140-payload"),
		contentType: "   ",
		etag:        `  "etag-r140"  `,
		generation:  42,
	})
	gotBytes, gotCT, err := g.Get(tenantCtx, KindCovers, "sniff.txt")
	if err != nil || string(gotBytes) != "plain-text-r140-payload" || !strings.HasPrefix(gotCT, "text/plain") {
		t.Fatalf("Get(blank ct) = (%q, %q, %v)", string(gotBytes), gotCT, err)
	}
	rc, meta, err := g.OpenReader(tenantCtx, KindCovers, "sniff.txt")
	if err != nil || !strings.HasPrefix(meta.ContentType, "text/plain") {
		t.Fatalf("OpenReader(blank ct) = (%+v, %v)", meta, err)
	}
	streamed, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || string(streamed) != "plain-text-r140-payload" {
		t.Fatalf("streamed = (%q, %v)", string(streamed), err)
	}

	// Stat ETag precedence: MD5 > valid ETag > Generation > empty.
	rawMD5 := md5.Sum([]byte("md5-payload"))
	transport.setObject("users/tenant-r140/covers/p1.bin", &fakeGCSObject{
		data:       []byte("md5-payload"),
		md5Hash:    base64.StdEncoding.EncodeToString(rawMD5[:]),
		etag:       "fallback-etag",
		generation: 11,
	})
	transport.setObject("users/tenant-r140/covers/p2.bin", &fakeGCSObject{
		data:       []byte("etag-payload"),
		etag:       ` "clean-etag" `,
		generation: 22,
	})
	transport.setObject("users/tenant-r140/covers/p3.bin", &fakeGCSObject{
		data:       []byte("gen-payload"),
		etag:       `W/"bad-weak-etag"`,
		generation: 33,
	})
	if m, err := g.Stat(tenantCtx, KindCovers, "p1.bin"); err != nil || m.ETag != hex.EncodeToString(rawMD5[:]) {
		t.Fatalf("Stat p1 ETag = (%q, %v), want md5 hex", m.ETag, err)
	}
	if m, err := g.Stat(tenantCtx, KindCovers, "p2.bin"); err != nil || m.ETag != "clean-etag" {
		t.Fatalf("Stat p2 ETag = (%q, %v), want clean-etag", m.ETag, err)
	}
	if m, err := g.Stat(tenantCtx, KindCovers, "p3.bin"); err != nil || m.ETag != "33" {
		t.Fatalf("Stat p3 ETag = (%q, %v), want 33", m.ETag, err)
	}

	// Scans live under scans/<uid>/<file>.
	if err := g.Put(tenantCtx, KindScans, "shelf.jpg", bytes.Repeat([]byte("J"), 64), "image/jpeg"); err != nil {
		t.Fatalf("Put scan: %v", err)
	}
	if gotKey := transport.getLastKey(); gotKey != "scans/tenant-r140/shelf.jpg" {
		t.Fatalf("scan key = %q, want scans/tenant-r140/shelf.jpg", gotKey)
	}
	if !g.Exists(tenantCtx, KindScans, "shelf.jpg") {
		t.Fatal("expected scan to exist")
	}
	if err := g.Delete(tenantCtx, KindScans, "missing-r140.jpg"); err != nil {
		t.Fatalf("Delete missing object = %v, want nil", err)
	}
}

func TestBlobR140_LocalStoreConcurrentOverwriteAndStreamRace(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	store := NewLocalStore(dir)

	payloadA := bytes.Repeat([]byte("A"), 128)
	payloadB := bytes.Repeat([]byte("B"), 128)
	if err := store.Put(ctx, KindCovers, "shared.bin", payloadA, ""); err != nil {
		t.Fatalf("seed Put: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				payload := payloadA
				if (id+j)%2 == 1 {
					payload = payloadB
				}
				if err := store.Put(ctx, KindCovers, "shared.bin", payload, ""); err != nil {
					t.Errorf("concurrent Put: %v", err)
					return
				}
			}
		}(i)
	}
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				data, _, err := store.Get(ctx, KindCovers, "shared.bin")
				if err != nil {
					t.Errorf("concurrent Get: %v", err)
					return
				}
				if !bytes.Equal(data, payloadA) && !bytes.Equal(data, payloadB) {
					t.Errorf("torn read detected: len=%d", len(data))
					return
				}
				rc, meta, err := store.OpenReader(ctx, KindCovers, "shared.bin")
				if err != nil {
					t.Errorf("concurrent OpenReader: %v", err)
					return
				}
				streamed, rErr := io.ReadAll(rc)
				_ = rc.Close()
				if rErr != nil || meta.Size != 128 || (!bytes.Equal(streamed, payloadA) && !bytes.Equal(streamed, payloadB)) {
					t.Errorf("torn stream read: size=%d len=%d err=%v", meta.Size, len(streamed), rErr)
					return
				}
				if !store.Exists(ctx, KindCovers, "shared.bin") {
					t.Errorf("Exists returned false during atomic overwrite")
					return
				}
				if _, err := store.Stat(ctx, KindCovers, "shared.bin"); err != nil {
					t.Errorf("concurrent Stat: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()

	// Ensure zero leftover temp files remain.
	entries, err := os.ReadDir(filepath.Join(dir, KindCovers))
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "shared.bin" {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("unexpected files after concurrent overwrite: %v", names)
	}

	// CleanKind consistency check.
	for _, k := range []string{KindCovers, KindSharedCovers, KindScans} {
		if got, err := CleanKind(k); err != nil || got != k {
			t.Fatalf("CleanKind(%q) = (%q, %v)", k, got, err)
		}
	}
	for _, bad := range []string{"", "covers/", "../covers", "shared", "COVERS", "covers\x00"} {
		if _, err := CleanKind(bad); err == nil {
			t.Fatalf("CleanKind(%q) succeeded, want error", bad)
		}
	}
}

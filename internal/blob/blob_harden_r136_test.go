package blob

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/jpaquay/shelfbox/internal/db"
)

type r136ScriptedResult struct {
	data []byte
	err  error
}

type r136ScriptedReadCloser struct {
	steps  []r136ScriptedResult
	idx    int
	closed atomic.Bool
}

func (s *r136ScriptedReadCloser) Read(p []byte) (int, error) {
	if s.idx >= len(s.steps) {
		return 0, io.EOF
	}
	step := s.steps[s.idx]
	s.idx++
	n := copy(p, step.data)
	return n, step.err
}

func (s *r136ScriptedReadCloser) Close() error {
	s.closed.Store(true)
	return nil
}

func TestBlobR136_LocalStoreBoundariesAndRegularFileGuards(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Nil receiver and invalid dataDir fail closed across all LocalStore methods.
	var nilStore *LocalStore
	for _, s := range []*LocalStore{
		nilStore,
		NewLocalStore(""),
		NewLocalStore("   "),
		NewLocalStore("bad\x00dir"),
		NewLocalStore("bad\u200bdir"),
		NewLocalStore("bad\u00a0dir"),
		NewLocalStore("bad\xffdir"),
	} {
		if err := s.Put(ctx, KindCovers, "a.bin", []byte("x"), ""); err == nil {
			t.Errorf("Put(%v) succeeded, want error", s)
		}
		if _, _, err := s.Get(ctx, KindCovers, "a.bin"); err == nil {
			t.Errorf("Get(%v) succeeded, want error", s)
		}
		if _, err := s.Stat(ctx, KindCovers, "a.bin"); err == nil {
			t.Errorf("Stat(%v) succeeded, want error", s)
		}
		if rc, _, err := s.OpenReader(ctx, KindCovers, "a.bin"); err == nil {
			_ = rc.Close()
			t.Errorf("OpenReader(%v) succeeded, want error", s)
		}
		if s.Exists(ctx, KindCovers, "a.bin") {
			t.Errorf("Exists(%v) = true, want false", s)
		}
		if err := s.Delete(ctx, KindCovers, "a.bin"); err == nil {
			t.Errorf("Delete(%v) succeeded, want error", s)
		}
	}

	// Cancelled context fails closed cleanly.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	ls := NewLocalStore(t.TempDir())
	if err := ls.Put(cancelled, KindCovers, "a.bin", []byte("x"), ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("Put(cancelled) = %v, want context.Canceled", err)
	}
	if _, _, err := ls.Get(cancelled, KindCovers, "a.bin"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Get(cancelled) = %v, want context.Canceled", err)
	}
	if _, err := ls.Stat(cancelled, KindCovers, "a.bin"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Stat(cancelled) = %v, want context.Canceled", err)
	}
	if rc, _, err := ls.OpenReader(cancelled, KindCovers, "a.bin"); !errors.Is(err, context.Canceled) {
		if rc != nil {
			_ = rc.Close()
		}
		t.Fatalf("OpenReader(cancelled) = %v, want context.Canceled", err)
	}
	if ls.Exists(cancelled, KindCovers, "a.bin") {
		t.Fatal("Exists(cancelled) = true, want false")
	}
	if err := ls.Delete(cancelled, KindCovers, "a.bin"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Delete(cancelled) = %v, want context.Canceled", err)
	}

	// dataDir as regular file rejects all operations.
	fileDir := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(fileDir, []byte("blocker"), 0o600); err != nil {
		t.Fatalf("WriteFile fileDir: %v", err)
	}
	fileStore := NewLocalStore(fileDir)
	if err := fileStore.Put(ctx, KindCovers, "a.bin", []byte("x"), ""); err == nil {
		t.Fatal("Put(file dataDir) succeeded, want error")
	}
	if _, _, err := fileStore.Get(ctx, KindCovers, "a.bin"); err == nil {
		t.Fatal("Get(file dataDir) succeeded, want error")
	}
	if _, err := fileStore.Stat(ctx, KindCovers, "a.bin"); err == nil {
		t.Fatal("Stat(file dataDir) succeeded, want error")
	}
	if rc, _, err := fileStore.OpenReader(ctx, KindCovers, "a.bin"); err == nil {
		_ = rc.Close()
		t.Fatal("OpenReader(file dataDir) succeeded, want error")
	}
	if fileStore.Exists(ctx, KindCovers, "a.bin") {
		t.Fatal("Exists(file dataDir) = true, want false")
	}
	if err := fileStore.Delete(ctx, KindCovers, "a.bin"); err == nil {
		t.Fatal("Delete(file dataDir) succeeded, want error")
	}

	// Intermediate "shared" path as a regular file rejects KindSharedCovers with ENOTDIR.
	sharedBase := t.TempDir()
	if err := os.WriteFile(filepath.Join(sharedBase, "shared"), []byte("not-a-dir"), 0o600); err != nil {
		t.Fatalf("WriteFile shared blocker: %v", err)
	}
	sharedBlockerStore := NewLocalStore(sharedBase)
	if err := sharedBlockerStore.Put(ctx, KindSharedCovers, "a.bin", []byte("x"), ""); err == nil {
		t.Fatal("Put(shared file blocker) succeeded, want error")
	}
	if _, _, err := sharedBlockerStore.Get(ctx, KindSharedCovers, "a.bin"); err == nil {
		t.Fatal("Get(shared file blocker) succeeded, want error")
	}
	if _, err := sharedBlockerStore.Stat(ctx, KindSharedCovers, "a.bin"); err == nil {
		t.Fatal("Stat(shared file blocker) succeeded, want error")
	}
	if rc, _, err := sharedBlockerStore.OpenReader(ctx, KindSharedCovers, "a.bin"); err == nil {
		_ = rc.Close()
		t.Fatal("OpenReader(shared file blocker) succeeded, want error")
	}
	if sharedBlockerStore.Exists(ctx, KindSharedCovers, "a.bin") {
		t.Fatal("Exists(shared file blocker) = true, want false")
	}
	if err := sharedBlockerStore.Delete(ctx, KindSharedCovers, "a.bin"); err == nil {
		t.Fatal("Delete(shared file blocker) succeeded, want error")
	}

	// Exact size boundaries: 0, 59/60 (Exists threshold), 511/512/513 (sniff header boundary).
	base := t.TempDir()
	store := NewLocalStore(base)
	for _, tc := range []struct {
		name       string
		size       int
		wantExists bool
	}{
		{"sz-0", 0, false},
		{"sz-59", 59, false},
		{"sz-60", 60, true},
		{"sz-511", 511, true},
		{"sz-512", 512, true},
		{"sz-513", 513, true},
	} {
		data := bytes.Repeat([]byte("R"), tc.size)
		if err := store.Put(ctx, KindCovers, tc.name, data, ""); err != nil {
			t.Fatalf("Put(%s): %v", tc.name, err)
		}
		if got := store.Exists(ctx, KindCovers, tc.name); got != tc.wantExists {
			t.Fatalf("Exists(%s) = %v, want %v", tc.name, got, tc.wantExists)
		}
		gotData, _, err := store.Get(ctx, KindCovers, tc.name)
		if err != nil || !bytes.Equal(gotData, data) {
			t.Fatalf("Get(%s) = (len=%d err=%v), want len=%d", tc.name, len(gotData), err, tc.size)
		}
		sum := sha256.Sum256(data)
		meta, err := store.Stat(ctx, KindCovers, tc.name)
		if err != nil || meta.Size != int64(tc.size) || meta.ETag != hex.EncodeToString(sum[:]) {
			t.Fatalf("Stat(%s) = (%+v err=%v), want size=%d etag=%s", tc.name, meta, err, tc.size, hex.EncodeToString(sum[:]))
		}
		rc, oMeta, err := store.OpenReader(ctx, KindCovers, tc.name)
		if err != nil {
			t.Fatalf("OpenReader(%s): %v", tc.name, err)
		}
		streamed, rErr := io.ReadAll(rc)
		_ = rc.Close()
		if rErr != nil || oMeta.Size != int64(tc.size) || !bytes.Equal(streamed, data) {
			t.Fatalf("OpenReader(%s) read = (len=%d meta=%+v err=%v)", tc.name, len(streamed), oMeta, rErr)
		}
	}

	// Exact maxBlobFilenameLen (200) accepted, 201 rejected.
	maxName := strings.Repeat("f", maxBlobFilenameLen)
	payload64 := bytes.Repeat([]byte("k"), 64)
	if err := store.Put(ctx, KindScans, maxName, payload64, ""); err != nil {
		t.Fatalf("Put(maxName=200): %v", err)
	}
	if !store.Exists(ctx, KindScans, maxName) {
		t.Fatal("Exists(maxName=200) = false, want true")
	}
	if err := store.Delete(ctx, KindScans, maxName); err != nil {
		t.Fatalf("Delete(maxName=200): %v", err)
	}
	if err := store.Put(ctx, KindScans, maxName+"x", payload64, ""); err == nil {
		t.Fatal("Put(len=201) succeeded, want error")
	}

	// Existing target as directory rejects Put and Delete with EISDIR.
	dirTarget := filepath.Join(base, KindCovers, "dir-target")
	if err := os.MkdirAll(dirTarget, 0o755); err != nil {
		t.Fatalf("MkdirAll dirTarget: %v", err)
	}
	if err := store.Put(ctx, KindCovers, "dir-target", payload64, ""); !errors.Is(err, syscall.EISDIR) {
		t.Fatalf("Put(dir target) = %v, want EISDIR", err)
	}
	if err := store.Delete(ctx, KindCovers, "dir-target"); !errors.Is(err, syscall.EISDIR) {
		t.Fatalf("Delete(dir target) = %v, want EISDIR", err)
	}

	// Delete on nonexistent dataDir returns nil.
	missingStore := NewLocalStore(filepath.Join(t.TempDir(), "does-not-exist"))
	if err := missingStore.Delete(ctx, KindCovers, "absent.bin"); err != nil {
		t.Fatalf("Delete(missing dataDir) = %v, want nil", err)
	}
	if err := missingStore.Close(); err != nil {
		t.Fatalf("Close() = %v, want nil", err)
	}

	// Symlink target and intermediate symlink directory reject all operations.
	symTargetDir := t.TempDir()
	realFile := filepath.Join(symTargetDir, "real.bin")
	if err := os.WriteFile(realFile, payload64, 0o600); err != nil {
		t.Fatalf("WriteFile realFile: %v", err)
	}
	symBase := t.TempDir()
	symStore := NewLocalStore(symBase)
	if err := os.MkdirAll(filepath.Join(symBase, KindCovers), 0o755); err != nil {
		t.Fatalf("MkdirAll covers: %v", err)
	}
	if err := os.Symlink(realFile, filepath.Join(symBase, KindCovers, "link.bin")); err != nil {
		t.Fatalf("Symlink link.bin: %v", err)
	}
	if err := os.Symlink(symTargetDir, filepath.Join(symBase, KindScans)); err != nil {
		t.Fatalf("Symlink scans dir: %v", err)
	}
	for _, tc := range []struct {
		kind string
		name string
	}{
		{KindCovers, "link.bin"},
		{KindScans, "real.bin"},
	} {
		if err := symStore.Put(ctx, tc.kind, tc.name, payload64, ""); err == nil {
			t.Errorf("Put(%s/%s symlink) succeeded, want error", tc.kind, tc.name)
		}
		if _, _, err := symStore.Get(ctx, tc.kind, tc.name); err == nil {
			t.Errorf("Get(%s/%s symlink) succeeded, want error", tc.kind, tc.name)
		}
		if _, err := symStore.Stat(ctx, tc.kind, tc.name); err == nil {
			t.Errorf("Stat(%s/%s symlink) succeeded, want error", tc.kind, tc.name)
		}
		if rc, _, err := symStore.OpenReader(ctx, tc.kind, tc.name); err == nil {
			_ = rc.Close()
			t.Errorf("OpenReader(%s/%s symlink) succeeded, want error", tc.kind, tc.name)
		}
		if symStore.Exists(ctx, tc.kind, tc.name) {
			t.Errorf("Exists(%s/%s symlink) = true, want false", tc.kind, tc.name)
		}
		if err := symStore.Delete(ctx, tc.kind, tc.name); err == nil {
			t.Errorf("Delete(%s/%s symlink) succeeded, want error", tc.kind, tc.name)
		}
	}
}

func TestBlobR136_GCSStoreSniffErrorSizeAndETagEdges(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Nil and uninitialized GCSStore fail closed; Close is a no-op.
	var nilGCS *GCSStore
	emptyGCS := &GCSStore{}
	for _, g := range []*GCSStore{nilGCS, emptyGCS, {bucket: "bad..bucket"}} {
		if err := g.Close(); err != nil {
			t.Fatalf("Close(%v) = %v, want nil", g, err)
		}
		if err := g.Put(ctx, KindCovers, "a.bin", []byte("x"), ""); err == nil {
			t.Errorf("Put(%v) succeeded, want error", g)
		}
		if _, _, err := g.Get(ctx, KindCovers, "a.bin"); err == nil {
			t.Errorf("Get(%v) succeeded, want error", g)
		}
		if _, err := g.Stat(ctx, KindCovers, "a.bin"); err == nil {
			t.Errorf("Stat(%v) succeeded, want error", g)
		}
		if rc, _, err := g.OpenReader(ctx, KindCovers, "a.bin"); err == nil {
			_ = rc.Close()
			t.Errorf("OpenReader(%v) succeeded, want error", g)
		}
		if g.Exists(ctx, KindCovers, "a.bin") {
			t.Errorf("Exists(%v) = true, want false", g)
		}
		if err := g.Delete(ctx, KindCovers, "a.bin"); err == nil {
			t.Errorf("Delete(%v) succeeded, want error", g)
		}
	}

	g, tr := newTestGCSStore(t)

	// Cancelled context fails before network calls.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	beforeReqs := tr.reqs.Load()
	if err := g.Put(cancelled, KindCovers, "a.bin", []byte("x"), ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("Put(cancelled) = %v, want context.Canceled", err)
	}
	if _, _, err := g.Get(cancelled, KindCovers, "a.bin"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Get(cancelled) = %v, want context.Canceled", err)
	}
	if _, err := g.Stat(cancelled, KindCovers, "a.bin"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Stat(cancelled) = %v, want context.Canceled", err)
	}
	if rc, _, err := g.OpenReader(cancelled, KindCovers, "a.bin"); !errors.Is(err, context.Canceled) {
		if rc != nil {
			_ = rc.Close()
		}
		t.Fatalf("OpenReader(cancelled) = %v, want context.Canceled", err)
	}
	if g.Exists(cancelled, KindCovers, "a.bin") {
		t.Fatal("Exists(cancelled) = true, want false")
	}
	if err := g.Delete(cancelled, KindCovers, "a.bin"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Delete(cancelled) = %v, want context.Canceled", err)
	}
	if tr.reqs.Load() != beforeReqs {
		t.Fatalf("cancelled GCS calls hit transport: before=%d after=%d", beforeReqs, tr.reqs.Load())
	}

	// Verify tenant-scoped objectKey layouts.
	tenantCtx := db.WithUserID(ctx, "tenant-r136")
	for _, tc := range []struct {
		kind string
		want string
	}{
		{KindScans, "scans/tenant-r136/photo.bin"},
		{KindCovers, "users/tenant-r136/covers/photo.bin"},
		{KindSharedCovers, "shared/covers/photo.bin"},
	} {
		got, err := g.objectKey(tenantCtx, tc.kind, "photo.bin")
		if err != nil || got != tc.want {
			t.Fatalf("objectKey(%s) = (%q, %v), want %q", tc.kind, got, err, tc.want)
		}
	}

	// Put contentType validation: whitespace-only sniffs, valid params pass, invalid/NEL fail.
	payload := bytes.Repeat([]byte("r136-payload-"), 6) // 78 bytes
	if err := g.Put(nil, KindCovers, "sniff.bin", payload, "   "); err != nil {
		t.Fatalf("Put(whitespace ct): %v", err)
	}
	if err := g.Put(ctx, KindCovers, "param.bin", payload, "image/png; charset=utf-8"); err != nil {
		t.Fatalf("Put(param ct): %v", err)
	}
	for _, badCT := range []string{"image/png;badparam", "image/png\u0085", "image/png\r\nX-Evil: 1", strings.Repeat("a", 257)} {
		if err := g.Put(ctx, KindCovers, "badct.bin", payload, badCT); err == nil {
			t.Errorf("Put(badCT=%q) succeeded, want error", badCT)
		}
	}

	// Upload HTTP 500 error cancels put context and returns error.
	tr.beforeRoundTrip = func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPost || req.Method == http.MethodPut {
			return &http.Response{
				StatusCode: http.StatusInternalServerError,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("simulated failure")),
			}, nil
		}
		return nil, nil
	}
	if err := g.Put(ctx, KindCovers, "fail.bin", payload, "application/octet-stream"); err == nil {
		t.Fatal("Put(500) succeeded, want error")
	}
	tr.beforeRoundTrip = nil

	// Delete missing object returns nil; Delete 500 returns error.
	if err := g.Delete(ctx, KindCovers, "nonexistent-r136.bin"); err != nil {
		t.Fatalf("Delete(missing) = %v, want nil", err)
	}
	tr.beforeRoundTrip = func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodDelete {
			return &http.Response{
				StatusCode: http.StatusInternalServerError,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("delete failure")),
			}, nil
		}
		return nil, nil
	}
	if err := g.Delete(ctx, KindCovers, "sniff.bin"); err == nil {
		t.Fatal("Delete(500) succeeded, want error")
	}
	tr.beforeRoundTrip = nil

	// Exists size boundaries: 59 -> false, 60 -> true, maxBlobReadBytes+1 -> false.
	tr.mu.Lock()
	tr.objects["covers/sz-59.bin"] = &fakeGCSObject{data: bytes.Repeat([]byte("a"), 59)}
	tr.objects["covers/sz-60.bin"] = &fakeGCSObject{data: bytes.Repeat([]byte("a"), 60)}
	tr.objects["covers/sz-over.bin"] = &fakeGCSObject{data: []byte("x"), size: maxBlobReadBytes + 1, sizeSet: true}
	tr.objects["covers/sz-neg1.bin"] = &fakeGCSObject{data: payload, contentType: "application/octet-stream", size: -1, sizeSet: true}
	tr.objects["covers/sz-neg2.bin"] = &fakeGCSObject{data: payload, contentType: "application/octet-stream", size: -2, sizeSet: true}
	tr.objects["covers/bad-ct.bin"] = &fakeGCSObject{data: payload, contentType: "text/plain\u0085"}
	tr.objects["covers/etag-weak.bin"] = &fakeGCSObject{data: payload, etag: `W/"weak-etag"`, generation: 77}
	tr.objects["covers/etag-bad-gen0.bin"] = &fakeGCSObject{data: payload, etag: `"   "`, generation: 0}
	tr.objects["covers/etag-valid.bin"] = &fakeGCSObject{data: payload, etag: `"abc-123"`, generation: 88}
	tr.objects["covers/sniff-0.bin"] = &fakeGCSObject{data: nil, contentType: ""}
	tr.objects["covers/sniff-512.bin"] = &fakeGCSObject{data: bytes.Repeat([]byte("S"), 512), contentType: ""}
	tr.objects["covers/sniff-600.bin"] = &fakeGCSObject{data: bytes.Repeat([]byte("L"), 600), contentType: ""}
	tr.mu.Unlock()

	if g.Exists(ctx, KindCovers, "sz-59.bin") {
		t.Fatal("Exists(59) = true, want false")
	}
	if !g.Exists(ctx, KindCovers, "sz-60.bin") {
		t.Fatal("Exists(60) = false, want true")
	}
	if g.Exists(ctx, KindCovers, "sz-over.bin") {
		t.Fatal("Exists(max+1) = true, want false")
	}
	if g.Exists(ctx, KindCovers, "missing-r136.bin") {
		t.Fatal("Exists(missing) = true, want false")
	}

	// Get/Stat/OpenReader negative & oversized guards.
	tr.customReadBody = func(key string) (io.ReadCloser, int64, string) {
		switch key {
		case "covers/sz-neg2.bin":
			return io.NopCloser(bytes.NewReader(payload)), -2, "application/octet-stream"
		case "covers/sz-over.bin":
			return io.NopCloser(bytes.NewReader([]byte("x"))), maxBlobReadBytes + 1, "application/octet-stream"
		default:
			return nil, 0, ""
		}
	}
	if _, _, err := g.Get(ctx, KindCovers, "sz-neg2.bin"); err == nil {
		t.Fatal("Get(size=-2) succeeded, want error")
	}
	if rc, _, err := g.OpenReader(ctx, KindCovers, "sz-neg2.bin"); err == nil {
		_ = rc.Close()
		t.Fatal("OpenReader(size=-2) succeeded, want error")
	}
	if _, _, err := g.Get(ctx, KindCovers, "sz-over.bin"); err == nil {
		t.Fatal("Get(size=max+1) succeeded, want error")
	}
	if rc, _, err := g.OpenReader(ctx, KindCovers, "sz-over.bin"); err == nil {
		_ = rc.Close()
		t.Fatal("OpenReader(size=max+1) succeeded, want error")
	}
	tr.customReadBody = nil
	if got, ct, err := g.Get(ctx, KindCovers, "bad-ct.bin"); err != nil || !bytes.Equal(got, payload) || ct == "" {
		t.Fatalf("Get(bad-ct) = (len=%d ct=%q err=%v)", len(got), ct, err)
	}
	if _, err := g.Stat(ctx, KindCovers, "sz-neg1.bin"); err == nil {
		t.Fatal("Stat(size=-1) succeeded, want error")
	}
	if _, err := g.Stat(ctx, KindCovers, "sz-over.bin"); err == nil {
		t.Fatal("Stat(size=max+1) succeeded, want error")
	}
	if _, err := g.Stat(ctx, KindCovers, "missing-r136.bin"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Stat(missing) = %v, want os.ErrNotExist", err)
	}
	if m, err := g.Stat(ctx, KindCovers, "etag-weak.bin"); err != nil || m.ETag != "77" {
		t.Fatalf("Stat(etag-weak) = (%+v, %v), want ETag=77", m, err)
	}
	if m, err := g.Stat(ctx, KindCovers, "etag-bad-gen0.bin"); err != nil || m.ETag != "" {
		t.Fatalf("Stat(etag-bad-gen0) = (%+v, %v), want empty ETag", m, err)
	}
	if m, err := g.Stat(ctx, KindCovers, "etag-valid.bin"); err != nil || m.ETag != "abc-123" {
		t.Fatalf("Stat(etag-valid) = (%+v, %v), want ETag=abc-123", m, err)
	}

	// OpenReader rejects missing; handles sniff on 0/512/600 bytes.
	if rc, _, err := g.OpenReader(ctx, KindCovers, "missing-r136.bin"); !errors.Is(err, os.ErrNotExist) {
		if rc != nil {
			_ = rc.Close()
		}
		t.Fatalf("OpenReader(missing) = %v, want os.ErrNotExist", err)
	}
	for _, tc := range []struct {
		name string
		want int
	}{
		{"sniff-0.bin", 0},
		{"sniff-512.bin", 512},
		{"sniff-600.bin", 600},
	} {
		rc, meta, err := g.OpenReader(ctx, KindCovers, tc.name)
		if err != nil {
			t.Fatalf("OpenReader(%s): %v", tc.name, err)
		}
		got, rErr := io.ReadAll(rc)
		_ = rc.Close()
		if rErr != nil || len(got) != tc.want || meta.ContentType == "" {
			t.Fatalf("OpenReader(%s) = (len=%d meta=%+v err=%v)", tc.name, len(got), meta, rErr)
		}
	}

	// OpenReader closes underlying stream and returns error if the 512-byte sniff fails.
	errSniff := errors.New("simulated sniff read error")
	scripted := &r136ScriptedReadCloser{
		steps: []r136ScriptedResult{{err: errSniff}},
	}
	var sniffCalls atomic.Int32
	tr.beforeRoundTrip = func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Path, "sniff-err.bin") && sniffCalls.Add(1) > 1 {
			return &http.Response{
				StatusCode: http.StatusInternalServerError,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("sniff reopen failed")),
			}, nil
		}
		return nil, nil
	}
	tr.customReadBody = func(key string) (io.ReadCloser, int64, string) {
		if key == "covers/sniff-err.bin" {
			return scripted, -1, ""
		}
		return nil, 0, ""
	}
	if rc, _, err := g.OpenReader(ctx, KindCovers, "sniff-err.bin"); err == nil {
		_ = rc.Close()
		t.Fatal("OpenReader(sniff err) succeeded, want error")
	}
	if !scripted.closed.Load() {
		t.Fatal("OpenReader(sniff err) did not close underlying reader")
	}
	tr.beforeRoundTrip = nil
	tr.customReadBody = nil
}

func TestBlobR136_BoundedReadCloserAndConcurrentRace(t *testing.T) {
	t.Parallel()

	// Zero-length Read always returns (0, nil), even when closed or exceeded.
	rc := &boundedReadCloser{
		r:         bytes.NewReader([]byte("abcdef")),
		c:         io.NopCloser(nil),
		remaining: 4,
		errMsg:    "limit exceeded",
	}
	if n, err := rc.Read(nil); n != 0 || err != nil {
		t.Fatalf("Read(nil) = (%d, %v), want (0, nil)", n, err)
	}
	buf := make([]byte, 10)
	if n, err := rc.Read(buf); n != 4 || err != nil || string(buf[:n]) != "abcd" {
		t.Fatalf("first Read = (%d, %q, %v), want (4, abcd, nil)", n, string(buf[:n]), err)
	}
	// Next read probes remaining bytes and latches exceeded error.
	if n, err := rc.Read(buf); n != 0 || err == nil || err.Error() != "limit exceeded" {
		t.Fatalf("exceed Read = (%d, %v), want limit exceeded", n, err)
	}
	if n, err := rc.Read(buf); n != 0 || err == nil || err.Error() != "limit exceeded" {
		t.Fatalf("latched exceed Read = (%d, %v), want limit exceeded", n, err)
	}
	if n, err := rc.Read([]byte{}); n != 0 || err != nil {
		t.Fatalf("Read(empty) while exceeded = (%d, %v), want (0, nil)", n, err)
	}
	_ = rc.Close()
	if n, err := rc.Read(buf); !errors.Is(err, os.ErrClosed) || n != 0 {
		t.Fatalf("Read(closed) = (%d, %v), want (0, os.ErrClosed)", n, err)
	}

	// Probe at remaining==0 propagating (0, nil) then custom error.
	errProbe := errors.New("probe boom")
	s := &r136ScriptedReadCloser{
		steps: []r136ScriptedResult{
			{data: nil, err: nil},
			{data: nil, err: errProbe},
		},
	}
	rcProbe := &boundedReadCloser{r: s, c: s, remaining: 0, errMsg: "limit exceeded"}
	if n, err := rcProbe.Read(buf); n != 0 || err != nil {
		t.Fatalf("probe (0, nil) = (%d, %v), want (0, nil)", n, err)
	}
	if n, err := rcProbe.Read(buf); n != 0 || !errors.Is(err, errProbe) {
		t.Fatalf("probe custom err = (%d, %v), want %v", n, err, errProbe)
	}

	// Probe at remaining==0 reaching io.EOF latches EOF cleanly.
	rcEOF := &boundedReadCloser{r: bytes.NewReader(nil), c: io.NopCloser(nil), remaining: 0, errMsg: "limit exceeded"}
	if n, err := rcEOF.Read(buf); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("probe EOF = (%d, %v), want EOF", n, err)
	}
	if n, err := rcEOF.Read(buf); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("latched EOF = (%d, %v), want EOF", n, err)
	}

	// Concurrent LocalStore + GCSStore operations under -race.
	ctx := context.Background()
	ls := NewLocalStore(t.TempDir())
	gs, _ := newTestGCSStore(t)
	kinds := []string{KindCovers, KindSharedCovers, KindScans}
	payload := bytes.Repeat([]byte("r136-race-"), 10)

	var wg sync.WaitGroup
	for gID := 0; gID < 8; gID++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			tCtx := db.WithUserID(ctx, "race-user")
			for i := 0; i < 15; i++ {
				k := kinds[(id+i)%len(kinds)]
				name := "item-" + string(rune('a'+(i%4))) + ".bin"
				_ = ls.Put(tCtx, k, name, payload, "")
				_, _, _ = ls.Get(tCtx, k, name)
				_, _ = ls.Stat(tCtx, k, name)
				if r, _, err := ls.OpenReader(tCtx, k, name); err == nil {
					_, _ = io.ReadAll(r)
					_ = r.Close()
				}
				_ = ls.Exists(tCtx, k, name)
				if i%5 == 0 {
					_ = ls.Delete(tCtx, k, name)
				}

				_ = gs.Put(tCtx, k, name, payload, "application/octet-stream")
				_, _, _ = gs.Get(tCtx, k, name)
				_, _ = gs.Stat(tCtx, k, name)
				if r, _, err := gs.OpenReader(tCtx, k, name); err == nil {
					_, _ = io.ReadAll(r)
					_ = r.Close()
				}
				_ = gs.Exists(tCtx, k, name)
				if i%5 == 0 {
					_ = gs.Delete(tCtx, k, name)
				}
			}
		}(gID)
	}
	wg.Wait()
}

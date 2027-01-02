package blob

import (
	"bytes"
	"context"
	"crypto/md5"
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

func assertNoTempFilesR126(t *testing.T, root string) {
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

func TestBlobR126_LocalStoreTwoLevelSharedCoversAndModeGuards(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	// Nil receiver contracts.
	var nilLocal *LocalStore
	if err := nilLocal.Put(ctx, KindCovers, "r126.bin", []byte("x"), ""); err == nil {
		t.Fatal("nil LocalStore.Put succeeded, want error")
	}
	if _, _, err := nilLocal.Get(ctx, KindCovers, "r126.bin"); err == nil {
		t.Fatal("nil LocalStore.Get succeeded, want error")
	}
	if _, err := nilLocal.Stat(ctx, KindCovers, "r126.bin"); err == nil {
		t.Fatal("nil LocalStore.Stat succeeded, want error")
	}
	if rc, _, err := nilLocal.OpenReader(ctx, KindCovers, "r126.bin"); err == nil {
		_ = rc.Close()
		t.Fatal("nil LocalStore.OpenReader succeeded, want error")
	}
	if nilLocal.Exists(ctx, KindCovers, "r126.bin") {
		t.Fatal("nil LocalStore.Exists = true, want false")
	}
	if err := nilLocal.Delete(ctx, KindCovers, "r126.bin"); err == nil {
		t.Fatal("nil LocalStore.Delete succeeded, want error")
	}
	if err := nilLocal.Close(); err != nil {
		t.Fatalf("nil LocalStore.Close = %v, want nil", err)
	}

	// Pre-cancelled context rejected across all operations.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	dir := t.TempDir()
	ls := NewLocalStore(dir)
	defer ls.Close()

	if err := ls.Put(cancelled, KindSharedCovers, "r126.bin", []byte("x"), ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("Put(cancelled) = %v, want context.Canceled", err)
	}
	if _, _, err := ls.Get(cancelled, KindSharedCovers, "r126.bin"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Get(cancelled) = %v, want context.Canceled", err)
	}
	if _, err := ls.Stat(cancelled, KindSharedCovers, "r126.bin"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Stat(cancelled) = %v, want context.Canceled", err)
	}
	if rc, _, err := ls.OpenReader(cancelled, KindSharedCovers, "r126.bin"); !errors.Is(err, context.Canceled) {
		if rc != nil {
			_ = rc.Close()
		}
		t.Fatalf("OpenReader(cancelled) = %v, want context.Canceled", err)
	}
	if ls.Exists(cancelled, KindSharedCovers, "r126.bin") {
		t.Fatal("Exists(cancelled) = true, want false")
	}
	if err := ls.Delete(cancelled, KindSharedCovers, "r126.bin"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Delete(cancelled) = %v, want context.Canceled", err)
	}

	// Exact maxBlobFilenameLen (200 bytes) succeeds (tmpBase = 222 < NAME_MAX), 201 bytes fails.
	maxName := strings.Repeat("f", maxBlobFilenameLen)
	overName := strings.Repeat("f", maxBlobFilenameLen+1)
	maxPayload := bytes.Repeat([]byte("dummy-r126-"), 7)
	if err := ls.Put(ctx, KindSharedCovers, maxName, maxPayload, "application/octet-stream"); err != nil {
		t.Fatalf("Put(maxBlobFilenameLen=%d): %v", len(maxName), err)
	}
	if !ls.Exists(ctx, KindSharedCovers, maxName) {
		t.Fatal("Exists(maxBlobFilenameLen) = false, want true")
	}
	if meta, err := ls.Stat(ctx, KindSharedCovers, maxName); err != nil || meta.Size != int64(len(maxPayload)) {
		t.Fatalf("Stat(maxBlobFilenameLen) = (%+v, %v), want size=%d", meta, err, len(maxPayload))
	}
	if rc, _, err := ls.OpenReader(ctx, KindSharedCovers, maxName); err != nil {
		t.Fatalf("OpenReader(maxBlobFilenameLen): %v", err)
	} else {
		got, rErr := io.ReadAll(rc)
		_ = rc.Close()
		if rErr != nil || !bytes.Equal(got, maxPayload) {
			t.Fatalf("OpenReader(maxBlobFilenameLen) mismatch: err=%v len=%d", rErr, len(got))
		}
	}
	if err := ls.Delete(ctx, KindSharedCovers, maxName); err != nil {
		t.Fatalf("Delete(maxBlobFilenameLen): %v", err)
	}
	if err := ls.Put(ctx, KindSharedCovers, overName, maxPayload, ""); err == nil {
		t.Fatal("Put(maxBlobFilenameLen+1) succeeded, want error")
	}
	if err := ls.Delete(ctx, KindSharedCovers, overName); err == nil {
		t.Fatal("Delete(maxBlobFilenameLen+1) succeeded, want error")
	}

	// Exact Exists threshold (59 vs 60 bytes) and sniffing boundaries on KindSharedCovers and KindScans.
	for _, kind := range []string{KindSharedCovers, KindScans} {
		if err := ls.Put(ctx, kind, "r126-59.bin", bytes.Repeat([]byte("a"), 59), ""); err != nil {
			t.Fatalf("Put(%s, 59): %v", kind, err)
		}
		if ls.Exists(ctx, kind, "r126-59.bin") {
			t.Fatalf("Exists(%s, 59) = true, want false", kind)
		}
		if err := ls.Put(ctx, kind, "r126-60.bin", bytes.Repeat([]byte("a"), 60), ""); err != nil {
			t.Fatalf("Put(%s, 60): %v", kind, err)
		}
		if !ls.Exists(ctx, kind, "r126-60.bin") {
			t.Fatalf("Exists(%s, 60) = false, want true", kind)
		}

		for _, size := range []int{0, 1, 511, 512, 513} {
			data := bytes.Repeat([]byte("S"), size)
			name := fmt.Sprintf("r126-sniff-%d.txt", size)
			if err := ls.Put(ctx, kind, name, data, ""); err != nil {
				t.Fatalf("Put(%s, %s): %v", kind, name, err)
			}
			sum := sha256.Sum256(data)
			wantCT := http.DetectContentType(data[:min(len(data), 512)])
			meta, err := ls.Stat(ctx, kind, name)
			if err != nil {
				t.Fatalf("Stat(%s, %s): %v", kind, name, err)
			}
			if meta.Size != int64(size) || meta.ETag != hex.EncodeToString(sum[:]) || meta.ContentType != wantCT {
				t.Fatalf("Stat(%s, %s) = %+v, want size=%d ct=%q", kind, name, meta, size, wantCT)
			}
			rc, rMeta, err := ls.OpenReader(ctx, kind, name)
			if err != nil {
				t.Fatalf("OpenReader(%s, %s): %v", kind, name, err)
			}
			got, rErr := io.ReadAll(rc)
			_ = rc.Close()
			if rErr != nil || !bytes.Equal(got, data) || rMeta.Size != int64(size) || rMeta.ContentType != wantCT {
				t.Fatalf("OpenReader(%s, %s) mismatch: err=%v len=%d meta=%+v", kind, name, rErr, len(got), rMeta)
			}
		}
	}

	// Read-only (0444) regular file is atomically replaced via Put and leaves no temp files.
	roName := "r126-readonly.bin"
	roPath := filepath.Join(dir, "shared", "covers", roName)
	if err := os.WriteFile(roPath, []byte("old-readonly"), 0o444); err != nil {
		t.Fatalf("WriteFile readonly: %v", err)
	}
	newRO := bytes.Repeat([]byte("new-data-"), 8)
	if err := ls.Put(ctx, KindSharedCovers, roName, newRO, ""); err != nil {
		t.Fatalf("Put over 0444 file: %v", err)
	}
	gotRO, _, err := ls.Get(ctx, KindSharedCovers, roName)
	if err != nil || !bytes.Equal(gotRO, newRO) {
		t.Fatalf("Get after readonly replace mismatch: err=%v len=%d", err, len(gotRO))
	}

	// Put failure over directory target leaves no temp files.
	if err := os.MkdirAll(filepath.Join(dir, "shared", "covers", "dir-blocker"), 0o755); err != nil {
		t.Fatalf("MkdirAll dir-blocker: %v", err)
	}
	if err := ls.Put(ctx, KindSharedCovers, "dir-blocker", newRO, ""); err == nil {
		t.Fatal("Put over directory succeeded, want error")
	}
	assertNoTempFilesR126(t, dir)

	// Two-level KindSharedCovers intermediate blockers: regular file at "shared" and at "shared/covers".
	for _, tc := range []struct {
		name  string
		setup func(root string) error
	}{
		{
			name: "shared is regular file",
			setup: func(root string) error {
				return os.WriteFile(filepath.Join(root, "shared"), []byte("blocker"), 0o600)
			},
		},
		{
			name: "shared/covers is regular file",
			setup: func(root string) error {
				if err := os.MkdirAll(filepath.Join(root, "shared"), 0o755); err != nil {
					return err
				}
				return os.WriteFile(filepath.Join(root, "shared", "covers"), []byte("blocker"), 0o600)
			},
		},
		{
			name: "shared is symlink",
			setup: func(root string) error {
				realDir := t.TempDir()
				return os.Symlink(realDir, filepath.Join(root, "shared"))
			},
		},
		{
			name: "shared/covers is symlink",
			setup: func(root string) error {
				realDir := t.TempDir()
				if err := os.MkdirAll(filepath.Join(root, "shared"), 0o755); err != nil {
					return err
				}
				return os.Symlink(realDir, filepath.Join(root, "shared", "covers"))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			if err := tc.setup(root); err != nil {
				t.Fatalf("setup: %v", err)
			}
			s := NewLocalStore(root)
			defer s.Close()
			if err := s.Put(ctx, KindSharedCovers, "r126.bin", newRO, ""); err == nil {
				t.Fatal("Put succeeded, want error")
			}
			if _, _, err := s.Get(ctx, KindSharedCovers, "r126.bin"); err == nil {
				t.Fatal("Get succeeded, want error")
			}
			if _, err := s.Stat(ctx, KindSharedCovers, "r126.bin"); err == nil {
				t.Fatal("Stat succeeded, want error")
			}
			if rc, _, err := s.OpenReader(ctx, KindSharedCovers, "r126.bin"); err == nil {
				_ = rc.Close()
				t.Fatal("OpenReader succeeded, want error")
			}
			if s.Exists(ctx, KindSharedCovers, "r126.bin") {
				t.Fatal("Exists = true, want false")
			}
			if err := s.Delete(ctx, KindSharedCovers, "r126.bin"); err == nil {
				t.Fatal("Delete succeeded, want error")
			}
			assertNoTempFilesR126(t, root)
		})
	}
}

func TestBlobR126_GCSStoreMetadataFallbackAndEdgeContracts(t *testing.T) {
	t.Parallel()

	// Nil receiver and nil client contracts.
	var nilGCS *GCSStore
	emptyGCS := &GCSStore{bucket: "dummy-r126-bucket"}
	for _, tc := range []struct {
		name string
		g    *GCSStore
	}{
		{"nil receiver", nilGCS},
		{"nil client", emptyGCS},
	} {
		if err := tc.g.Put(nil, KindCovers, "r126.bin", []byte("x"), ""); err == nil {
			t.Errorf("%s Put succeeded, want error", tc.name)
		}
		if _, _, err := tc.g.Get(nil, KindCovers, "r126.bin"); err == nil {
			t.Errorf("%s Get succeeded, want error", tc.name)
		}
		if _, err := tc.g.Stat(nil, KindCovers, "r126.bin"); err == nil {
			t.Errorf("%s Stat succeeded, want error", tc.name)
		}
		if rc, _, err := tc.g.OpenReader(nil, KindCovers, "r126.bin"); err == nil {
			_ = rc.Close()
			t.Errorf("%s OpenReader succeeded, want error", tc.name)
		}
		if tc.g.Exists(nil, KindCovers, "r126.bin") {
			t.Errorf("%s Exists = true, want false", tc.name)
		}
		if err := tc.g.Delete(nil, KindCovers, "r126.bin"); err == nil {
			t.Errorf("%s Delete succeeded, want error", tc.name)
		}
		if err := tc.g.Close(); err != nil {
			t.Errorf("%s Close = %v, want nil", tc.name, err)
		}
	}

	g, tr := newTestGCSStore(t)
	ctx := context.Background()

	// Space-only ASCII contentType falls back to DetectContentType; malformed/duplicate params rejected.
	payload := bytes.Repeat([]byte("plain-r126-"), 70) // > 512 bytes
	if err := g.Put(nil, KindSharedCovers, "space-ct.txt", payload, "   "); err != nil {
		t.Fatalf("Put(space-only ct): %v", err)
	}
	meta, err := g.Stat(ctx, KindSharedCovers, "space-ct.txt")
	if err != nil {
		t.Fatalf("Stat(space-ct): %v", err)
	}
	wantSniff := http.DetectContentType(payload[:512])
	if meta.ContentType != wantSniff {
		t.Fatalf("space-only ct stored as %q, want %q", meta.ContentType, wantSniff)
	}
	for _, badCT := range []string{"image/png; a=1; a=2", "image/png; bad", "image/png\r\nX-Test: 1", "image/png\u0085"} {
		if err := g.Put(ctx, KindSharedCovers, "bad-ct.bin", payload, badCT); err == nil {
			t.Errorf("Put(badCT=%q) succeeded, want error", badCT)
		}
	}

	// Stat rejects size == -1 while MD5 takes precedence over ETag and Generation.
	tr.setObject("shared/covers/neg1.bin", &fakeGCSObject{
		data:        payload,
		contentType: "application/octet-stream",
		size:        -1,
		sizeSet:     true,
	})
	if _, err := g.Stat(ctx, KindSharedCovers, "neg1.bin"); err == nil {
		t.Fatal("Stat(size=-1) succeeded, want error")
	}

	rawMD5 := md5.Sum(payload)
	tr.setObject("shared/covers/md5-wins.bin", &fakeGCSObject{
		data:        payload,
		contentType: "application/octet-stream",
		md5Hash:     base64.StdEncoding.EncodeToString(rawMD5[:]),
		etag:        `"etag-secondary"`,
		generation:  777,
	})
	md5Meta, err := g.Stat(ctx, KindSharedCovers, "md5-wins.bin")
	if err != nil {
		t.Fatalf("Stat(md5-wins): %v", err)
	}
	if md5Meta.ETag != hex.EncodeToString(rawMD5[:]) {
		t.Fatalf("Stat(md5-wins).ETag = %q, want MD5 hex %q", md5Meta.ETag, hex.EncodeToString(rawMD5[:]))
	}

	// Unsafe ETag with empty MD5 falls back to decimal Generation.
	for i, badETag := range []string{"bad etag", "a;b", "a,b", "tok\u00a0x"} {
		name := fmt.Sprintf("gen-fallback-%d.bin", i)
		tr.setObject("shared/covers/"+name, &fakeGCSObject{
			data:        payload,
			contentType: "application/octet-stream",
			etag:        badETag,
			generation:  int64(900 + i),
		})
		m, err := g.Stat(ctx, KindSharedCovers, name)
		if err != nil {
			t.Fatalf("Stat(%s): %v", name, err)
		}
		wantGen := fmt.Sprintf("%d", 900+i)
		if m.ETag != wantGen {
			t.Fatalf("Stat(%s).ETag = %q, want generation %q", name, m.ETag, wantGen)
		}
	}

	// OpenReader with invalid stored ContentType (>512 bytes payload) sniffs header cleanly and streams full body.
	for i, badCT := range []string{"image/png\r\nX-Test: 1", "image/png; a=1; a=2", "   "} {
		name := fmt.Sprintf("open-sniff-%d.txt", i)
		tr.setObject("shared/covers/"+name, &fakeGCSObject{
			data:        payload,
			contentType: badCT,
		})
		rc, rMeta, err := g.OpenReader(ctx, KindSharedCovers, name)
		if err != nil {
			t.Fatalf("OpenReader(%s): %v", name, err)
		}
		got, rErr := io.ReadAll(rc)
		_ = rc.Close()
		if rErr != nil || !bytes.Equal(got, payload) || rMeta.ContentType != wantSniff {
			t.Fatalf("OpenReader(%s) = (err=%v len=%d ct=%q), want (nil, %d, %q)", name, rErr, len(got), rMeta.ContentType, len(payload), wantSniff)
		}
	}

	// Exists exact 59 vs 60 byte floor and > maxBlobReadBytes cap.
	tr.setObject("shared/covers/e59.bin", &fakeGCSObject{data: bytes.Repeat([]byte("a"), 59)})
	tr.setObject("shared/covers/e60.bin", &fakeGCSObject{data: bytes.Repeat([]byte("a"), 60)})
	tr.setObject("shared/covers/over.bin", &fakeGCSObject{data: []byte("tiny"), size: maxBlobReadBytes + 1, sizeSet: true})
	if g.Exists(ctx, KindSharedCovers, "e59.bin") {
		t.Fatal("GCS Exists(59) = true, want false")
	}
	if !g.Exists(ctx, KindSharedCovers, "e60.bin") {
		t.Fatal("GCS Exists(60) = false, want true")
	}
	if g.Exists(ctx, KindSharedCovers, "over.bin") {
		t.Fatal("GCS Exists(maxBlobReadBytes+1) = true, want false")
	}
}

func TestBlobR126_BoundedReadCloserAndConcurrentRace(t *testing.T) {
	t.Parallel()

	// Multiple short (n, nil) reads summing exactly to remaining, followed by (0, io.EOF) probe.
	transientErr := errors.New("transient read fault")
	src := &scriptedReader{
		steps: []scriptReadResult{
			{data: []byte("ab"), err: nil},
			{data: []byte("c"), err: transientErr},
			{data: []byte("de"), err: nil},
			{data: nil, err: io.EOF},
		},
	}
	rc := &boundedReadCloser{r: src, c: src, remaining: 5, errMsg: "exceeded"}
	buf := make([]byte, 8)
	if n, err := rc.Read(buf); n != 2 || string(buf[:n]) != "ab" || err != nil {
		t.Fatalf("read 1 = (%d, %q, %v), want (2, ab, nil)", n, string(buf[:n]), err)
	}
	if n, err := rc.Read(buf); n != 1 || string(buf[:n]) != "c" || !errors.Is(err, transientErr) {
		t.Fatalf("read 2 = (%d, %q, %v), want (1, c, transientErr)", n, string(buf[:n]), err)
	}
	if n, err := rc.Read(buf); n != 2 || string(buf[:n]) != "de" || err != nil {
		t.Fatalf("read 3 = (%d, %q, %v), want (2, de, nil)", n, string(buf[:n]), err)
	}
	if n, err := rc.Read(buf); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("probe EOF = (%d, %v), want (0, EOF)", n, err)
	}
	// Subsequent read after EOF stays latched without touching underlying reader again.
	if n, err := rc.Read(buf); n != 0 || !errors.Is(err, io.EOF) || src.idx != 4 {
		t.Fatalf("post-EOF = (%d, %v, idx=%d), want (0, EOF, idx=4)", n, err, src.idx)
	}
	_ = rc.Close()

	// Concurrent atomic overwrite visibility on LocalStore + concurrent GCS tenant ops under -race.
	ctx := context.Background()
	localDir := t.TempDir()
	ls := NewLocalStore(localDir)
	defer ls.Close()

	gTenant, _ := newTestGCSStore(t)
	gTenant.RequireTenantUID = true

	payloadA := bytes.Repeat([]byte("A"), 128)
	payloadB := bytes.Repeat([]byte("B"), 128)
	sharedName := "r126-atomic.bin"
	if err := ls.Put(ctx, KindSharedCovers, sharedName, payloadA, ""); err != nil {
		t.Fatalf("seed local Put: %v", err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 32)

	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			tenantCtx := db.WithUserID(ctx, fmt.Sprintf("tenant-r126-%d", id))
			for i := 0; i < 20; i++ {
				p := payloadA
				if (id+i)%2 == 1 {
					p = payloadB
				}
				if err := ls.Put(ctx, KindSharedCovers, sharedName, p, ""); err != nil {
					errCh <- fmt.Errorf("local atomic Put: %w", err)
					return
				}
				if err := gTenant.Put(tenantCtx, KindCovers, fmt.Sprintf("t-%d.bin", i%2), p, "application/octet-stream"); err != nil {
					errCh <- fmt.Errorf("gcs Put: %w", err)
					return
				}
				if err := gTenant.Put(tenantCtx, KindScans, fmt.Sprintf("s-%d.bin", i%2), p, "application/octet-stream"); err != nil {
					errCh <- fmt.Errorf("gcs scan Put: %w", err)
					return
				}
			}
		}(w)
	}

	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			tenantCtx := db.WithUserID(ctx, fmt.Sprintf("tenant-r126-%d", id))
			for i := 0; i < 20; i++ {
				data, _, err := ls.Get(ctx, KindSharedCovers, sharedName)
				if err != nil {
					errCh <- fmt.Errorf("local Get: %w", err)
					return
				}
				if !bytes.Equal(data, payloadA) && !bytes.Equal(data, payloadB) {
					errCh <- fmt.Errorf("torn read on %s: len=%d", sharedName, len(data))
					return
				}
				_ = ls.Exists(ctx, KindSharedCovers, sharedName)
				_ = gTenant.Exists(tenantCtx, KindCovers, fmt.Sprintf("t-%d.bin", i%2))
				if m, err := ls.Stat(ctx, KindSharedCovers, sharedName); err != nil || m.Size != 128 {
					errCh <- fmt.Errorf("local Stat unexpected: (%+v, %v)", m, err)
					return
				}
			}
		}(r)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	assertNoTempFilesR126(t, localDir)
}

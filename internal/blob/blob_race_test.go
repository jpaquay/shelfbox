package blob

import (
	"bytes"
	"context"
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

func TestValidateKindAndBaseHardening(t *testing.T) {
	ctx := context.Background()
	st := NewLocalStore(t.TempDir())
	defer st.Close()
	g := &GCSStore{bucket: testGCSBucket}
	payload := bytes.Repeat([]byte("V"), 64)

	invalidNames := []string{
		"",
		"   ",
		".",
		"..",
		"/",
		`\`,
		"foo/",
		`foo\`,
		`a\b.jpg`,
		`..\evil\book.jpg`,
		"\tbook.jpg",
		"book.jpg\n",
		"book.jpg\r",
		"book\v.jpg",
		"book\f.jpg",
		"book\x00.jpg",
		"book\x1f.jpg",
		"book\x7f.jpg",
		"bad\xff\xfe.jpg",
		strings.Repeat("a", maxBlobFilenameLen+1) + ".jpg",
		strings.Repeat("x", maxBlobFilenameLen+1),
	}
	for _, name := range invalidNames {
		if _, _, err := validateKindAndBase(KindCovers, name); err == nil {
			t.Errorf("validateKindAndBase(%q) expected error", name)
		}
		if err := st.Put(ctx, KindCovers, name, payload, "image/jpeg"); err == nil {
			t.Errorf("LocalStore.Put(%q) expected error", name)
		}
		if _, err := g.objectKey(ctx, KindCovers, name); err == nil {
			t.Errorf("GCSStore.objectKey(%q) expected error", name)
		}
	}

	// Exact maxBlobFilenameLen boundary succeeds end-to-end including atomic temp rename.
	maxName := strings.Repeat("m", maxBlobFilenameLen-4) + ".jpg"
	if len(maxName) != maxBlobFilenameLen {
		t.Fatalf("len(maxName) = %d, want %d", len(maxName), maxBlobFilenameLen)
	}
	if err := st.Put(ctx, KindCovers, maxName, payload, "image/jpeg"); err != nil {
		t.Fatalf("Put maxName: %v", err)
	}
	if !st.Exists(ctx, KindCovers, maxName) {
		t.Fatal("expected Exists=true for maxName")
	}
	got, _, err := st.Get(ctx, KindCovers, maxName)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("Get maxName: len=%d err=%v", len(got), err)
	}
	if err := st.Delete(ctx, KindCovers, maxName); err != nil {
		t.Fatalf("Delete maxName: %v", err)
	}

	// NUL byte in dataDir fails closed on all LocalStore methods.
	nulStore := NewLocalStore(t.TempDir() + "\x00bad")
	if err := nulStore.Put(ctx, KindCovers, "a.jpg", payload, "image/jpeg"); err == nil {
		t.Fatal("expected Put error for NUL dataDir")
	}
	if _, _, err := nulStore.Get(ctx, KindCovers, "a.jpg"); err == nil {
		t.Fatal("expected Get error for NUL dataDir")
	}
	if _, err := nulStore.Stat(ctx, KindCovers, "a.jpg"); err == nil {
		t.Fatal("expected Stat error for NUL dataDir")
	}
	if _, _, err := nulStore.OpenReader(ctx, KindCovers, "a.jpg"); err == nil {
		t.Fatal("expected OpenReader error for NUL dataDir")
	}
	if nulStore.Exists(ctx, KindCovers, "a.jpg") {
		t.Fatal("expected Exists=false for NUL dataDir")
	}
	if err := nulStore.Delete(ctx, KindCovers, "a.jpg"); err == nil {
		t.Fatal("expected Delete error for NUL dataDir")
	}
}

func TestLocalStoreOversizedPutRejected(t *testing.T) {
	ctx := context.Background()
	rootDir := t.TempDir()
	st := NewLocalStore(rootDir)
	defer st.Close()

	oversized := make([]byte, maxBlobWriteBytes+1)
	err := st.Put(ctx, KindCovers, "huge.bin", oversized, "application/octet-stream")
	if err == nil || !strings.Contains(err.Error(), "exceeds") || !strings.Contains(err.Error(), "byte limit") {
		t.Fatalf("expected oversized Put error, got %v", err)
	}
	if st.Exists(ctx, KindCovers, "huge.bin") {
		t.Fatal("oversized blob must not be created on disk")
	}
	entries, readErr := os.ReadDir(rootDir)
	if readErr != nil {
		t.Fatalf("ReadDir rootDir: %v", readErr)
	}
	if len(entries) != 0 {
		t.Fatalf("expected no dirs/temp files created on oversized Put, found %d", len(entries))
	}
}

func TestLocalStoreConcurrentReadWriteDeleteRace(t *testing.T) {
	ctx := context.Background()
	rootDir := t.TempDir()
	st := NewLocalStore(rootDir)
	defer st.Close()

	const workers = 10
	const iters = 20
	versions := make([][]byte, workers)
	validSet := make(map[string]struct{}, workers)
	for i := 0; i < workers; i++ {
		b := bytes.Repeat([]byte{byte('A' + i)}, 128+(i*17))
		versions[i] = b
		validSet[string(b)] = struct{}{}
	}

	kinds := []string{KindCovers, KindSharedCovers, KindScans}
	var wg sync.WaitGroup
	errCh := make(chan error, workers*4)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			payload := versions[id]
			kind := kinds[id%len(kinds)]
			privateKey := fmt.Sprintf("w-%d.bin", id)

			for i := 0; i < iters; i++ {
				// Private key round-trip across Put/Exists/Stat/Get/OpenReader/Delete.
				if err := st.Put(ctx, kind, privateKey, payload, "application/octet-stream"); err != nil {
					errCh <- fmt.Errorf("private Put(%d,%d): %w", id, i, err)
					return
				}
				if !st.Exists(ctx, kind, privateKey) {
					errCh <- fmt.Errorf("private Exists(%d,%d) = false", id, i)
					return
				}
				meta, err := st.Stat(ctx, kind, privateKey)
				if err != nil || meta.Size != int64(len(payload)) || meta.ETag == "" {
					errCh <- fmt.Errorf("private Stat(%d,%d): meta=%+v err=%v", id, i, meta, err)
					return
				}
				got, _, err := st.Get(ctx, kind, privateKey)
				if err != nil || !bytes.Equal(got, payload) {
					errCh <- fmt.Errorf("private Get(%d,%d): len=%d err=%v", id, i, len(got), err)
					return
				}
				rc, _, err := st.OpenReader(ctx, kind, privateKey)
				if err != nil {
					errCh <- fmt.Errorf("private OpenReader(%d,%d): %w", id, i, err)
					return
				}
				streamed, readErr := io.ReadAll(rc)
				_ = rc.Close()
				if readErr != nil || !bytes.Equal(streamed, payload) {
					errCh <- fmt.Errorf("private stream(%d,%d): len=%d err=%v", id, i, len(streamed), readErr)
					return
				}
				if i%3 == 0 {
					if err := st.Delete(ctx, kind, privateKey); err != nil {
						errCh <- fmt.Errorf("private Delete(%d,%d): %w", id, i, err)
						return
					}
				}

				// Shared hot key: reads may see os.ErrNotExist or any complete version, never torn bytes.
				if err := st.Put(ctx, KindCovers, "hot.bin", payload, "application/octet-stream"); err != nil {
					errCh <- fmt.Errorf("hot Put(%d,%d): %w", id, i, err)
					return
				}
				if data, _, err := st.Get(ctx, KindCovers, "hot.bin"); err == nil {
					if _, ok := validSet[string(data)]; !ok {
						errCh <- fmt.Errorf("hot Get(%d,%d) observed torn/corrupt payload len=%d", id, i, len(data))
						return
					}
				} else if !errors.Is(err, os.ErrNotExist) {
					errCh <- fmt.Errorf("hot Get(%d,%d) unexpected err: %v", id, i, err)
					return
				}
				if rc, _, err := st.OpenReader(ctx, KindCovers, "hot.bin"); err == nil {
					data, rErr := io.ReadAll(rc)
					_ = rc.Close()
					if rErr == nil {
						if _, ok := validSet[string(data)]; !ok {
							errCh <- fmt.Errorf("hot OpenReader(%d,%d) observed torn/corrupt payload len=%d", id, i, len(data))
							return
						}
					}
				} else if !errors.Is(err, os.ErrNotExist) {
					errCh <- fmt.Errorf("hot OpenReader(%d,%d) unexpected err: %v", id, i, err)
					return
				}
				_ = st.Exists(ctx, KindCovers, "hot.bin")
				if _, err := st.Stat(ctx, KindCovers, "hot.bin"); err != nil && !errors.Is(err, os.ErrNotExist) {
					errCh <- fmt.Errorf("hot Stat(%d,%d) unexpected err: %v", id, i, err)
					return
				}
				if id%4 == 0 && i%5 == 0 {
					if err := st.Delete(ctx, KindCovers, "hot.bin"); err != nil {
						errCh <- fmt.Errorf("hot Delete(%d,%d): %w", id, i, err)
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

	// Ensure no leftover .tmp-* files remain in any kind directory.
	for _, relDir := range []string{"covers", "scans", filepath.Join("shared", "covers")} {
		entries, err := os.ReadDir(filepath.Join(rootDir, relDir))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			t.Fatalf("ReadDir %s: %v", relDir, err)
		}
		for _, e := range entries {
			if strings.Contains(e.Name(), ".tmp-") {
				t.Fatalf("leftover temp file in %s: %s", relDir, e.Name())
			}
		}
	}
}

func TestGCSStoreHardeningAndGuards(t *testing.T) {
	ctx := context.Background()

	// Invalid bucket names rejected before constructing a GCS client.
	badBuckets := []string{
		"ab",
		"../bucket",
		"a/b",
		`a\b`,
		"bucket..name",
		".leading",
		"trailing.",
		"-leading",
		"trailing-",
		"b?x=1",
		"b#frag",
		"b%20name",
		"b@host",
		"b\x00x",
		"b\nx",
		"bad\xffname",
		strings.Repeat("a", 223),
	}
	for _, name := range badBuckets {
		g, err := NewGCSStore(ctx, name)
		if err == nil || !strings.Contains(err.Error(), "invalid GCS_BUCKET name") {
			if g != nil {
				_ = g.Close()
			}
			t.Errorf("NewGCSStore(%q) = (%v, %v), want invalid GCS_BUCKET name error", name, g, err)
		}
	}

	// Invalid UTF-8 rejected in tenant UID.
	if isValidTenantUID("uid-\xff-bad") {
		t.Fatal("expected invalid UTF-8 tenant UID to be rejected")
	}

	// Nil and zero-value GCSStore fail closed without panicking.
	for _, tc := range []struct {
		name string
		g    *GCSStore
	}{
		{"nil receiver", nil},
		{"nil client", &GCSStore{bucket: testGCSBucket}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.g.Put(ctx, KindCovers, "a.jpg", []byte("x"), "image/jpeg"); err == nil {
				t.Fatal("expected Put error")
			}
			if _, _, err := tc.g.Get(ctx, KindCovers, "a.jpg"); err == nil {
				t.Fatal("expected Get error")
			}
			if _, err := tc.g.Stat(ctx, KindCovers, "a.jpg"); err == nil {
				t.Fatal("expected Stat error")
			}
			if _, _, err := tc.g.OpenReader(ctx, KindCovers, "a.jpg"); err == nil {
				t.Fatal("expected OpenReader error")
			}
			if tc.g.Exists(ctx, KindCovers, "a.jpg") {
				t.Fatal("expected Exists=false")
			}
			if err := tc.g.Delete(ctx, KindCovers, "a.jpg"); err == nil {
				t.Fatal("expected Delete error")
			}
			if err := tc.g.Close(); err != nil {
				t.Fatalf("expected Close nil error, got %v", err)
			}
		})
	}

	// Oversized Put rejected before issuing any HTTP request.
	g, tr := newTestGCSStore(t)
	before := tr.reqs.Load()
	err := g.Put(ctx, KindCovers, "too-big.bin", make([]byte, maxBlobWriteBytes+1), "application/octet-stream")
	if err == nil || !strings.Contains(err.Error(), "exceeds") || !strings.Contains(err.Error(), "byte limit") {
		t.Fatalf("expected oversized GCS Put error, got %v", err)
	}
	if after := tr.reqs.Load(); after != before {
		t.Fatalf("expected 0 HTTP requests on oversized Put, got %d", after-before)
	}
}

func TestGCSStoreConcurrentMultiTenantRace(t *testing.T) {
	g, tr := newTestGCSStore(t)
	const tenants = 8
	const iters = 10

	var wg sync.WaitGroup
	errCh := make(chan error, tenants*2)

	for i := 0; i < tenants; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			uid := fmt.Sprintf("tenant-%d", id)
			tctx := db.WithUserID(context.Background(), uid)
			coverPayload := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, bytes.Repeat([]byte{byte('a' + id)}, 96)...)
			scanPayload := append([]byte{0xff, 0xd8, 0xff, 0xe0}, bytes.Repeat([]byte{byte('0' + id)}, 112)...)

			for n := 0; n < iters; n++ {
				if err := g.Put(tctx, KindCovers, "same.png", coverPayload, "image/png"); err != nil {
					errCh <- fmt.Errorf("cover Put(%s,%d): %w", uid, n, err)
					return
				}
				if err := g.Put(tctx, KindScans, "same.jpg", scanPayload, "image/jpeg"); err != nil {
					errCh <- fmt.Errorf("scan Put(%s,%d): %w", uid, n, err)
					return
				}
				if !g.Exists(tctx, KindCovers, "same.png") || !g.Exists(tctx, KindScans, "same.jpg") {
					errCh <- fmt.Errorf("Exists false for %s iter %d", uid, n)
					return
				}
				gotCover, _, err := g.Get(tctx, KindCovers, "same.png")
				if err != nil || !bytes.Equal(gotCover, coverPayload) {
					errCh <- fmt.Errorf("cover isolation mismatch for %s iter %d: err=%v", uid, n, err)
					return
				}
				rc, meta, err := g.OpenReader(tctx, KindScans, "same.jpg")
				if err != nil {
					errCh <- fmt.Errorf("scan OpenReader(%s,%d): %w", uid, n, err)
					return
				}
				gotScan, rErr := io.ReadAll(rc)
				_ = rc.Close()
				if rErr != nil || !bytes.Equal(gotScan, scanPayload) || meta.Size != int64(len(scanPayload)) {
					errCh <- fmt.Errorf("scan isolation mismatch for %s iter %d: err=%v meta=%+v", uid, n, rErr, meta)
					return
				}
				if _, err := g.Stat(tctx, KindCovers, "same.png"); err != nil {
					errCh <- fmt.Errorf("cover Stat(%s,%d): %w", uid, n, err)
					return
				}
				if n%4 == 0 {
					if err := g.Delete(tctx, KindScans, "same.jpg"); err != nil {
						errCh <- fmt.Errorf("scan Delete(%s,%d): %w", uid, n, err)
						return
					}
				}
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}

	// Verify every tenant's cover stayed strictly under users/<uid>/covers/same.png.
	for i := 0; i < tenants; i++ {
		wantKey := fmt.Sprintf("users/tenant-%d/covers/same.png", i)
		if _, ok := tr.getObject(wantKey); !ok {
			t.Fatalf("missing expected tenant-scoped object %q", wantKey)
		}
	}
}

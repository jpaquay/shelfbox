package blob

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/jpaquay/shelfbox/internal/db"
)

func TestLocalStorePutGetExistsDeleteAndTraversalGuard(t *testing.T) {
	ctx := context.Background()
	st := NewLocalStore(t.TempDir())
	defer st.Close()

	payload := bytes.Repeat([]byte("A"), 128)
	if err := st.Put(ctx, KindCovers, "book1.jpg", payload, "image/jpeg"); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if !st.Exists(ctx, KindCovers, "book1.jpg") {
		t.Fatal("expected Exists=true")
	}

	got, ct, err := st.Get(ctx, KindCovers, "book1.jpg")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("retrieved payload mismatch")
	}
	if ct == "" {
		t.Fatal("expected non-empty content type")
	}

	if err := st.Delete(ctx, KindCovers, "book1.jpg"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if st.Exists(ctx, KindCovers, "book1.jpg") {
		t.Fatal("expected Exists=false after delete")
	}
	if _, _, err := st.Get(ctx, KindCovers, "book1.jpg"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected os.ErrNotExist after delete, got %v", err)
	}

	// Path traversal names with separators fail validation cleanly.
	if err := st.Put(ctx, "invalid", "x.jpg", payload, "image/jpeg"); err == nil {
		t.Fatal("expected invalid kind error")
	}
	if err := st.Put(ctx, KindCovers, "..", payload, "image/jpeg"); err == nil {
		t.Fatal("expected invalid filename error")
	}
	if err := st.Put(ctx, KindCovers, "sub/book.jpg", payload, "image/jpeg"); err == nil {
		t.Fatal("expected slash path separator to be rejected")
	}
	if err := st.Put(ctx, KindCovers, "../evil/book.png", payload, "image/jpeg"); err == nil {
		t.Fatal("expected traversal path separator to be rejected")
	}
}

func TestGCSObjectKeyScoping(t *testing.T) {
	g := &GCSStore{bucket: "test-bucket"}
	if _, err := g.objectKey(db.WithUserID(context.Background(), db.DefaultUserID), KindCovers, "../evil/book.png"); err == nil {
		t.Fatal("expected traversal filename with slashes to be rejected")
	}
	keyDefault, err := g.objectKey(db.WithUserID(context.Background(), db.DefaultUserID), KindCovers, "book.png")
	if err != nil {
		t.Fatalf("objectKey default: %v", err)
	}
	if keyDefault != "covers/book.png" {
		t.Fatalf("expected covers/book.png, got %q", keyDefault)
	}

	gStrict := &GCSStore{bucket: "test-bucket", RequireTenantUID: true}
	if _, err := gStrict.objectKey(context.Background(), KindCovers, "book.png"); err == nil {
		t.Fatal("expected RequireTenantUID to reject empty UID")
	}
	if _, err := gStrict.objectKey(db.WithUserID(context.Background(), db.DefaultUserID), KindCovers, "book.png"); err == nil {
		t.Fatal("expected RequireTenantUID to reject default UID")
	}
	if _, err := gStrict.objectKey(db.WithUserID(context.Background(), "uid-123"), KindCovers, "book.png"); err != nil {
		t.Fatalf("expected RequireTenantUID to allow valid tenant UID: %v", err)
	}

	keyUser, err := g.objectKey(db.WithUserID(context.Background(), "uid-123"), KindScans, "scan1.jpg")
	if err != nil {
		t.Fatalf("objectKey user: %v", err)
	}
	if keyUser != "scans/uid-123/scan1.jpg" {
		t.Fatalf("expected scans/uid-123/scan1.jpg, got %q", keyUser)
	}

	keyCoverUser, err := g.objectKey(db.WithUserID(context.Background(), "uid-123"), KindCovers, "cover1.jpg")
	if err != nil {
		t.Fatalf("objectKey user cover: %v", err)
	}
	if keyCoverUser != "users/uid-123/covers/cover1.jpg" {
		t.Fatalf("expected users/uid-123/covers/cover1.jpg, got %q", keyCoverUser)
	}

	keyShared, err := g.objectKey(db.WithUserID(context.Background(), "uid-123"), KindSharedCovers, "abc123.jpg")
	if err != nil {
		t.Fatalf("objectKey shared: %v", err)
	}
	if keyShared != "shared/covers/abc123.jpg" {
		t.Fatalf("expected shared/covers/abc123.jpg, got %q", keyShared)
	}

	for _, badUID := range []string{"../other", "a/b", "uid\\x"} {
		if _, err := g.objectKey(db.WithUserID(context.Background(), badUID), KindCovers, "c.jpg"); err == nil {
			t.Fatalf("expected error for invalid uid %q", badUID)
		}
	}
}

func TestLocalStoreStreamAndConcurrentPut(t *testing.T) {
	ctx := context.Background()
	st := NewLocalStore(t.TempDir())
	defer st.Close()

	payload := bytes.Repeat([]byte("B"), 2048)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := st.Put(ctx, KindCovers, "race.bin", payload, "application/octet-stream"); err != nil {
				t.Errorf("concurrent Put failed: %v", err)
			}
		}()
	}
	wg.Wait()

	meta, err := st.Stat(ctx, KindCovers, "race.bin")
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if meta.Size != int64(len(payload)) || meta.ETag == "" {
		t.Fatalf("unexpected meta: %+v", meta)
	}

	rc, rmeta, err := st.OpenReader(ctx, KindCovers, "race.bin")
	if err != nil {
		t.Fatalf("OpenReader: %v", err)
	}
	defer rc.Close()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, payload) || rmeta.Size != meta.Size {
		t.Fatalf("streamed payload mismatch: len=%d meta=%+v", len(got), rmeta)
	}
}

func TestLocalStoreSymlinkAndControlCharGuards(t *testing.T) {
	ctx := context.Background()
	rootDir := t.TempDir()
	outsideDir := t.TempDir()
	secretFile := filepath.Join(outsideDir, "secret.txt")
	secretContent := bytes.Repeat([]byte("S"), 128)
	if err := os.WriteFile(secretFile, secretContent, 0o600); err != nil {
		t.Fatalf("WriteFile secret: %v", err)
	}

	st := NewLocalStore(rootDir)
	defer st.Close()

	// Control characters / NUL rejected on both LocalStore and GCSStore.
	g := &GCSStore{bucket: "test-bucket"}
	for _, badName := range []string{"foo\x00bar.jpg", "foo\nbar.jpg", "foo\rbar.jpg", ".", "..", ""} {
		if err := st.Put(ctx, KindCovers, badName, secretContent, "image/jpeg"); err == nil {
			t.Fatalf("LocalStore.Put(%q) expected error", badName)
		}
		if _, err := g.objectKey(ctx, KindCovers, badName); err == nil {
			t.Fatalf("GCSStore.objectKey(%q) expected error", badName)
		}
	}

	// Empty dataDir fails closed.
	emptyStore := NewLocalStore("")
	if err := emptyStore.Put(ctx, KindCovers, "a.jpg", secretContent, "image/jpeg"); err == nil {
		t.Fatal("expected error for empty dataDir")
	}
	if _, _, err := emptyStore.Get(ctx, KindCovers, "a.jpg"); err == nil {
		t.Fatal("expected error on Get for empty dataDir")
	}

	// File symlink escaping rootDir must be blocked.
	coversDir := filepath.Join(rootDir, KindCovers)
	if err := os.MkdirAll(coversDir, 0o755); err != nil {
		t.Fatalf("MkdirAll covers: %v", err)
	}
	fileLink := filepath.Join(coversDir, "escape.jpg")
	if err := os.Symlink(secretFile, fileLink); err != nil {
		t.Fatalf("Symlink file: %v", err)
	}
	if _, _, err := st.Get(ctx, KindCovers, "escape.jpg"); err == nil {
		t.Fatal("expected symlink escape blocked in Get")
	}
	if _, err := st.Stat(ctx, KindCovers, "escape.jpg"); err == nil {
		t.Fatal("expected symlink escape blocked in Stat")
	}
	if _, _, err := st.OpenReader(ctx, KindCovers, "escape.jpg"); err == nil {
		t.Fatal("expected symlink escape blocked in OpenReader")
	}
	if st.Exists(ctx, KindCovers, "escape.jpg") {
		t.Fatal("expected symlink escape to report Exists=false")
	}

	// Directory symlink escaping rootDir must be blocked even on Put.
	scansLink := filepath.Join(rootDir, KindScans)
	if err := os.Symlink(outsideDir, scansLink); err != nil {
		t.Fatalf("Symlink dir: %v", err)
	}
	if err := st.Put(ctx, KindScans, "pwn.jpg", secretContent, "image/jpeg"); err == nil {
		t.Fatal("expected symlinked directory blocked in Put")
	}
	if _, _, err := st.Get(ctx, KindScans, "secret.txt"); err == nil {
		t.Fatal("expected symlinked directory blocked in Get")
	}

	// Additional malicious GCS tenant UIDs rejected.
	for _, badUID := range []string{"uid%2e%2e", "uid?x=1", "uid#frag", "uid@host", "uid\x00x", "uid\nx", "..", "."} {
		if _, err := g.objectKey(db.WithUserID(ctx, badUID), KindCovers, "c.jpg"); err == nil {
			t.Fatalf("expected GCSStore.objectKey error for bad UID %q", badUID)
		}
	}
}

func TestLocalStoreEdgeAndErrorPaths(t *testing.T) {
	ctx := context.Background()
	rootDir := t.TempDir()
	st := NewLocalStore(rootDir)
	defer st.Close()

	// Delete and Exists on non-existent dataDir behave cleanly without error.
	missingDirStore := NewLocalStore(filepath.Join(rootDir, "does-not-exist"))
	if err := missingDirStore.Delete(ctx, KindCovers, "absent.jpg"); err != nil {
		t.Fatalf("Delete missing dataDir: %v", err)
	}
	if missingDirStore.Exists(ctx, KindCovers, "absent.jpg") {
		t.Fatal("expected Exists=false for missing dataDir")
	}
	if err := missingDirStore.Delete(ctx, "invalid", "a.jpg"); err == nil {
		t.Fatal("expected Delete error for invalid kind")
	}
	if missingDirStore.Exists(ctx, "invalid", "a.jpg") {
		t.Fatal("expected Exists=false for invalid kind")
	}

	// Empty dataDir rejects Delete, Stat, OpenReader, and returns Exists=false.
	empty := NewLocalStore("")
	if err := empty.Delete(ctx, KindCovers, "a.jpg"); err == nil {
		t.Fatal("expected Delete error for empty dataDir")
	}
	if _, err := empty.Stat(ctx, KindCovers, "a.jpg"); err == nil {
		t.Fatal("expected Stat error for empty dataDir")
	}
	if _, _, err := empty.OpenReader(ctx, KindCovers, "a.jpg"); err == nil {
		t.Fatal("expected OpenReader error for empty dataDir")
	}
	if empty.Exists(ctx, KindCovers, "a.jpg") {
		t.Fatal("expected Exists=false for empty dataDir")
	}

	// dataDir pointing to a regular file fails openRoot cleanly.
	fileAsDir := filepath.Join(rootDir, "not-a-dir")
	if err := os.WriteFile(fileAsDir, []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	badRoot := NewLocalStore(fileAsDir)
	if err := badRoot.Put(ctx, KindCovers, "a.jpg", []byte("data"), "image/jpeg"); err == nil {
		t.Fatal("expected Put error when dataDir is a file")
	}
	if _, _, err := badRoot.Get(ctx, KindCovers, "a.jpg"); err == nil {
		t.Fatal("expected Get error when dataDir is a file")
	}
	if err := badRoot.Delete(ctx, KindCovers, "a.jpg"); err == nil {
		t.Fatal("expected Delete error when dataDir is a file")
	}

	// Non-regular entry (directory) inside covers/ rejected by Get/Stat/OpenReader/Exists.
	dirBlob := filepath.Join(rootDir, KindCovers, "subdir.jpg")
	if err := os.MkdirAll(dirBlob, 0o755); err != nil {
		t.Fatalf("MkdirAll dirBlob: %v", err)
	}
	if _, _, err := st.Get(ctx, KindCovers, "subdir.jpg"); err == nil {
		t.Fatal("expected Get error on directory")
	}
	if _, err := st.Stat(ctx, KindCovers, "subdir.jpg"); err == nil {
		t.Fatal("expected Stat error on directory")
	}
	if _, _, err := st.OpenReader(ctx, KindCovers, "subdir.jpg"); err == nil {
		t.Fatal("expected OpenReader error on directory")
	}
	if st.Exists(ctx, KindCovers, "subdir.jpg") {
		t.Fatal("expected Exists=false on directory")
	}

	// 0-byte and 59-byte blobs: Get/Stat/OpenReader succeed; Exists enforces >=60 byte floor.
	for _, tc := range []struct {
		name string
		data []byte
		want bool
	}{
		{"empty.bin", nil, false},
		{"short59.bin", bytes.Repeat([]byte("S"), 59), false},
		{"exact60.bin", bytes.Repeat([]byte("E"), 60), true},
	} {
		if err := st.Put(ctx, KindSharedCovers, tc.name, tc.data, ""); err != nil {
			t.Fatalf("Put %s: %v", tc.name, err)
		}
		if got := st.Exists(ctx, KindSharedCovers, tc.name); got != tc.want {
			t.Fatalf("Exists(%s) = %v, want %v", tc.name, got, tc.want)
		}
		got, _, err := st.Get(ctx, KindSharedCovers, tc.name)
		if err != nil || !bytes.Equal(got, tc.data) {
			t.Fatalf("Get(%s) mismatch: len=%d err=%v", tc.name, len(got), err)
		}
		meta, err := st.Stat(ctx, KindSharedCovers, tc.name)
		if err != nil || meta.Size != int64(len(tc.data)) || meta.ETag == "" {
			t.Fatalf("Stat(%s) unexpected meta=%+v err=%v", tc.name, meta, err)
		}
		rc, rmeta, err := st.OpenReader(ctx, KindSharedCovers, tc.name)
		if err != nil {
			t.Fatalf("OpenReader(%s): %v", tc.name, err)
		}
		streamed, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil || !bytes.Equal(streamed, tc.data) || rmeta.Size != int64(len(tc.data)) {
			t.Fatalf("OpenReader(%s) mismatch: len=%d meta=%+v err=%v", tc.name, len(streamed), rmeta, err)
		}
	}

	// Delete missing file succeeds idempotently.
	if err := st.Delete(ctx, KindSharedCovers, "never-existed.bin"); err != nil {
		t.Fatalf("Delete missing file: %v", err)
	}

	// Delete through symlinked directory is blocked.
	outsideDir := t.TempDir()
	scansLink := filepath.Join(rootDir, KindScans)
	if err := os.Symlink(outsideDir, scansLink); err != nil {
		t.Fatalf("Symlink scans: %v", err)
	}
	if err := st.Delete(ctx, KindScans, "secret.jpg"); err == nil {
		t.Fatal("expected Delete blocked through symlinked directory")
	}

	// No leftover .tmp-* files in shared/covers after atomic Puts.
	entries, err := os.ReadDir(filepath.Join(rootDir, "shared", "covers"))
	if err != nil {
		t.Fatalf("ReadDir shared/covers: %v", err)
	}
	for _, e := range entries {
		if filepath.Ext(e.Name()) != ".bin" {
			t.Fatalf("unexpected leftover file in shared/covers: %s", e.Name())
		}
	}
}

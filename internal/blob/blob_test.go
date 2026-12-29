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

	// Path traversal names collapse to filepath.Base or fail validation cleanly.
	if err := st.Put(ctx, "invalid", "x.jpg", payload, "image/jpeg"); err == nil {
		t.Fatal("expected invalid kind error")
	}
	if err := st.Put(ctx, KindCovers, "..", payload, "image/jpeg"); err == nil {
		t.Fatal("expected invalid filename error")
	}
}

func TestGCSObjectKeyScoping(t *testing.T) {
	g := &GCSStore{bucket: "test-bucket"}
	keyDefault, err := g.objectKey(db.WithUserID(context.Background(), db.DefaultUserID), KindCovers, "../evil/book.png")
	if err != nil {
		t.Fatalf("objectKey default: %v", err)
	}
	if keyDefault != "covers/book.png" {
		t.Fatalf("expected sanitized covers/book.png, got %q", keyDefault)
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

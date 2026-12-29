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
	root := t.TempDir()
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideFile, bytes.Repeat([]byte("S"), 128), 0o600); err != nil {
		t.Fatalf("write outside file: %v", err)
	}

	// Empty dataDir fails closed.
	emptyStore := NewLocalStore("")
	if err := emptyStore.Put(ctx, KindCovers, "a.jpg", []byte("data"), "image/jpeg"); err == nil {
		t.Fatal("expected error for empty dataDir")
	}

	st := NewLocalStore(root)
	// Control chars and NUL bytes rejected.
	for _, bad := range []string{"foo\x00bar.jpg", "foo\nbar.jpg", "   ", `..\evil.jpg`} {
		if err := st.Put(ctx, KindCovers, bad, []byte("data"), "image/jpeg"); err == nil {
			t.Fatalf("expected error for bad filename %q", bad)
		}
	}

	// Symlinked blob file rejected on Get, Stat, OpenReader, Exists, Delete.
	coversDir := filepath.Join(root, KindCovers)
	if err := os.MkdirAll(coversDir, 0o755); err != nil {
		t.Fatalf("mkdir covers: %v", err)
	}
	linkPath := filepath.Join(coversDir, "leak.jpg")
	if err := os.Symlink(outsideFile, linkPath); err != nil {
		t.Fatalf("symlink file: %v", err)
	}
	if _, _, err := st.Get(ctx, KindCovers, "leak.jpg"); err == nil {
		t.Fatal("expected Get to reject symlinked blob")
	}
	if _, err := st.Stat(ctx, KindCovers, "leak.jpg"); err == nil {
		t.Fatal("expected Stat to reject symlinked blob")
	}
	if _, _, err := st.OpenReader(ctx, KindCovers, "leak.jpg"); err == nil {
		t.Fatal("expected OpenReader to reject symlinked blob")
	}
	if st.Exists(ctx, KindCovers, "leak.jpg") {
		t.Fatal("expected Exists to return false for symlinked blob")
	}
	if err := st.Delete(ctx, KindCovers, "leak.jpg"); err == nil {
		t.Fatal("expected Delete to reject symlinked blob")
	}

	// Symlinked kind directory pointing outside root rejected.
	if err := os.Symlink(outsideDir, filepath.Join(root, KindScans)); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}
	if err := st.Put(ctx, KindScans, "escape.jpg", []byte("evil"), "image/jpeg"); err == nil {
		t.Fatal("expected Put to reject symlinked kind dir escaping root")
	}
	if _, _, err := st.Get(ctx, KindScans, "secret.txt"); err == nil {
		t.Fatal("expected Get to reject symlinked kind dir escaping root")
	}
}

func TestGCSStoreTenantUIDAndNilClientGuards(t *testing.T) {
	ctx := context.Background()
	g := &GCSStore{bucket: "test-bucket"}

	for _, badUID := range []string{"../shared", "alice/bob", `alice\bob`, "alice%2fbob", "alice\x00", "..", ".", "alice bob"} {
		if _, err := g.objectKey(db.WithUserID(ctx, badUID), KindCovers, "book.jpg"); err == nil {
			t.Fatalf("expected objectKey to reject traversal/invalid uid %q", badUID)
		}
	}

	// Nil client fails closed without panicking.
	if err := g.Put(ctx, KindCovers, "a.jpg", []byte("x"), "image/jpeg"); err == nil {
		t.Fatal("expected Put error on uninitialized GCSStore")
	}
	if _, _, err := g.Get(ctx, KindCovers, "a.jpg"); err == nil {
		t.Fatal("expected Get error on uninitialized GCSStore")
	}
	if _, err := g.Stat(ctx, KindCovers, "a.jpg"); err == nil {
		t.Fatal("expected Stat error on uninitialized GCSStore")
	}
	if _, _, err := g.OpenReader(ctx, KindCovers, "a.jpg"); err == nil {
		t.Fatal("expected OpenReader error on uninitialized GCSStore")
	}
	if g.Exists(ctx, KindCovers, "a.jpg") {
		t.Fatal("expected Exists=false on uninitialized GCSStore")
	}
	if err := g.Delete(ctx, KindCovers, "a.jpg"); err == nil {
		t.Fatal("expected Delete error on uninitialized GCSStore")
	}
	if err := g.Close(); err != nil {
		t.Fatalf("expected nil Close error on uninitialized GCSStore, got %v", err)
	}
}

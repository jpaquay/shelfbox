package blob

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestBlobHardenR66_LocalOpenReaderSmallFileDoesNotReadPastEOF(t *testing.T) {
	dir := t.TempDir()
	ls := NewLocalStore(dir)
	ctx := context.Background()

	initial := []byte("small-payload-r66")
	if err := ls.Put(ctx, KindCovers, "small-r66.txt", initial, "text/plain"); err != nil {
		t.Fatalf("Put: %v", err)
	}

	rc, meta, err := ls.OpenReader(ctx, KindCovers, "small-r66.txt")
	if err != nil {
		t.Fatalf("OpenReader: %v", err)
	}
	defer rc.Close()

	if meta.Size != int64(len(initial)) {
		t.Fatalf("meta.Size = %d, want %d", meta.Size, len(initial))
	}

	// Simulate concurrent append to the same inode after OpenReader sniffed EOF.
	fullPath := filepath.Join(dir, KindCovers, "small-r66.txt")
	f, err := os.OpenFile(fullPath, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatalf("OpenFile append: %v", err)
	}
	if _, err := f.Write([]byte("-appended-after-open")); err != nil {
		_ = f.Close()
		t.Fatalf("append write: %v", err)
	}
	_ = f.Close()

	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, initial) {
		t.Fatalf("OpenReader read past EOF after concurrent append: got %q, want %q", got, initial)
	}
}

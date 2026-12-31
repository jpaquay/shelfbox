package blob

import (
	"context"
	"strings"
	"sync"
	"testing"
)

func TestBlobEdgesR16_ValidationAndStore(t *testing.T) {
	tmpDir := t.TempDir()
	store := NewLocalStore(tmpDir)
	ctx := context.Background()

	// Test invalid kind
	err := store.Put(ctx, "invalid-kind", "test.jpg", []byte("data"), "image/jpeg")
	if err == nil {
		t.Errorf("expected error for invalid blob kind")
	}

	// Test invalid filename (control characters, traversal)
	err = store.Put(ctx, KindCovers, "../escape.jpg", []byte("data"), "image/jpeg")
	if err == nil {
		t.Errorf("expected error for directory traversal filename")
	}

	err = store.Put(ctx, KindCovers, "bad\x00name.jpg", []byte("data"), "image/jpeg")
	if err == nil {
		t.Errorf("expected error for null byte filename")
	}

	// Test valid put and get / exists (size must be >= 60 bytes for Exists to return true)
	validName := strings.Repeat("c", 10) + ".jpg"
	data := []byte(strings.Repeat("fake-image-bytes-padding-", 5)) // > 60 bytes
	err = store.Put(ctx, KindCovers, validName, data, "image/jpeg")
	if err != nil {
		t.Fatalf("unexpected Put error: %v", err)
	}

	if !store.Exists(ctx, KindCovers, validName) {
		t.Errorf("expected blob to exist")
	}

	retrieved, ctype, err := store.Get(ctx, KindCovers, validName)
	if err != nil {
		t.Fatalf("unexpected Get error: %v", err)
	}
	if string(retrieved) != string(data) {
		t.Errorf("retrieved data mismatch")
	}
	_ = ctype

	// Test delete
	err = store.Delete(ctx, KindCovers, validName)
	if err != nil {
		t.Fatalf("unexpected Delete error: %v", err)
	}

	if store.Exists(ctx, KindCovers, validName) {
		t.Errorf("expected blob to be deleted")
	}
}

func TestBlobEdgesR16_ConcurrentRaceStress(t *testing.T) {
	tmpDir := t.TempDir()
	store := NewLocalStore(tmpDir)
	ctx := context.Background()

	const workers = 8
	const iters = 20
	var wg sync.WaitGroup

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			baseName := strings.Repeat(string(rune('a'+workerID%26)), 12) + ".jpg"
			largeData := []byte(strings.Repeat("concurrent-data-padding-", 5))
			for i := 0; i < iters; i++ {
				_ = store.Put(ctx, KindSharedCovers, baseName, largeData, "image/jpeg")
				_ = store.Exists(ctx, KindSharedCovers, baseName)
				_, _, _ = store.Get(ctx, KindSharedCovers, baseName)
				_ = store.Delete(ctx, KindSharedCovers, baseName)
			}
		}(w)
	}
	wg.Wait()
}

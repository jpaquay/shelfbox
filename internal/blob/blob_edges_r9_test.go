package blob

import (
	"bytes"
	"context"
	"sync"
	"testing"
)

func TestBlobEdgesR9ValidationAndEdgeCases(t *testing.T) {
	ctx := context.Background()
	st := NewLocalStore(t.TempDir())
	defer st.Close()

	payload := bytes.Repeat([]byte("B"), 64)

	// Control character check
	err := st.Put(ctx, KindCovers, "bad\nname.jpg", payload, "image/jpeg")
	if err == nil {
		t.Fatal("expected error for filename with newline control character")
	}

	// Null byte check
	err = st.Put(ctx, KindCovers, "bad\x00name.jpg", payload, "image/jpeg")
	if err == nil {
		t.Fatal("expected error for filename with null byte")
	}

	// Non-existent check
	if st.Exists(ctx, KindCovers, "nonexistent.jpg") {
		t.Fatal("expected false for nonexistent blob")
	}
}

func TestBlobEdgesR9ConcurrentRace(t *testing.T) {
	ctx := context.Background()
	st := NewLocalStore(t.TempDir())
	defer st.Close()

	const workers = 6
	const iters = 15
	var wg sync.WaitGroup
	payload := bytes.Repeat([]byte("C"), 32)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			filename := string([]byte{'f', byte('0' + workerID), '.', 'j', 'p', 'g'})
			for i := 0; i < iters; i++ {
				_ = st.Put(ctx, KindCovers, filename, payload, "image/jpeg")
				_ = st.Exists(ctx, KindCovers, filename)
				_, _, _ = st.Get(ctx, KindCovers, filename)
				_ = st.Delete(ctx, KindCovers, filename)
			}
		}(w)
	}
	wg.Wait()
}

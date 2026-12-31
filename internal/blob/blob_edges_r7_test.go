package blob

import (
	"bytes"
	"context"
	"io"
	"strings"
	"sync"
	"testing"
)

func TestBlobEdgesR7_ConcurrentMixedOperationsAndContextCancellation(t *testing.T) {
	rootDir := t.TempDir()
	st := NewLocalStore(rootDir)
	defer st.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	payload := bytes.Repeat([]byte("X"), 1024)

	var wg sync.WaitGroup
	// Concurrent Put, Get, Stat, Exists, Delete, OpenReader
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			filename := strings.Repeat("f", 5) + ".bin"
			_ = st.Put(ctx, KindCovers, filename, payload, "image/jpeg")
			_, _, _ = st.Get(ctx, KindCovers, filename)
			_ = st.Exists(ctx, KindCovers, filename)
			_, _ = st.Stat(ctx, KindCovers, filename)
			rc, _, err := st.OpenReader(ctx, KindCovers, filename)
			if err == nil {
				_, _ = io.ReadAll(rc)
				_ = rc.Close()
			}
			if idx%3 == 0 {
				_ = st.Delete(ctx, KindCovers, filename)
			}
		}(i)
	}
	wg.Wait()
}

func TestBlobEdgesR7_ContextCancellationEdge(t *testing.T) {
	rootDir := t.TempDir()
	st := NewLocalStore(rootDir)
	defer st.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // pre-canceled context

	payload := []byte("test")
	err := st.Put(ctx, KindCovers, "cancel.jpg", payload, "image/jpeg")
	if err == nil {
		t.Fatal("expected error due to canceled context")
	}
}

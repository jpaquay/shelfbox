package blob

import (
	"context"
	"strings"
	"sync"
	"testing"
)

func TestBlobEdgesR25_UninitializedAndEdgeBounds(t *testing.T) {
	var nilStore *LocalStore
	ctx := context.Background()

	if err := nilStore.Put(ctx, KindCovers, "test.jpg", []byte("data"), "image/jpeg"); err == nil {
		t.Error("expected error on uninitialized store Put")
	}
	if _, _, err := nilStore.Get(ctx, KindCovers, "test.jpg"); err == nil {
		t.Error("expected error on uninitialized store Get")
	}
	if nilStore.Exists(ctx, KindCovers, "test.jpg") {
		t.Error("expected false on uninitialized store Exists")
	}
	if err := nilStore.Delete(ctx, KindCovers, "test.jpg"); err == nil {
		t.Error("expected error on uninitialized store Delete")
	}
	if _, err := nilStore.Stat(ctx, KindCovers, "test.jpg"); err == nil {
		t.Error("expected error on uninitialized store Stat")
	}
	if _, _, err := nilStore.OpenReader(ctx, KindCovers, "test.jpg"); err == nil {
		t.Error("expected error on uninitialized store OpenReader")
	}
	if err := nilStore.Close(); err != nil {
		t.Errorf("expected nil error on nil store Close, got %v", err)
	}
}

func TestBlobEdgesR25_ConcurrentRaceStress(t *testing.T) {
	store := NewLocalStore(t.TempDir())
	ctx := context.Background()
	const workers = 12
	const loops = 30
	var wg sync.WaitGroup

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			name := strings.Repeat("b", 10) + ".jpg"
			data := []byte(strings.Repeat("edge-data-", 10))
			for j := 0; j < loops; j++ {
				_ = store.Put(ctx, KindCovers, name, data, "image/jpeg")
				_ = store.Exists(ctx, KindCovers, name)
				_, _, _ = store.Get(ctx, KindCovers, name)
				_, _ = store.Stat(ctx, KindCovers, name)
				if rc, _, err := store.OpenReader(ctx, KindCovers, name); err == nil {
					_ = rc.Close()
				}
				_ = store.Delete(ctx, KindCovers, name)
			}
		}(i)
	}
	wg.Wait()
}

package blob

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
)

func BenchmarkValidateKindAndBase(b *testing.B) {
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_, _, _ = validateKindAndBase(KindCovers, "cover-photo-12345.jpg")
			_, _, _ = validateKindAndBase("invalid-kind", "cover.jpg")
			_, _, _ = validateKindAndBase(KindSharedCovers, "../../traversal.jpg")
		}
	})
}

func BenchmarkLocalStorePutGet(b *testing.B) {
	ctx := context.Background()
	st := NewLocalStore(b.TempDir())
	defer st.Close()

	payload := bytes.Repeat([]byte("B"), 256)
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			filename := fmt.Sprintf("bench-%d.jpg", i)
			i++
			_ = st.Put(ctx, KindCovers, filename, payload, "image/jpeg")
			_, _, _ = st.Get(ctx, KindCovers, filename)
			_ = st.Exists(ctx, KindCovers, filename)
		}
	})
}

func TestBlobErrorPathsAndRace(t *testing.T) {
	ctx := context.Background()
	st := NewLocalStore(t.TempDir())
	defer st.Close()

	const goroutines = 16
	const iterations = 50

	var wg sync.WaitGroup
	errCh := make(chan error, goroutines*iterations)

	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			// Exists requires size >= 60 bytes
			payload := bytes.Repeat([]byte(fmt.Sprintf("payload-%d", id)), 8)
			filename := fmt.Sprintf("file-%d.bin", id)

			for n := 0; n < iterations; n++ {
				if _, _, err := validateKindAndBase("bad-kind", filename); err == nil {
					errCh <- errors.New("expected error for invalid kind")
				}
				if _, _, err := validateKindAndBase(KindCovers, "has/slash.jpg"); err == nil {
					errCh <- errors.New("expected error for filename with slash")
				}
				if _, _, err := validateKindAndBase(KindCovers, ""); err == nil {
					errCh <- errors.New("expected error for empty filename")
				}

				cctx, cancel := context.WithCancel(ctx)
				cancel()
				if err := st.Put(cctx, KindCovers, filename, payload, "image/jpeg"); err == nil {
					errCh <- errors.New("expected error for canceled Put context")
				}
				if _, _, err := st.Get(cctx, KindCovers, filename); err == nil {
					errCh <- errors.New("expected error for canceled Get context")
				}
				if _, err := st.Stat(cctx, KindCovers, filename); err == nil {
					errCh <- errors.New("expected error for canceled Stat context")
				}
				if err := st.Delete(cctx, KindCovers, filename); err == nil {
					errCh <- errors.New("expected error for canceled Delete context")
				}

				if err := st.Put(ctx, KindCovers, filename, payload, "image/jpeg"); err != nil {
					errCh <- fmt.Errorf("Put: %w", err)
				}
				if !st.Exists(ctx, KindCovers, filename) {
					errCh <- errors.New("expected Exists = true")
				}
				if _, _, err := st.Get(ctx, KindCovers, filename); err != nil {
					errCh <- fmt.Errorf("Get: %w", err)
				}
				if _, err := st.Stat(ctx, KindCovers, filename); err != nil {
					errCh <- fmt.Errorf("Stat: %w", err)
				}
				if _, _, err := st.OpenReader(ctx, KindCovers, filename); err != nil {
					errCh <- fmt.Errorf("OpenReader: %w", err)
				}
				if err := st.Delete(ctx, KindCovers, filename); err != nil {
					errCh <- fmt.Errorf("Delete: %w", err)
				}
			}
		}(i)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}

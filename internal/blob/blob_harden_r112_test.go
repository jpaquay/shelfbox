package blob

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
)

func TestBlobR112_CleanKindValidation(t *testing.T) {
	t.Parallel()

	if _, err := CleanKind(KindCovers); err != nil {
		t.Fatalf("CleanKind(KindCovers): %v", err)
	}
	if _, err := CleanKind("invalid-kind"); err == nil {
		t.Fatal("expected error for invalid blob kind")
	}
}

func TestBlobR112_LocalStoreConcurrentRaceStress(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	ls := NewLocalStore(dir)
	defer ls.Close()

	ctx := context.Background()
	payload := []byte(strings.Repeat("r112-blob-payload-", 10))

	var wg sync.WaitGroup
	errCh := make(chan error, 16)

	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				filename := fmt.Sprintf("img-%d-%d.jpg", id, i%5)
				if err := ls.Put(ctx, KindCovers, filename, payload, "image/jpeg"); err != nil {
					errCh <- fmt.Errorf("Put: %v", err)
					return
				}

				if !ls.Exists(ctx, KindCovers, filename) {
					errCh <- fmt.Errorf("Exists false for %s", filename)
					return
				}

				if meta, err := ls.Stat(ctx, KindCovers, filename); err != nil {
					errCh <- fmt.Errorf("Stat: %v", err)
					return
				} else if meta.Size != int64(len(payload)) {
					errCh <- fmt.Errorf("Stat size mismatch: got %d, want %d", meta.Size, len(payload))
					return
				}

				if rc, _, err := ls.OpenReader(ctx, KindCovers, filename); err != nil {
					errCh <- fmt.Errorf("OpenReader: %v", err)
					return
				} else {
					data, rErr := io.ReadAll(rc)
					_ = rc.Close()
					if rErr != nil || !bytes.Equal(data, payload) {
						errCh <- fmt.Errorf("ReadAll mismatch: %v", rErr)
						return
					}
				}

				if i%3 == 0 {
					if err := ls.Delete(ctx, KindCovers, filename); err != nil {
						errCh <- fmt.Errorf("Delete: %v", err)
						return
					}
				}
			}
		}(g)
	}

	wg.Wait()
	close(errCh)

	for err := range errCh {
		if err != nil {
			t.Fatal(err)
		}
	}
}

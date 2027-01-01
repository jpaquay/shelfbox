package blob

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestBlobEdgesR39_ConcurrentLocalStoreStress(t *testing.T) {
	dir := t.TempDir()
	ls := NewLocalStore(dir)
	ctx := context.Background()

	const workers = 16
	const iterations = 25
	var wg sync.WaitGroup
	errCh := make(chan string, workers*2)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(wid int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				blobName := fmt.Sprintf("blob-r39-w%d-i%d.bin", wid, i)
				content := []byte(strings.Repeat(fmt.Sprintf("content-r39-data-%d-%d-", wid, i), 5))

				if err := ls.Put(ctx, KindCovers, blobName, content, "application/octet-stream"); err != nil {
					errCh <- "Put error: " + err.Error()
					return
				}

				if !ls.Exists(ctx, KindCovers, blobName) {
					errCh <- "Exists error"
					return
				}

				if _, err := ls.Stat(ctx, KindCovers, blobName); err != nil {
					errCh <- "Stat error: " + err.Error()
					return
				}

				data, _, err := ls.Get(ctx, KindCovers, blobName)
				if err != nil || string(data) != string(content) {
					errCh <- "Get error or content mismatch"
					return
				}

				if i%3 == 0 {
					if err := ls.Delete(ctx, KindCovers, blobName); err != nil {
						errCh <- "Delete error: " + err.Error()
						return
					}
				}
			}
		}(w)
	}

	wg.Wait()
	close(errCh)
	for errMsg := range errCh {
		t.Fatalf("concurrent blob race test error: %s", errMsg)
	}
}

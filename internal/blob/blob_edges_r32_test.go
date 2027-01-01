package blob

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestLocalStoreEdgesR32_ConcurrentWriteAndStat(t *testing.T) {
	ls := NewLocalStore(t.TempDir())
	ctx := context.Background()

	payload := []byte(strings.Repeat("blob-r32-data-", 20))
	var wg sync.WaitGroup
	for i := 0; i < 25; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			filename := fmt.Sprintf("cover-r32-%d.jpg", id)
			_ = ls.Put(ctx, KindCovers, filename, payload, "image/jpeg")
			_ = ls.Exists(ctx, KindCovers, filename)
			if _, _, err := ls.Get(ctx, KindCovers, filename); err == nil {
				// success
			}
			_ = ls.Delete(ctx, KindCovers, filename)
		}(i)
	}
	wg.Wait()
}

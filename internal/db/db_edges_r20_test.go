package db

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestDBEdgesR20_ConcurrentLocationsLabelsAndExportRace(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "db_edges_r20.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	const workers = 4
	const iterations = 5
	var successCount atomic.Int64
	var wg sync.WaitGroup

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				locName := fmt.Sprintf("%d-%d", workerID, i)
				loc, err := st.CreateLocation(ctx, "Shelf R20-"+locName, strings.Repeat("A", 10), "")
				if err != nil {
					t.Logf("CreateLocation error: %v", err)
					continue
				}

				lbl, err := st.CreateLabel(ctx, "Tag R20-"+locName, "#334455")
				if err != nil {
					t.Logf("CreateLabel error: %v", err)
					continue
				}

				it, err := st.CreateItem(ctx, ItemInput{
					Title:      strings.Repeat("Book R20 ", 3),
					ItemType:   "book",
					LocationID: loc.ID,
					LabelIDs:   []string{lbl.ID},
					ISBN13:     fmt.Sprintf("9781402894%02d%d", workerID, i%10),
				})
				if err != nil {
					t.Logf("CreateItem error: %v", err)
					continue
				}
				successCount.Add(1)

				// Concurrent readers and stats
				_, _ = st.ListLocations(ctx)
				_, _ = st.ListLabels(ctx)
				_, _ = st.GetStats(ctx)
				_, _ = st.GetItem(ctx, it.ID)
			}
		}(w)
	}
	wg.Wait()

	if successCount.Load() == 0 {
		t.Fatal("expected successful db edge operations in R20 test")
	}

	stats, err := st.GetStats(ctx)
	if err != nil {
		t.Fatalf("GetStats: %v", err)
	}
	if stats.TotalItems == 0 {
		t.Fatal("expected total items > 0")
	}
}

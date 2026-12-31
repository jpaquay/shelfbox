package db

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

func TestDBEdgesR10_ConcurrentBatchAndImportRace(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "db_edges_r10.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	loc, err := st.CreateLocation(ctx, "R10 Shelf", "", "")
	if err != nil {
		t.Fatalf("CreateLocation: %v", err)
	}
	lbl, err := st.CreateLabel(ctx, "R10 Tag", "#00aaee")
	if err != nil {
		t.Fatalf("CreateLabel: %v", err)
	}

	const workers = 8
	const itemsPerWorker = 15
	var successCount atomic.Int64
	var wg sync.WaitGroup

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for i := 0; i < itemsPerWorker; i++ {
				isbn := fmt.Sprintf("9783161484%02d%d", workerID, i%10)
				it, err := st.CreateItem(ctx, ItemInput{
					Title:      fmt.Sprintf("Item W%d-%d", workerID, i),
					SeriesName: "Series R10",
					ItemType:   "book",
					LocationID: loc.ID,
					LabelIDs:   []string{lbl.ID},
					ISBN13:     isbn,
				})
				if err != nil {
					continue
				}
				successCount.Add(1)

				// Concurrent reads, searches, stats, and updates
				_, _, _ = st.ListItems(ctx, ItemFilter{Query: "Item", Limit: 10})
				_, _ = st.GetStats(ctx)
				_, _ = st.GetItem(ctx, it.ID)

				if i%3 == 0 {
					_, _ = st.LoanItem(ctx, it.ID, "Patron R10", "2028-01-01")
				} else if i%3 == 1 {
					_, _ = st.ReturnItem(ctx, it.ID)
				}
			}
		}(w)
	}
	wg.Wait()

	if successCount.Load() == 0 {
		t.Fatal("expected items successfully created in R10 race test")
	}

	stats, err := st.GetStats(ctx)
	if err != nil {
		t.Fatalf("GetStats: %v", err)
	}
	if stats.TotalItems == 0 {
		t.Fatal("expected non-zero total items")
	}
}

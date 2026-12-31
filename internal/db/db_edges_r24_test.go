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

func TestDBEdgesR24_ConcurrentMutationsAndSearchRace(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "db_edges_r24.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	loc, err := st.CreateLocation(ctx, "Shelf R24", strings.Repeat("Desc ", 10), "")
	if err != nil {
		t.Fatalf("CreateLocation: %v", err)
	}
	lbl, err := st.CreateLabel(ctx, "Tag R24", "#123456")
	if err != nil {
		t.Fatalf("CreateLabel: %v", err)
	}

	const workers = 6
	const iterations = 10
	var successCount atomic.Int64
	var wg sync.WaitGroup

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				title := fmt.Sprintf("Book R24 W%d I%d %s", workerID, i, strings.Repeat("Word ", 5))
				isbn := fmt.Sprintf("9780132350%02d%d", workerID, i%10)
				it, err := st.CreateItem(ctx, ItemInput{
					Title:      title,
					Subtitle:   strings.Repeat("Sub ", 4),
					ItemType:   "book",
					LocationID: loc.ID,
					LabelIDs:   []string{lbl.ID},
					ISBN13:     isbn,
				})
				if err != nil {
					continue
				}
				successCount.Add(1)

				// Exercise search, listing, and updates concurrently
				_, _, _ = st.ListItems(ctx, ItemFilter{Query: "R24", Limit: 5})
				_, _ = st.GetItem(ctx, it.ID)
				_, _ = st.ListLocations(ctx)
				_, _ = st.ListLabels(ctx)
				_, _ = st.GetStats(ctx)
			}
		}(w)
	}
	wg.Wait()

	if successCount.Load() == 0 {
		t.Fatal("expected items created successfully in R24 race test")
	}

	stats, err := st.GetStats(ctx)
	if err != nil {
		t.Fatalf("GetStats: %v", err)
	}
	if stats.TotalItems == 0 {
		t.Fatal("expected total items > 0")
	}
}

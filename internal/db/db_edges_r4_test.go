package db

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

func openEdgesR4SQLite(t testing.TB) *SQLiteStore {
	t.Helper()
	st, err := Open(context.Background(), filepath.Join(t.TempDir(), "r4_edges.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestDBEdgesR4ItemsAndSearch(t *testing.T) {
	ctx := context.Background()
	st := openEdgesR4SQLite(t)

	for i := 0; i < 20; i++ {
		_, err := st.CreateItem(ctx, ItemInput{
			Title:      fmt.Sprintf("Book Volume %d", i+1),
			ItemType:   "book",
			SeriesName: "Series R4",
			Publisher:  "Publisher R4",
			Authors:    "Author R4",
			ISBN13:     fmt.Sprintf("97803064061%d%d", i%10, (i+1)%10),
		})
		if err != nil {
			t.Fatalf("CreateItem %d: %v", i, err)
		}
	}

	items, total, err := st.ListItems(ctx, ItemFilter{Query: "Volume", Limit: 10, Offset: 0})
	if err != nil || total != 20 || len(items) != 10 {
		t.Fatalf("ListItems paginated: len=%d total=%d err=%v", len(items), total, err)
	}

	stats, err := st.GetStats(ctx)
	if err != nil || stats.TotalItems != 20 {
		t.Fatalf("GetStats: total=%d err=%v", stats.TotalItems, err)
	}
}

func TestDBEdgesR4ConcurrentOperationsRace(t *testing.T) {
	ctx := context.Background()
	st := openEdgesR4SQLite(t)

	loc, err := st.CreateLocation(ctx, "Shelf R4", "", "")
	if err != nil {
		t.Fatalf("CreateLocation: %v", err)
	}
	lbl, err := st.CreateLabel(ctx, "Tag R4", "#112233")
	if err != nil {
		t.Fatalf("CreateLabel: %v", err)
	}

	const workers = 6
	const ops = 10
	var count atomic.Int64
	var wg sync.WaitGroup

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < ops; i++ {
				it, err := st.CreateItem(ctx, ItemInput{
					Title:      fmt.Sprintf("Concurrent Item W%d-%d", worker, i),
					LocationID: loc.ID,
					LabelIDs:   []string{lbl.ID},
					ItemType:   "comic",
				})
				if err != nil {
					return
				}
				count.Add(1)
				_, _, _ = st.ListItems(ctx, ItemFilter{Query: "Concurrent", Limit: 20})
				_, _ = st.ListLocations(ctx)
				_, _ = st.ListLabels(ctx)
				_, _ = st.GetStats(ctx)
				if i%2 == 0 {
					_, _ = st.LoanItem(ctx, it.ID, "Reader", "2027-12-31")
					_, _ = st.ReturnItem(ctx, it.ID)
				}
			}
		}(w)
	}
	wg.Wait()
	if count.Load() == 0 {
		t.Fatal("expected items created concurrently")
	}
}

func BenchmarkDBEdgesR4SearchAndList(b *testing.B) {
	ctx := context.Background()
	st := openEdgesR4SQLite(b)
	for i := 0; i < 50; i++ {
		_, _ = st.CreateItem(ctx, ItemInput{
			Title:      fmt.Sprintf("Bench Item %d", i),
			SeriesName: "Benchmark Series",
			ItemType:   "book",
		})
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _, _ = st.ListItems(ctx, ItemFilter{Query: "Bench", Limit: 50})
	}
}

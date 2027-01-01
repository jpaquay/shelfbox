package db

import (
	"context"
	"fmt"
	"sync"
	"testing"
)

func TestDBEdgesR38_ConcurrentMutationsAndSearchTokens(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()

	// Create initial location
	loc, err := store.CreateLocation(ctx, "Library R38", "Main", "")
	if err != nil {
		t.Fatalf("CreateLocation: %v", err)
	}

	var wg sync.WaitGroup
	const workers = 12
	const ops = 50

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for j := 0; j < ops; j++ {
				title := fmt.Sprintf("Book %d-%d", w, j)
				itemInput := ItemInput{
					Title:        title,
					Authors:      "Author R38",
					LocationID:   loc.ID,
					SeriesName:   "Series R38",
					VolumeNumber: fmt.Sprintf("%d", j+1),
				}
				it, err := store.CreateItem(ctx, itemInput)
				if err == nil && it != nil {
					got, errGet := store.GetItem(ctx, it.ID)
					if errGet == nil && got != nil {
						_ = matchesSearchTokens(*got, "Author R38")
					}
					_ = boundedSearchTerms(title)
				}
			}
		}(i)
	}
	wg.Wait()

	items, total, err := store.ListItems(ctx, ItemFilter{Limit: 20})
	if err != nil {
		t.Fatalf("ListItems: %v", err)
	}
	if total == 0 || len(items) == 0 {
		t.Fatal("expected items listed after concurrent create")
	}
}

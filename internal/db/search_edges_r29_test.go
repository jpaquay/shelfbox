package db

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
)

func TestSearchAndMatchesConcurrentRaceR29(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "search_r29.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	if _, err := st.CreateItem(ctx, ItemInput{Title: "Concurrency Search Book", Authors: "Author R29"}); err != nil {
		t.Fatalf("CreateItem: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 15; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, _, _ = st.ListItems(ctx, ItemFilter{Query: "Concurrency"})
			_, _, _ = st.ListItems(ctx, ItemFilter{Query: "Author R29"})
			_ = matchesSearchTokens(Item{Title: "Concurrency Search Book", Authors: "Author R29"}, "Concurrency")
			_ = boundedSearchTerms("Search query token test " + string(rune(65+idx)))
		}(i)
	}
	wg.Wait()
}

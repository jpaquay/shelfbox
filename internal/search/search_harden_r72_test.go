package search

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestSearchHardenR72_MultiHyphenSeparatorsDoNotExcludeOrCrowdTokens(t *testing.T) {
	t.Parallel()

	hyphenDoc := []string{"Sci-Fi Catalog", "ISBN 978-0-000-00000-0", "Part 1"}
	plainDoc := []string{"General Catalog", "Part 1"}

	// Pure multi-hyphen separators ("--", "---", "----") must not negate items containing '-'.
	for _, q := range []string{"--", "---", "----", "catalog -- part", "catalog --- -excluded"} {
		pos, neg := parseMatchTokens(q)
		for _, tok := range neg {
			if strings.TrimLeft(tok, "-") == "" {
				t.Fatalf("parseMatchTokens(%q) emitted pure-hyphen negative token %q (pos=%v neg=%v)", q, tok, pos, neg)
			}
		}
		if !MatchItem(hyphenDoc, q) {
			t.Fatalf("MatchItem(hyphenDoc, %q) = false, want true", q)
		}
	}

	// Trailing tokens after many "--" separators must not be crowded out of MaxQueryTokens.
	padded := strings.Repeat("-- --- ", MaxQueryTokens) + "catalog -excluded"
	pos, neg := parseMatchTokens(padded)
	if !slices.Equal(pos, []string{"catalog"}) || !slices.Equal(neg, []string{"excluded"}) {
		t.Fatalf("parseMatchTokens(padded) = (pos=%v, neg=%v), want ([catalog], [excluded])", pos, neg)
	}
	if !MatchItem(plainDoc, padded) {
		t.Fatal("expected plainDoc to match after multi-hyphen separators")
	}
	if MatchItem([]string{"catalog excluded"}, padded) {
		t.Fatal("expected trailing -excluded after multi-hyphen separators to exclude item")
	}

	// Single hyphen remains a positive literal token (R47/R54 contract) and "--term" still excludes "-term".
	if !MatchItem(hyphenDoc, "-") || MatchItem(plainDoc, "-") {
		t.Fatal("expected single '-' to remain a positive literal match token")
	}
	if MatchItem([]string{"flag -verbose"}, "--verbose") {
		t.Fatal("expected '--verbose' to exclude item containing '-verbose'")
	}
	if !MatchItem([]string{"flag verbose"}, "--verbose") {
		t.Fatal("expected '--verbose' not to exclude item without '-verbose'")
	}
}

func TestSearchHardenR72_ConcurrentMultiHyphenQueriesRace(t *testing.T) {
	t.Parallel()

	eng := NewSearchEngine()
	eng.Upsert("keep-hyphen-r72", []string{"sci-fi", "catalog", "item-1"})
	eng.Upsert("drop-flag-r72", []string{"sci-fi", "catalog", "excluded"})

	queries := []string{
		"catalog -- sci-fi -excluded",
		strings.Repeat("--- ", MaxQueryTokens) + "catalog -excluded",
		"----",
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				docID := fmt.Sprintf("dyn-r72-%d-%d", id, i%4)
				eng.Upsert(docID, []string{"sci-fi", "catalog", fmt.Sprintf("tag-%d", id)})
				q := queries[i%len(queries)]
				res := eng.Search(q)
				if !slices.IsSorted(res) {
					errCh <- fmt.Errorf("unsorted results for %q: %v", q, res)
					return
				}
				if !slices.Contains(res, "keep-hyphen-r72") {
					errCh <- fmt.Errorf("query %q unexpectedly filtered out keep-hyphen-r72: %v", q, res)
					return
				}
				if i%len(queries) != 2 && slices.Contains(res, "drop-flag-r72") {
					errCh <- fmt.Errorf("query %q failed to exclude drop-flag-r72: %v", q, res)
					return
				}
				if i%3 == 0 {
					eng.Delete(docID)
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}

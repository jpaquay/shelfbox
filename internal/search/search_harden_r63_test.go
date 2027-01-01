package search

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestSearchHardenR63_ParseMatchTokensDedupPreservesTrailingTerms(t *testing.T) {
	t.Parallel()

	// 16 duplicate positive tokens (mixed case) must not crowd out a trailing negative exclusion.
	dupPos := strings.Repeat("Dup DUP ", MaxQueryTokens/2) + "-excluded"
	pos, neg := parseMatchTokens(dupPos)
	if !slices.Equal(pos, []string{"dup"}) || !slices.Equal(neg, []string{"excluded"}) {
		t.Fatalf("parseMatchTokens(dupPos) = (pos=%v, neg=%v), want ([dup], [excluded])", pos, neg)
	}
	if MatchItem([]string{"dup item", "excluded flag"}, dupPos) {
		t.Fatal("expected trailing -excluded after duplicate positive tokens to exclude matching item")
	}
	if !MatchItem([]string{"dup item", "allowed flag"}, dupPos) {
		t.Fatal("expected item with dup and without excluded to match")
	}

	// 16 duplicate negative tokens must not crowd out a trailing positive requirement.
	dupNeg := strings.Repeat("-Skip -SKIP ", MaxQueryTokens/2) + "needle"
	pos, neg = parseMatchTokens(dupNeg)
	if !slices.Equal(pos, []string{"needle"}) || !slices.Equal(neg, []string{"skip"}) {
		t.Fatalf("parseMatchTokens(dupNeg) = (pos=%v, neg=%v), want ([needle], [skip])", pos, neg)
	}
	if MatchItem([]string{"other item"}, dupNeg) {
		t.Fatal("expected trailing positive needle to remain required after duplicate negatives")
	}
	if !MatchItem([]string{"needle item"}, dupNeg) {
		t.Fatal("expected item containing needle and not skip to match")
	}

	// Same word used as both positive and negative stays tracked separately so exclusion wins.
	pos, neg = parseMatchTokens("term TERM -term -TERM")
	if !slices.Equal(pos, []string{"term"}) || !slices.Equal(neg, []string{"term"}) {
		t.Fatalf("parseMatchTokens(conflict) = (pos=%v, neg=%v), want ([term], [term])", pos, neg)
	}
	if MatchItem([]string{"term item"}, "term -term") {
		t.Fatal("expected conflicting term -term to exclude matching item")
	}

	// Total unique tokens across pos + neg remains strictly capped at MaxQueryTokens.
	var many []string
	for i := 0; i < MaxQueryTokens+10; i++ {
		tok := fmt.Sprintf("u%d", i)
		if i%2 == 0 {
			many = append(many, tok, strings.ToUpper(tok))
		} else {
			many = append(many, "-"+tok, "-"+strings.ToUpper(tok))
		}
	}
	pos, neg = parseMatchTokens(strings.Join(many, " "))
	if total := len(pos) + len(neg); total != MaxQueryTokens {
		t.Fatalf("unique token total = %d, want %d (pos=%d neg=%d)", total, MaxQueryTokens, len(pos), len(neg))
	}
}

func TestSearchHardenR63_DuplicateHeavyQueryRace(t *testing.T) {
	t.Parallel()

	eng := NewSearchEngine()
	eng.Upsert("keep-r63", []string{"alpha", "common", "catalog"})
	eng.Upsert("drop-r63", []string{"alpha", "common", "excluded"})

	dupQuery := strings.Repeat("alpha ALPHA ", MaxQueryTokens) + "-excluded"

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 60; i++ {
				docID := fmt.Sprintf("dyn-r63-%d-%d", id, i%4)
				eng.Upsert(docID, []string{"alpha", "common", fmt.Sprintf("w%d", id)})
				res := eng.Search(dupQuery)
				if !slices.IsSorted(res) {
					errCh <- fmt.Errorf("unsorted search results: %v", res)
					return
				}
				if slices.Contains(res, "drop-r63") {
					errCh <- fmt.Errorf("duplicate query failed to exclude drop-r63: %v", res)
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

package search

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestSearchHardenR92_LeadingAndBoundaryJoiners(t *testing.T) {
	t.Parallel()

	// Leading standalone ZWNJ/ZWJ padding past MaxQueryBytes must not crowd out valid tokens.
	padded := strings.Repeat("\u200c\u200d", MaxQueryBytes) + "Catalog\u200cItem -excluded"
	if got := normalizeQuery(padded); got != "Catalog\u200cItem -excluded" {
		t.Fatalf("normalizeQuery(padded) = %q, want %q", got, "Catalog\u200cItem -excluded")
	}

	// Joiners stay intact inside words for both Tokenize and parseMatchTokens.
	for _, joiner := range []string{"\u200c", "\u200d"} {
		word := "alpha" + joiner + "beta"
		if got := Tokenize(word); !slices.Equal(got, []string{word}) {
			t.Fatalf("Tokenize(%q) = %v, want [%q]", word, got, word)
		}
		pos, neg := parseMatchTokens(word)
		if !slices.Equal(pos, []string{word}) || len(neg) != 0 {
			t.Fatalf("parseMatchTokens(%q) = (pos=%v, neg=%v), want ([%q], nil)", word, pos, neg, word)
		}
	}

	// Boundary joiners must not break positive matching, '-' exclusion, or consume MaxQueryTokens.
	cases := []struct {
		name string
		q    string
		pos  []string
		neg  []string
	}{
		{"standalone joiners", "\u200c \u200d \u200c\u200d", nil, nil},
		{"joiner before minus", "\u200c-excluded \u200d-skip", nil, []string{"excluded", "skip"}},
		{"joiner after minus", "-\u200cexcluded -\u200dskip", nil, []string{"excluded", "skip"}},
		{"joiner-only negation", "-\u200c -\u200d\u200c catalog", []string{"catalog"}, nil},
		{"wrapped positive", "\u200ccatalog\u200d", []string{"catalog"}, nil},
		{"many standalone joiners before terms", strings.Repeat("\u200c ", MaxQueryTokens) + "catalog -excluded", []string{"catalog"}, []string{"excluded"}},
	}
	for _, tc := range cases {
		pos, neg := parseMatchTokens(tc.q)
		if !slices.Equal(pos, tc.pos) || !slices.Equal(neg, tc.neg) {
			t.Errorf("%s: parseMatchTokens(%q) = (pos=%v, neg=%v), want (pos=%v, neg=%v)", tc.name, tc.q, pos, neg, tc.pos, tc.neg)
		}
	}

	if !MatchItem([]string{"catalog", "item"}, "\u200ccatalog\u200d \u200c-excluded") {
		t.Fatal("expected MatchItem to match catalog with boundary joiners")
	}
	if MatchItem([]string{"catalog", "excluded"}, "\u200ccatalog\u200d \u200c-excluded") {
		t.Fatal("expected MatchItem to exclude item with leading joiner before '-excluded'")
	}
	if MatchItem([]string{"catalog", "excluded"}, "catalog -\u200cexcluded") {
		t.Fatal("expected MatchItem to exclude item with joiner after '-'")
	}
}

func TestSearchHardenR92_ConcurrentJoinerQueriesRace(t *testing.T) {
	t.Parallel()

	eng := NewSearchEngine()
	eng.Upsert("keep-r92", []string{"alpha", "catalog", "item"})
	eng.Upsert("drop-r92", []string{"alpha", "catalog", "excluded"})

	queries := []string{
		strings.Repeat("\u200c\u200d", MaxQueryBytes+4) + "alpha \u200c-excluded",
		"\u200calpha\u200d \u200c \u200d -\u200cexcluded",
		strings.Repeat("\u200c ", MaxQueryTokens) + "catalog -excluded",
		"\u200c \u200d",
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				docID := fmt.Sprintf("dyn-r92-%d-%d", id, i%4)
				eng.Upsert(docID, []string{"alpha", "catalog", fmt.Sprintf("tag-%d", id)})
				q := queries[i%len(queries)]
				res := eng.Search(q)
				if !slices.IsSorted(res) {
					errCh <- fmt.Errorf("unsorted results for %q: %v", q, res)
					return
				}
				if !slices.Contains(res, "keep-r92") {
					errCh <- fmt.Errorf("query %q dropped keep-r92: %v", q, res)
					return
				}
				if i%len(queries) != 3 && slices.Contains(res, "drop-r92") {
					errCh <- fmt.Errorf("query %q failed to exclude drop-r92: %v", q, res)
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

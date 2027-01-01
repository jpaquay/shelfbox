package search

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestSearchHardenR82_BidiAndWordJoinerSeparators(t *testing.T) {
	t.Parallel()

	// Leading runs of bidi controls and word joiner past MaxQueryBytes must not crowd out valid tokens.
	padded := strings.Repeat("\u202e\u200e\u2066\u2060", MaxQueryBytes) + "Catalog\u200fNeedle\u2069-excluded"
	if got := normalizeQuery(padded); got != "Catalog Needle -excluded" {
		t.Fatalf("normalizeQuery(padded) = %q, want %q", got, "Catalog Needle -excluded")
	}

	gotToks := Tokenize(padded)
	wantToks := []string{"catalog", "needle", "excluded"}
	if !slices.Equal(gotToks, wantToks) {
		t.Fatalf("Tokenize(padded) = %v, want %v", gotToks, wantToks)
	}

	if !MatchItem([]string{"catalog item", "needle"}, padded) {
		t.Fatal("expected MatchItem to match across bidi and word-joiner separators")
	}
	if MatchItem([]string{"catalog item", "needle", "excluded flag"}, padded) {
		t.Fatal("expected trailing -excluded after bidi isolate to exclude matching item")
	}

	// Each bidi/format mark must normalize away cleanly so positive tokens and '-' exclusions work.
	marks := []string{
		"\u061c", // ALM
		"\u200e", // LRM
		"\u200f", // RLM
		"\u202a", // LRE
		"\u202b", // RLE
		"\u202c", // PDF
		"\u202d", // LRO
		"\u202e", // RLO
		"\u2060", // WJ
		"\u2066", // LRI
		"\u2067", // RLI
		"\u2068", // FSI
		"\u2069", // PDI
	}
	for _, m := range marks {
		if !MatchItem([]string{"catalog item"}, m+"catalog"+m) {
			t.Fatalf("expected MatchItem to match positive token wrapped in %q", m)
		}
		if !MatchItem([]string{"catalog item"}, "catalog "+m+"-excluded") {
			t.Fatalf("expected MatchItem to keep non-excluded item with %q before '-excluded'", m)
		}
		if MatchItem([]string{"catalog excluded"}, "catalog "+m+"-excluded") {
			t.Fatalf("expected MatchItem to honor exclusion with %q before '-excluded'", m)
		}
		if got := Tokenize("alpha" + m + "beta"); !slices.Equal(got, []string{"alpha", "beta"}) {
			t.Fatalf("Tokenize(alpha+%q+beta) = %v, want [alpha beta]", m, got)
		}
	}

	// ZWNJ (U+200C) and ZWJ (U+200D) stay intact inside words rather than splitting them.
	for _, joiner := range []string{"\u200c", "\u200d"} {
		word := "alpha" + joiner + "beta"
		if got := Tokenize(word); !slices.Equal(got, []string{word}) {
			t.Fatalf("Tokenize(%q) = %v, want [%q]", word, got, word)
		}
	}

	// Bidi/format-only query normalizes to empty.
	allMarks := strings.Join(marks, "")
	if got := normalizeQuery(allMarks); got != "" {
		t.Fatalf("normalizeQuery(allMarks) = %q, want empty", got)
	}
	if got := Tokenize(allMarks); len(got) != 0 {
		t.Fatalf("Tokenize(allMarks) = %v, want empty", got)
	}
}

func TestSearchHardenR82_ConcurrentBidiFormatQueriesRace(t *testing.T) {
	t.Parallel()

	eng := NewSearchEngine()
	eng.Upsert("keep-r82", []string{"alpha", "catalog", "item"})
	eng.Upsert("drop-r82", []string{"alpha", "catalog", "excluded"})

	queries := []string{
		"\u202ealpha\u200ecatalog\u2066-excluded\u2069",
		strings.Repeat("\u2060", MaxQueryBytes+8) + "alpha\u061c-excluded",
		"\u202a\u202b\u202c\u202d\u202e\u2066\u2067\u2068\u2069",
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				docID := fmt.Sprintf("dyn-r82-%d-%d", id, i%4)
				eng.Upsert(docID, []string{"alpha", "catalog", fmt.Sprintf("tag-%d", id)})
				q := queries[i%len(queries)]
				res := eng.Search(q)
				if !slices.IsSorted(res) {
					errCh <- fmt.Errorf("unsorted results for %q: %v", q, res)
					return
				}
				if !slices.Contains(res, "keep-r82") {
					errCh <- fmt.Errorf("query %q dropped keep-r82: %v", q, res)
					return
				}
				if i%len(queries) != 2 && slices.Contains(res, "drop-r82") {
					errCh <- fmt.Errorf("query %q failed to exclude drop-r82: %v", q, res)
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

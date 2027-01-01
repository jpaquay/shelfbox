package search

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestSearchHardenR87_AllFormatCharsExceptZWNJAndZWJAreSeparators(t *testing.T) {
	t.Parallel()

	// Format (Cf) runes not covered by R77/R82 manual switch cases.
	formatMarks := []struct {
		label string
		s     string
	}{
		{"soft-hyphen", "\u00ad"},
		{"mongolian-vowel-sep", "\u180e"},
		{"func-app", "\u2061"},
		{"invisible-times", "\u2062"},
		{"invisible-sep", "\u2063"},
		{"invisible-plus", "\u2064"},
		{"inhibit-sym-swap", "\u206a"},
		{"national-digit-shapes", "\u206e"},
		{"interlinear-anchor", "\ufff9"},
		{"interlinear-term", "\ufffb"},
		{"tag-lang", "\U000e0001"},
		{"tag-A", "\U000e0041"},
		{"tag-cancel", "\U000e007f"},
	}

	for _, tc := range formatMarks {
		padded := strings.Repeat(tc.s, MaxQueryBytes+4) + "Catalog" + tc.s + "Needle" + tc.s + "-excluded"
		if got := normalizeQuery(padded); got != "Catalog Needle -excluded" {
			t.Errorf("%s: normalizeQuery(padded) = %q, want %q", tc.label, got, "Catalog Needle -excluded")
		}
		if got := Tokenize("alpha" + tc.s + "beta"); !slices.Equal(got, []string{"alpha", "beta"}) {
			t.Errorf("%s: Tokenize(embedded) = %v, want [alpha beta]", tc.label, got)
		}
		if !MatchItem([]string{"catalog item", "needle"}, padded) {
			t.Errorf("%s: expected MatchItem to match positive tokens", tc.label)
		}
		if MatchItem([]string{"catalog item", "needle", "excluded flag"}, padded) {
			t.Errorf("%s: expected MatchItem to exclude matching item", tc.label)
		}
		if !MatchItem([]string{"catalog item"}, "catalog "+tc.s+"-excluded") {
			t.Errorf("%s: expected non-excluded item to remain matched", tc.label)
		}
		if MatchItem([]string{"catalog excluded"}, "catalog "+tc.s+"-excluded") {
			t.Errorf("%s: expected exclusion with leading format mark to hold", tc.label)
		}
	}

	// ZWNJ (U+200C) and ZWJ (U+200D) stay intact inside words.
	for _, joiner := range []string{"\u200c", "\u200d"} {
		word := "alpha" + joiner + "beta"
		if got := Tokenize(word); !slices.Equal(got, []string{word}) {
			t.Fatalf("Tokenize(%q) = %v, want [%q]", word, got, word)
		}
	}

	// Format-only query normalizes to empty.
	var sb strings.Builder
	for _, tc := range formatMarks {
		sb.WriteString(tc.s)
	}
	if got := normalizeQuery(sb.String()); got != "" {
		t.Fatalf("normalizeQuery(format-only) = %q, want empty", got)
	}
	if got := Tokenize(sb.String()); len(got) != 0 {
		t.Fatalf("Tokenize(format-only) = %v, want empty", got)
	}
}

func TestSearchHardenR87_ConcurrentFormatCharQueriesRace(t *testing.T) {
	t.Parallel()

	eng := NewSearchEngine()
	eng.Upsert("keep-r87", []string{"alpha", "catalog", "item"})
	eng.Upsert("drop-r87", []string{"alpha", "catalog", "excluded"})

	queries := []string{
		strings.Repeat("\u00ad", MaxQueryBytes+8) + "alpha\u180ecatalog\u2062-excluded",
		"\U000e0041alpha\ufff9catalog\U000e007f-excluded",
		"\u00ad\u180e\u2061\u206a\ufff9\U000e0001",
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				docID := fmt.Sprintf("dyn-r87-%d-%d", id, i%4)
				eng.Upsert(docID, []string{"alpha", "catalog", fmt.Sprintf("tag-%d", id)})
				q := queries[i%len(queries)]
				res := eng.Search(q)
				if !slices.IsSorted(res) {
					errCh <- fmt.Errorf("unsorted results for %q: %v", q, res)
					return
				}
				if !slices.Contains(res, "keep-r87") {
					errCh <- fmt.Errorf("query %q dropped keep-r87: %v", q, res)
					return
				}
				if i%len(queries) != 2 && slices.Contains(res, "drop-r87") {
					errCh <- fmt.Errorf("query %q failed to exclude drop-r87: %v", q, res)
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

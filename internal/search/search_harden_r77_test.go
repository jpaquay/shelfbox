package search

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestSearchHardenR77_UnicodeSeparatorsAndInvisiblePrefixes(t *testing.T) {
	t.Parallel()

	// Leading runs of U+2028 (LS), U+2029 (PS), U+FEFF (BOM), and U+200B (ZWSP)
	// past MaxQueryBytes must not crowd out valid tokens.
	padded := strings.Repeat("\u2028\u2029\ufeff\u200b", MaxQueryBytes) + "Catalog\u2028Needle\u2029-excluded"
	if got := normalizeQuery(padded); got != "Catalog Needle -excluded" {
		t.Fatalf("normalizeQuery(padded) = %q, want %q", got, "Catalog Needle -excluded")
	}

	gotToks := Tokenize(padded)
	wantToks := []string{"catalog", "needle", "excluded"}
	if !slices.Equal(gotToks, wantToks) {
		t.Fatalf("Tokenize(padded) = %v, want %v", gotToks, wantToks)
	}

	if !MatchItem([]string{"catalog item", "needle"}, padded) {
		t.Fatal("expected MatchItem to match across U+2028/U+2029/BOM/ZWSP separators")
	}
	if MatchItem([]string{"catalog item", "needle", "excluded flag"}, padded) {
		t.Fatal("expected trailing -excluded after U+2029 to exclude matching item")
	}

	// Leading BOM or ZWSP must not break positive matching or '-' exclusion prefix.
	for _, prefix := range []string{"\ufeff", "\u200b", "\u2028", "\u2029"} {
		if !MatchItem([]string{"catalog item"}, prefix+"catalog") {
			t.Fatalf("expected MatchItem to match with leading %q", prefix)
		}
		if MatchItem([]string{"catalog excluded"}, prefix+"-excluded") {
			t.Fatalf("expected MatchItem to honor exclusion with leading %q", prefix)
		}
	}

	// Embedded ZWSP splits adjacent tokens cleanly instead of gluing them together.
	if got := Tokenize("alpha\u200bbeta\ufeffgamma"); !slices.Equal(got, []string{"alpha", "beta", "gamma"}) {
		t.Fatalf("Tokenize(embedded ZWSP/BOM) = %v, want [alpha beta gamma]", got)
	}

	// Only invisible/line-separator runes normalize to empty.
	if got := normalizeQuery("\u2028\u2029\ufeff\u200b"); got != "" {
		t.Fatalf("normalizeQuery(invisible-only) = %q, want empty", got)
	}
	if got := Tokenize("\u2028\u2029\ufeff\u200b"); len(got) != 0 {
		t.Fatalf("Tokenize(invisible-only) = %v, want empty", got)
	}
}

func TestSearchHardenR77_TokenizePreservesTrailingCombiningMarks(t *testing.T) {
	t.Parallel()

	// NFD-decomposed Latin ("cafe\u0301") must keep its trailing combining acute accent.
	got := Tokenize("cafe\u0301!")
	want := []string{"cafe\u0301"}
	if !slices.Equal(got, want) {
		t.Fatalf("Tokenize(NFD cafe) = %v, want %v", got, want)
	}

	// Devanagari word ending with spacing vowel sign (U+0940, category Mc).
	hindi := "हिन्दी"
	gotHindi := Tokenize("«" + hindi + "»")
	if !slices.Equal(gotHindi, []string{hindi}) {
		t.Fatalf("Tokenize(Devanagari) = %v, want [%s]", gotHindi, hindi)
	}

	// Stray leading combining marks are still stripped, and mark-only tokens are skipped.
	gotStray := Tokenize("\u0301\u0301 \u0301resume\u0301...")
	wantStray := []string{"resume\u0301"}
	if !slices.Equal(gotStray, wantStray) {
		t.Fatalf("Tokenize(stray leading mark) = %v, want %v", gotStray, wantStray)
	}
}

func TestSearchHardenR77_ConcurrentUnicodeSeparatorAndNFDQueriesRace(t *testing.T) {
	t.Parallel()

	eng := NewSearchEngine()
	eng.Upsert("keep-r77", []string{"alpha", "catalog", "cafe\u0301"})
	eng.Upsert("drop-r77", []string{"alpha", "catalog", "excluded"})

	queries := []string{
		"\ufeffalpha\u2028catalog\u2029-excluded",
		strings.Repeat("\u200b", MaxQueryBytes+8) + "alpha\u200b-excluded",
		"cafe\u0301\ufeff-excluded",
		"\u2028\u2029\ufeff\u200b",
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				docID := fmt.Sprintf("dyn-r77-%d-%d", id, i%4)
				eng.Upsert(docID, []string{"alpha", "catalog", fmt.Sprintf("tag-%d", id)})
				q := queries[i%len(queries)]
				res := eng.Search(q)
				if !slices.IsSorted(res) {
					errCh <- fmt.Errorf("unsorted results for %q: %v", q, res)
					return
				}
				if !slices.Contains(res, "keep-r77") {
					errCh <- fmt.Errorf("query %q unexpectedly dropped keep-r77: %v", q, res)
					return
				}
				if i%len(queries) != 3 && slices.Contains(res, "drop-r77") {
					errCh <- fmt.Errorf("query %q failed to exclude drop-r77: %v", q, res)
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

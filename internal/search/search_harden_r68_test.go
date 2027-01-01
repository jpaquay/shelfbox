package search

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestSearchHardenR68_NormalizeQueryControlChars(t *testing.T) {
	t.Parallel()

	// Leading non-space control characters past MaxQueryBytes must not crowd out valid tokens.
	padded := strings.Repeat("\x00\x07\x1b\x7f", MaxQueryBytes) + "Catalog\x00Needle\x1b-drop"
	if got := normalizeQuery(padded); got != "Catalog Needle -drop" {
		t.Fatalf("normalizeQuery(padded) = %q, want %q", got, "Catalog Needle -drop")
	}

	gotToks := Tokenize(padded)
	wantToks := []string{"catalog", "needle", "drop"}
	if !slices.Equal(gotToks, wantToks) {
		t.Fatalf("Tokenize(padded) = %v, want %v", gotToks, wantToks)
	}

	if !MatchItem([]string{"catalog item", "needle"}, padded) {
		t.Fatal("expected MatchItem to match after stripping leading and embedded control chars")
	}
	if MatchItem([]string{"catalog item", "needle", "drop flag"}, padded) {
		t.Fatal("expected trailing -drop after control separator to exclude matching item")
	}

	// C1 control characters (e.g., U+009B CSI) split words cleanly.
	if got := Tokenize("alpha\u009bbeta\x00\x01gamma"); !slices.Equal(got, []string{"alpha", "beta", "gamma"}) {
		t.Fatalf("Tokenize(C1) = %v, want [alpha beta gamma]", got)
	}

	// Control-only query normalizes to empty.
	if got := normalizeQuery("\x00\x01\x02\x1f\x7f\u009b"); got != "" {
		t.Fatalf("normalizeQuery(control-only) = %q, want empty", got)
	}
	if got := Tokenize("\x00\x1b\x7f"); len(got) != 0 {
		t.Fatalf("Tokenize(control-only) = %v, want empty", got)
	}
}

func TestSearchHardenR68_ConcurrentControlCharQueriesRace(t *testing.T) {
	t.Parallel()

	eng := NewSearchEngine()
	eng.Upsert("keep-r68", []string{"alpha", "catalog", "item"})
	eng.Upsert("drop-r68", []string{"alpha", "catalog", "excluded"})

	queries := []string{
		strings.Repeat("\x00", MaxQueryBytes+16) + "alpha\x1bcatalog\x00-excluded",
		"\x07\x7falpha\u009b-excluded",
		"\x00\x01\x02",
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				docID := fmt.Sprintf("dyn-r68-%d-%d", id, i%4)
				eng.Upsert(docID, []string{"alpha", "catalog", fmt.Sprintf("w%d", id)})
				q := queries[i%len(queries)]
				res := eng.Search(q)
				if !slices.IsSorted(res) {
					errCh <- fmt.Errorf("unsorted results for %q: %v", q, res)
					return
				}
				if i%len(queries) != 2 && slices.Contains(res, "drop-r68") {
					errCh <- fmt.Errorf("query %q failed to exclude drop-r68: %v", q, res)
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

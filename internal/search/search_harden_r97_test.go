package search

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestSearchHardenR97_InterleavedHyphenJoinerSeparatorsAndTrailingJoiners(t *testing.T) {
	t.Parallel()

	// Trailing ZWNJ/ZWJ and spaces normalize away cleanly without disturbing interior joiners.
	casesNorm := []struct {
		in   string
		want string
	}{
		{"Catalog\u200cItem -excluded\u200c\u200d", "Catalog\u200cItem -excluded"},
		{"alpha \u200c \u200d", "alpha"},
		{"\u200calpha\u200cbeta\u200d   \u200c", "alpha\u200cbeta"},
	}
	for _, tc := range casesNorm {
		if got := normalizeQuery(tc.in); got != tc.want {
			t.Errorf("normalizeQuery(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// Interleaved hyphen + ZWNJ/ZWJ negative tokens must be ignored rather than
	// emitting bogus exclusions or crowding out real terms under MaxQueryTokens.
	interleavedDoc := []string{"catalog item", "sep -\u200d- and -\u200c--", "part 1"}
	for _, q := range []string{
		"-\u200c-\u200d-",
		"--\u200c--",
		"-\u200d-\u200c-",
		"catalog -\u200c-\u200d- --\u200c-- part",
	} {
		pos, neg := parseMatchTokens(q)
		if len(neg) != 0 {
			t.Fatalf("parseMatchTokens(%q) emitted unexpected negative tokens %v (pos=%v)", q, neg, pos)
		}
		if !MatchItem(interleavedDoc, q) {
			t.Fatalf("MatchItem(interleavedDoc, %q) = false, want true", q)
		}
	}

	padded := strings.Repeat("-\u200c-\u200d- ", MaxQueryTokens) + "catalog -excluded"
	pos, neg := parseMatchTokens(padded)
	if !slices.Equal(pos, []string{"catalog"}) || !slices.Equal(neg, []string{"excluded"}) {
		t.Fatalf("parseMatchTokens(padded) = (pos=%v, neg=%v), want ([catalog], [excluded])", pos, neg)
	}
	if !MatchItem(interleavedDoc, padded) {
		t.Fatal("expected interleavedDoc to match after interleaved hyphen/joiner separators")
	}
	if MatchItem([]string{"catalog excluded"}, padded) {
		t.Fatal("expected trailing -excluded after interleaved separators to exclude item")
	}

	// Legitimate negative tokens with leading/interior joiners keep working.
	if MatchItem([]string{"flag -term"}, "-\u200c-term") {
		t.Fatal("expected '-\u200c-term' to exclude item containing '-term'")
	}
	if MatchItem([]string{"alpha\u200cbeta"}, "-alpha\u200cbeta") {
		t.Fatal("expected '-alpha\u200cbeta' to exclude item containing 'alpha\u200cbeta'")
	}
}

func TestSearchHardenR97_ConcurrentInterleavedSeparatorQueriesRace(t *testing.T) {
	t.Parallel()

	eng := NewSearchEngine()
	eng.Upsert("keep-r97", []string{"alpha", "catalog", "sep -\u200d-"})
	eng.Upsert("drop-r97", []string{"alpha", "catalog", "excluded"})

	queries := []string{
		"catalog -\u200c-\u200d- -excluded\u200c",
		strings.Repeat("-\u200c-\u200d- ", MaxQueryTokens) + "alpha -excluded \u200d",
		"alpha \u200c \u200d --\u200c-- -excluded",
		"-\u200c-\u200d- --\u200c--",
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				docID := fmt.Sprintf("dyn-r97-%d-%d", id, i%4)
				eng.Upsert(docID, []string{"alpha", "catalog", fmt.Sprintf("tag-%d", id)})
				q := queries[i%len(queries)]
				res := eng.Search(q)
				if !slices.IsSorted(res) {
					errCh <- fmt.Errorf("unsorted results for %q: %v", q, res)
					return
				}
				if !slices.Contains(res, "keep-r97") {
					errCh <- fmt.Errorf("query %q dropped keep-r97: %v", q, res)
					return
				}
				if i%len(queries) != 3 && slices.Contains(res, "drop-r97") {
					errCh <- fmt.Errorf("query %q failed to exclude drop-r97: %v", q, res)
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

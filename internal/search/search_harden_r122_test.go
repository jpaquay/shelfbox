package search

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

func TestSearchR122_MiddleJoinerAndBoundaryTruncation(t *testing.T) {
	t.Parallel()

	// Isolated joiner-only token in the middle of a query must be skipped cleanly
	// without producing an empty token or consuming MaxQueryTokens budget.
	qMiddle := "alpha \u200c\u200d beta \u200c -gamma \u200d-\u200c delta"
	pos, neg := parseMatchTokens(qMiddle)
	if !slices.Equal(pos, []string{"alpha", "beta", "delta"}) || !slices.Equal(neg, []string{"gamma"}) {
		t.Fatalf("parseMatchTokens(middle joiner) = (pos=%v, neg=%v), want ([alpha beta delta], [gamma])", pos, neg)
	}
	if !MatchItem([]string{"alpha", "beta", "delta"}, qMiddle) {
		t.Fatal("expected MatchItem to match when middle joiner-only tokens are present")
	}
	if MatchItem([]string{"alpha", "beta", "delta", "gamma"}, qMiddle) {
		t.Fatal("expected MatchItem to exclude gamma")
	}

	// Single bare hyphen remains a literal positive token while "-\u200c" is skipped.
	posHyphen, negHyphen := parseMatchTokens("- -\u200c alpha")
	if !slices.Equal(posHyphen, []string{"-", "alpha"}) || len(negHyphen) != 0 {
		t.Fatalf("parseMatchTokens(hyphen) = (pos=%v, neg=%v), want ([- alpha], [])", posHyphen, negHyphen)
	}

	// Exact MaxQueryTokens boundary across mixed positive and negative tokens.
	var parts []string
	for i := 1; i <= MaxQueryTokens+4; i++ {
		if i%2 == 0 {
			parts = append(parts, fmt.Sprintf("-n%d", i))
		} else {
			parts = append(parts, fmt.Sprintf("p%d", i))
		}
	}
	posCap, negCap := parseMatchTokens(strings.Join(parts, " "))
	if len(posCap)+len(negCap) != MaxQueryTokens {
		t.Fatalf("total tokens = %d, want %d (pos=%v neg=%v)", len(posCap)+len(negCap), MaxQueryTokens, posCap, negCap)
	}

	// Leading joiners and invalid UTF-8 exceeding MaxQueryBytes do not starve query payload.
	longLeading := strings.Repeat("\u200c\xff", MaxQueryBytes) + "keptword"
	if got := normalizeQuery(longLeading); got != "keptword" {
		t.Fatalf("normalizeQuery(longLeading) = %q, want keptword", got)
	}

	// Multi-byte UTF-8 runes (2-, 3-, and 4-byte) straddling MaxQueryBytes never split a rune.
	for _, r := range []string{"\u00e9", "\u4e2d", "\U0001f4da"} {
		rLen := len(r)
		for lead := MaxQueryBytes - rLen + 1; lead < MaxQueryBytes; lead++ {
			input := strings.Repeat("x", lead) + r + "tail"
			got := truncateUTF8Bytes(input, MaxQueryBytes)
			if len(got) != lead || !utf8.ValidString(got) {
				t.Fatalf("truncateUTF8Bytes(rune=%q, lead=%d) = len %d valid=%v, want len %d", r, lead, len(got), utf8.ValidString(got), lead)
			}
		}
	}
	// Trailing invalid continuation bytes at truncation boundary are stripped cleanly.
	invalidTail := strings.Repeat("a", MaxQueryBytes-3) + "\x80\x81\x82extra"
	if got := truncateUTF8Bytes(invalidTail, MaxQueryBytes); len(got) != MaxQueryBytes-3 || !utf8.ValidString(got) {
		t.Fatalf("truncateUTF8Bytes(invalidTail) = len %d valid=%v, want len %d", len(got), utf8.ValidString(got), MaxQueryBytes-3)
	}

	// Go's strings.ToLower uses 1:1 simple rune mapping (U+0130 'İ' -> 'i'), so 'İ'
	// and precomposed/decomposed "i\u0307" remain distinct while duplicate 'İ' collapses.
	if got := Tokenize("İ İ i\u0307"); !slices.Equal(got, []string{"i", "i\u0307"}) {
		t.Fatalf("Tokenize(Turkish dotted I) = %v, want [i i\\u0307]", got)
	}
	if got := Tokenize("\u0301word\u0301 \xffmid\xfftok"); !slices.Equal(got, []string{"word\u0301", "mid", "tok"}) {
		t.Fatalf("Tokenize(marks & invalid utf8) = %v, want [word\\u0301 mid tok]", got)
	}
}

func TestSearchR122_SearchEngineConcurrentEdgeRace(t *testing.T) {
	t.Parallel()

	eng := NewSearchEngine()
	queries := []string{
		"",
		"alpha \u200c\u200d beta -gamma",
		"-\u200c \u200d-\u200c r122",
		"r122 -excluded",
		"\u0301word\u0301",
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 16)

	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 60; i++ {
				docID := fmt.Sprintf("r122-doc-%d-%d", id, i%6)
				switch i % 4 {
				case 0:
					eng.Upsert(docID, nil)
				case 1:
					eng.Upsert(docID, []string{})
				default:
					buf := []string{"alpha", "beta", "r122", fmt.Sprintf("g-%d", id)}
					eng.Upsert(docID, buf)
					buf[0] = "gamma"
					buf[2] = "excluded"
				}

				q := queries[i%len(queries)]
				res := eng.Search(q)
				if !slices.IsSorted(res) {
					errCh <- fmt.Errorf("unsorted results for %q: %v", q, res)
					return
				}
				for j := 1; j < len(res); j++ {
					if res[j] == res[j-1] {
						errCh <- fmt.Errorf("duplicate result %q for %q", res[j], q)
						return
					}
				}
				if i%5 == 0 {
					eng.Delete(docID)
				}
				if i%19 == 0 {
					_ = eng.Count()
				}
				if id == 0 && i == 30 {
					eng.Clear()
				}
			}
		}(g)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	eng.Clear()
	if got := eng.Count(); got != 0 {
		t.Fatalf("Count after Clear = %d, want 0", got)
	}
}

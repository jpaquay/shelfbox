package search

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

func TestSearchR136_UTF8BoundsJoinersAndTokenDeduplication(t *testing.T) {
	t.Parallel()

	// Exact MaxQueryBytes fit and 1/2/3-byte splits of a 4-byte UTF-8 rune (U+1F4DA).
	emoji := "\U0001f4da"
	if len(emoji) != 4 {
		t.Fatalf("len(emoji) = %d, want 4", len(emoji))
	}
	exact4 := strings.Repeat("a", MaxQueryBytes-4) + emoji
	if got := normalizeQuery(exact4); got != exact4 || len(got) != MaxQueryBytes {
		t.Fatalf("normalizeQuery(exact4) = (len=%d valid=%v), want len=%d", len(got), utf8.ValidString(got), MaxQueryBytes)
	}
	for _, prefixLen := range []int{MaxQueryBytes - 3, MaxQueryBytes - 2, MaxQueryBytes - 1} {
		split := strings.Repeat("a", prefixLen) + emoji
		got := normalizeQuery(split)
		if len(got) != prefixLen || !utf8.ValidString(got) || strings.ContainsRune(got, utf8.RuneError) {
			t.Fatalf("normalizeQuery(prefix=%d split 4-byte) = (len=%d valid=%v %q), want len=%d valid UTF-8", prefixLen, len(got), utf8.ValidString(got), got, prefixLen)
		}
	}

	// Trailing ZWNJ/ZWJ stripped cleanly on uppercase positive and negative tokens,
	// while interior joiners inside hyphenated words stay intact.
	pos, neg := parseMatchTokens("ALPHA\u200c\u200d -BETA\u200c sci\u200c-fi -non\u200d-fiction")
	if !slices.Equal(pos, []string{"alpha", "sci\u200c-fi"}) || !slices.Equal(neg, []string{"beta", "non\u200d-fiction"}) {
		t.Fatalf("parseMatchTokens(joiner case) = (pos=%v neg=%v)", pos, neg)
	}

	// Lone hyphen matches hyphenated fields literally; pure multi-hyphen/joiner separators do not exclude.
	if !MatchItem([]string{"sci-fi"}, "-") {
		t.Fatal("MatchItem([sci-fi], '-') = false, want true")
	}
	if MatchItem([]string{"drama"}, "-") {
		t.Fatal("MatchItem([drama], '-') = true, want false")
	}
	for _, sepOnly := range []string{"--", "---", "-\u200c", "-\u200d-", "\u200c\u200d", "\u200c-\u200d", "-\u200c -\u200d"} {
		if !MatchItem([]string{"anything"}, sepOnly) {
			t.Errorf("MatchItem([anything], %q) = false, want true", sepOnly)
		}
	}
	// Trailing joiner-only negations must not collapse into a literal "-",
	// while a real bare "-" before a joiner-only negation is preserved.
	if got := normalizeQuery("foo -\u200c -\u200d"); got != "foo" {
		t.Fatalf("normalizeQuery(foo -\\u200c -\\u200d) = %q, want %q", got, "foo")
	}
	if got := normalizeQuery("foo - -\u200c"); got != "foo -" {
		t.Fatalf("normalizeQuery(foo - -\\u200c) = %q, want %q", got, "foo -")
	}
	if got := normalizeQuery("foo-\u200c"); got != "foo-" {
		t.Fatalf("normalizeQuery(foo-\\u200c) = %q, want %q", got, "foo-")
	}
	if !MatchItem([]string{"alpha"}, "alpha -\u200c") {
		t.Fatal("MatchItem([alpha], 'alpha -\\u200c') = false, want true")
	}

	// Leading/trailing combining marks and mark-only tokens.
	if got := Tokenize("\u0301\u0308"); got != nil {
		t.Fatalf("Tokenize(marks only) = %v, want nil", got)
	}
	if got := Tokenize("\u0301\u0308Alpha\u0301!!!"); !slices.Equal(got, []string{"alpha\u0301"}) {
		t.Fatalf("Tokenize(combining marks) = %v, want [alpha\\u0301]", got)
	}

	// Mixed-case duplicates do not consume MaxQueryTokens budget.
	parts := []string{"Alpha", "ALPHA", "alpha", "-Excl", "-EXCL"}
	for i := 0; i < MaxQueryTokens; i++ {
		parts = append(parts, fmt.Sprintf("k%d", i))
	}
	pDedup, nDedup := parseMatchTokens(strings.Join(parts, " "))
	if len(pDedup)+len(nDedup) != MaxQueryTokens {
		t.Fatalf("deduped mixed-case budget = %d (pos=%d neg=%d), want %d", len(pDedup)+len(nDedup), len(pDedup), len(nDedup), MaxQueryTokens)
	}
	if pDedup[0] != "alpha" || nDedup[0] != "excl" {
		t.Fatalf("deduped order = (pos=%v neg=%v), want alpha first and excl first", pDedup, nDedup)
	}

	// Multi-field AND boundary, empty fields, contradictory positive+negative, Unicode case folding.
	if !MatchItem(nil, "") || !MatchItem(nil, "   \t\u200c  ") {
		t.Fatal("MatchItem(nil, empty) = false, want true")
	}
	if MatchItem(nil, "book") {
		t.Fatal("MatchItem(nil, 'book') = true, want false")
	}
	if !MatchItem([]string{"alpha", "beta"}, "alpha beta") {
		t.Fatal("MatchItem([alpha beta], 'alpha beta') = false, want true")
	}
	if MatchItem([]string{"alpha", "beta"}, "alphabeta") {
		t.Fatal("MatchItem([alpha beta], 'alphabeta') = true, want false")
	}
	if MatchItem([]string{"alpha"}, "alpha -alpha") {
		t.Fatal("MatchItem([alpha], 'alpha -alpha') = true, want false")
	}
	if !MatchItem([]string{"D\u00dcNE"}, "d\u00fcne") {
		t.Fatal("MatchItem([DÜNE], 'düne') = false, want true")
	}
	if MatchItem([]string{"D\u00dcNE"}, "-d\u00fcne") {
		t.Fatal("MatchItem([DÜNE], '-düne') = true, want false")
	}
}

func TestSearchR136_EngineEdgeLifecycleAndConcurrentRace(t *testing.T) {
	t.Parallel()

	// Nil receiver is completely safe across all methods.
	var nilEng *SearchEngine
	nilEng.Upsert("a", []string{"alpha"})
	nilEng.Delete("a")
	nilEng.Clear()
	if got := nilEng.Search("alpha"); got != nil {
		t.Fatalf("nilEng.Search = %v, want nil", got)
	}
	if got := nilEng.Count(); got != 0 {
		t.Fatalf("nilEng.Count = %d, want 0", got)
	}

	// Zero-value SearchEngine works without NewSearchEngine.
	var zero SearchEngine
	zero.Upsert("", []string{"ignored"})
	if zero.Count() != 0 {
		t.Fatalf("zero.Count after empty ID = %d, want 0", zero.Count())
	}
	input := []string{"Alpha", "Beta"}
	zero.Upsert("doc-z", input)
	zero.Upsert("doc-a", []string{"alpha"})
	input[0] = "MUTATED"
	if got := zero.Search("alpha"); !slices.Equal(got, []string{"doc-a", "doc-z"}) {
		t.Fatalf("Search(alpha) sorted/isolated = %v, want [doc-a doc-z]", got)
	}
	gotSlice := zero.Search("alpha")
	gotSlice[0] = "TAMPERED"
	if got := zero.Search("alpha"); !slices.Equal(got, []string{"doc-a", "doc-z"}) {
		t.Fatalf("Search(alpha) after caller mutation = %v, want [doc-a doc-z]", got)
	}

	// Replacing with empty non-nil slice clears prior tokens.
	zero.Upsert("doc-z", []string{})
	if got := zero.Search("beta"); got != nil {
		t.Fatalf("Search(beta) after empty replace = %v, want nil", got)
	}
	zero.Delete("doc-a")
	if zero.Count() != 1 {
		t.Fatalf("Count after Delete = %d, want 1", zero.Count())
	}
	zero.Clear()
	if zero.Count() != 0 {
		t.Fatalf("Count after Clear = %d, want 0", zero.Count())
	}

	// Concurrent Upsert/Delete/Search/Count/Clear stress test under -race.
	eng := NewSearchEngine()
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 60; i++ {
				docID := fmt.Sprintf("doc-%d", (id+i)%12)
				switch i % 6 {
				case 0, 1:
					eng.Upsert(docID, []string{"shelfbox", fmt.Sprintf("tag-%d", id%3)})
				case 2:
					eng.Upsert(docID, nil)
				case 3:
					_ = eng.Search("shelfbox -tag-2")
					_ = eng.Search("")
				case 4:
					_ = eng.Count()
					eng.Delete(docID)
				case 5:
					if i%30 == 5 {
						eng.Clear()
					}
				}
			}
		}(g)
	}
	wg.Wait()
}

package search

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

func TestSearchR148_TruncatedJoinerInvalidUTF8TailRegression(t *testing.T) {
	t.Parallel()

	// Invalid UTF-8 bytes become ' ' in normalizeQuery via ToValidUTF8, so
	// startsWithJoinerOnlyTail must treat invalid 1-byte sequences (size == 1)
	// as separators while treating valid 3-byte literal U+FFFD (size == 3)
	// as a normal non-separator rune.
	for _, tc := range []struct {
		name string
		tail string
		want bool
	}{
		{"joiner_then_invalid_ff", "\u200c\xff", true},
		{"zwj_then_invalid_80", "\u200d\x80", true},
		{"multi_joiner_then_invalid", "\u200c\u200d\xfe", true},
		{"invalid_before_joiner", "\xff\u200c", false},
		{"joiner_then_literal_fffd", "\u200c\ufffd", false},
		{"joiner_then_literal_fffd_then_invalid", "\u200c\ufffd\xff", false},
		{"only_invalid", "\xff", false},
		{"empty_tail", "", false},
	} {
		if got := startsWithJoinerOnlyTail(tc.tail); got != tc.want {
			t.Errorf("%s: startsWithJoinerOnlyTail(%q) = %v, want %v", tc.name, tc.tail, got, tc.want)
		}
	}

	// Consistency between non-truncated and MaxQueryBytes-truncated normalizeQuery.
	if got := normalizeQuery("foo -\u200c\xff"); got != "foo" {
		t.Fatalf("non-truncated joiner+invalid = %q, want foo", got)
	}
	if got := normalizeQuery("foo -\u200c\ufffd"); got != "foo -\u200c\ufffd" {
		t.Fatalf("non-truncated joiner+literal U+FFFD = %q, want preserved", got)
	}
	if got := normalizeQuery("foo -\xff"); got != "foo -" {
		t.Fatalf("non-truncated hyphen+invalid = %q, want \"foo -\"", got)
	}

	prefix := strings.Repeat("a", MaxQueryBytes-2)
	if got := normalizeQuery(prefix + " -\u200c\xff"); got != prefix {
		t.Fatalf("truncated joiner+invalid = len %d suffix %q, want len %d", len(got), got[len(got)-4:], len(prefix))
	}
	if got := normalizeQuery(prefix + " -\u200c\u200d\x80word"); got != prefix {
		t.Fatalf("truncated multi-joiner+invalid = len %d, want %d", len(got), len(prefix))
	}
	if got := normalizeQuery(prefix + " -\u200c\ufffd"); got != prefix+" -" {
		t.Fatalf("truncated joiner+literal U+FFFD = len %d, want %d (keep -)", len(got), len(prefix)+2)
	}
	if got := normalizeQuery(prefix + " -\xff"); got != prefix+" -" {
		t.Fatalf("truncated hyphen+invalid = len %d, want %d (keep -)", len(got), len(prefix)+2)
	}

	// Hyphen attached to a word (no preceding space) is preserved even with joiner+invalid tail.
	wordPrefix := strings.Repeat("b", MaxQueryBytes-1)
	if got := normalizeQuery(wordPrefix + "-\u200c\xff"); got != wordPrefix+"-" {
		t.Fatalf("attached hyphen+joiner+invalid = len %d, want %d", len(got), len(wordPrefix)+1)
	}
	if !utf8.ValidString(normalizeQuery(prefix + " -\u200c\xff")) {
		t.Fatal("normalized output must remain valid UTF-8")
	}
}

func TestSearchR148_TokenizePunctuationAndMatchBudgetEdges(t *testing.T) {
	t.Parallel()

	// Leading punctuation-only fields do not consume MaxQueryTokens budget.
	var sb strings.Builder
	sb.WriteString("! @ # $ % ^ & * ( ) --- ... ")
	for i := 0; i < MaxQueryTokens+4; i++ {
		fmt.Fprintf(&sb, "W%02d ", i)
		if i == 1 {
			fmt.Fprintf(&sb, "w%02d ", i) // duplicate after lowercasing
		}
	}
	tokens := Tokenize(sb.String())
	if len(tokens) != MaxQueryTokens {
		t.Fatalf("len(Tokenize) = %d, want %d: %v", len(tokens), MaxQueryTokens, tokens)
	}
	if tokens[0] != "w00" || tokens[MaxQueryTokens-1] != fmt.Sprintf("w%02d", MaxQueryTokens-1) {
		t.Fatalf("unexpected token range: first=%q last=%q", tokens[0], tokens[MaxQueryTokens-1])
	}

	// parseMatchTokens deduplicates positive and negative tokens separately while enforcing combined MaxQueryTokens.
	pos, neg := parseMatchTokens("Alpha ALPHA alpha -Beta -beta gamma -DELTA")
	if !slices.Equal(pos, []string{"alpha", "gamma"}) || !slices.Equal(neg, []string{"beta", "delta"}) {
		t.Fatalf("parseMatchTokens = (pos=%v neg=%v)", pos, neg)
	}
	// Combined budget split evenly across positive and negative tokens.
	var mixed strings.Builder
	for i := 0; i < MaxQueryTokens; i++ {
		if i%2 == 0 {
			fmt.Fprintf(&mixed, "p%02d ", i)
		} else {
			fmt.Fprintf(&mixed, "-n%02d ", i)
		}
	}
	mixed.WriteString("overflow -overflow")
	mp, mn := parseMatchTokens(mixed.String())
	if len(mp)+len(mn) != MaxQueryTokens || len(mp) != MaxQueryTokens/2 || len(mn) != MaxQueryTokens/2 {
		t.Fatalf("combined budget mismatch: pos=%d neg=%d", len(mp), len(mn))
	}

	// Empty / nil textFields semantics.
	if !MatchItem(nil, "") || !MatchItem([]string{}, "   \u200b  ") {
		t.Fatal("empty query should match nil and empty textFields")
	}
	if !MatchItem(nil, "-absent") {
		t.Fatal("negative-only query should match nil textFields")
	}
	if MatchItem(nil, "present") {
		t.Fatal("positive query should not match nil textFields")
	}
	if !MatchItem([]string{" ", " - "}, "-") {
		t.Fatal("standalone hyphen token should match field containing literal hyphen")
	}
	// Same token both positive and negative is unsatisfiable.
	if MatchItem([]string{"shelfbox"}, "shelfbox -shelfbox") {
		t.Fatal("contradictory positive+negative query should not match")
	}
}

func TestSearchR148_EngineNilZeroValueEmptyIDAndConcurrentRace(t *testing.T) {
	t.Parallel()

	// Nil receiver safety.
	var nilEng *SearchEngine
	nilEng.Upsert("id1", []string{"alpha"})
	nilEng.Delete("id1")
	nilEng.Clear()
	if nilEng.Count() != 0 || nilEng.Search("alpha") != nil {
		t.Fatal("nil SearchEngine must return zero count and nil search slice")
	}

	// Zero-value struct initializes map lazily on Upsert and handles empty IDs safely.
	var zeroEng SearchEngine
	if zeroEng.Count() != 0 || len(zeroEng.Search("x")) != 0 {
		t.Fatal("zero-value SearchEngine should be empty")
	}
	zeroEng.Delete("missing")
	zeroEng.Clear()
	zeroEng.Upsert("", []string{"ignored"})
	if zeroEng.Count() != 0 {
		t.Fatalf("empty ID upsert mutated Count to %d", zeroEng.Count())
	}
	zeroEng.Upsert("doc-a", []string{"Alpha", "Catalog"})
	zeroEng.Delete("")
	if zeroEng.Count() != 1 {
		t.Fatalf("Count = %d, want 1", zeroEng.Count())
	}
	if got := zeroEng.Search("alpha -missing"); !slices.Equal(got, []string{"doc-a"}) {
		t.Fatalf("Search = %v, want [doc-a]", got)
	}

	// Concurrent stress test including truncated joiner+invalid-UTF8 queries.
	eng := NewSearchEngine()
	prefix := strings.Repeat("a", MaxQueryBytes-2)
	queries := []string{
		prefix + " -\u200c\xff",
		prefix + " -\u200c\ufffd",
		prefix + " -\xff",
		"catalog -excluded",
		"\u200c -bad",
		"",
	}
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 60 {
				docID := fmt.Sprintf("r148-%d-%d", id, i%4)
				switch {
				case i%3 == 0:
					eng.Upsert(docID, []string{prefix, "catalog", fmt.Sprintf("g%d", id)})
				case i%5 == 0:
					eng.Delete(docID)
				case i%31 == 0:
					eng.Clear()
				}
				res := eng.Search(queries[i%len(queries)])
				if !slices.IsSorted(res) {
					t.Errorf("unsorted results: %v", res)
					return
				}
				_ = eng.Count()
				_ = normalizeQuery(queries[i%len(queries)])
			}
		}(g)
	}
	wg.Wait()
}

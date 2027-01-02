package search

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

func TestSearchR140_TruncatedJoinerNegationAndNormalizeEdges(t *testing.T) {
	t.Parallel()

	// Trailing joiner-only negation split right at MaxQueryBytes must not collapse
	// into a literal positive "-" token.
	for _, joiner := range []string{"\u200c", "\u200d"} {
		prefix := strings.Repeat("a", MaxQueryBytes-3)
		for _, tc := range []struct {
			name  string
			query string
			want  string
		}{
			{"split_eof", prefix + " -" + joiner, prefix},
			{"split_trailing_space_word", prefix + " -" + joiner + " foo", prefix},
			{"split_nbsp_sep", prefix + "\u00a0-" + joiner, prefix},
			{"split_chained_joiner", prefix + " -" + joiner + "\u200d", prefix},
		} {
			if got := normalizeQuery(tc.query); got != tc.want {
				t.Fatalf("%s (joiner=%q): normalizeQuery len=%d got suffix=%q, want len=%d", tc.name, joiner, len(got), got[max(0, len(got)-8):], len(tc.want))
			}
			pos, neg := parseMatchTokens(tc.query)
			if !slices.Equal(pos, []string{prefix}) || len(neg) != 0 {
				t.Fatalf("%s (joiner=%q): parseMatchTokens = (pos=%v neg=%v), want ([%s], [])", tc.name, joiner, pos, neg, prefix)
			}
		}

		// Hyphen attached to a word before a truncated joiner is preserved.
		attached := prefix + "x-" + joiner
		if got := normalizeQuery(attached); got != prefix+"x-" {
			t.Fatalf("attached hyphen got len=%d tail=%q, want %q", len(got), got[max(0, len(got)-6):], "x-")
		}
		// Standalone "-" separated from a later joiner by space is preserved.
		standalone := strings.Repeat("a", MaxQueryBytes-4) + " - " + joiner
		if got := normalizeQuery(standalone); got != strings.Repeat("a", MaxQueryBytes-4)+" -" {
			t.Fatalf("standalone hyphen before space+joiner got %q", got[max(0, len(got)-8):])
		}
	}

	// Exact fit and split on 2-byte (U+00E9) and 3-byte (U+672C) UTF-8 runes.
	r2 := "\u00e9" // 2 bytes
	r3 := "\u672c" // 3 bytes
	exact2 := strings.Repeat("x", MaxQueryBytes-2) + r2
	if got := normalizeQuery(exact2); got != exact2 || len(got) != MaxQueryBytes {
		t.Fatalf("exact2 len=%d valid=%v", len(got), utf8.ValidString(got))
	}
	split2 := strings.Repeat("x", MaxQueryBytes-1) + r2
	if got := normalizeQuery(split2); len(got) != MaxQueryBytes-1 || !utf8.ValidString(got) {
		t.Fatalf("split2 len=%d valid=%v", len(got), utf8.ValidString(got))
	}
	exact3 := strings.Repeat("x", MaxQueryBytes-3) + r3
	if got := normalizeQuery(exact3); got != exact3 || len(got) != MaxQueryBytes {
		t.Fatalf("exact3 len=%d valid=%v", len(got), utf8.ValidString(got))
	}
	for _, prefLen := range []int{MaxQueryBytes - 2, MaxQueryBytes - 1} {
		split3 := strings.Repeat("x", prefLen) + r3
		if got := normalizeQuery(split3); len(got) != prefLen || !utf8.ValidString(got) || strings.ContainsRune(got, utf8.RuneError) {
			t.Fatalf("split3 prefLen=%d got len=%d valid=%v", prefLen, len(got), utf8.ValidString(got))
		}
	}

	// Tokenize skips punctuation-only fields without wasting MaxQueryTokens budget,
	// preserves combining marks and interior joiners, and strips trailing joiners.
	noise := strings.Repeat("!!! --- (...) ", 8)
	tokInput := noise + "Cafe\u0301\u200c Alpha\u200dBeta "
	var expected []string
	expected = append(expected, "cafe\u0301", "alpha\u200dbeta")
	for i := 0; i < MaxQueryTokens; i++ {
		tokInput += fmt.Sprintf("t%02d ", i)
		if len(expected) < MaxQueryTokens {
			expected = append(expected, fmt.Sprintf("t%02d", i))
		}
	}
	if got := Tokenize(tokInput); !slices.Equal(got, expected) {
		t.Fatalf("Tokenize = %v, want %v", got, expected)
	}
}

func TestSearchR140_ParseMatchAndContradictorySemantics(t *testing.T) {
	t.Parallel()

	// Contradictory positive + negative tokens reject every item including nil/empty fields.
	for _, q := range []string{
		"alpha -alpha",
		"-\u200cALPHA alpha\u200d",
		"\u200d-book\u200c book",
	} {
		if MatchItem([]string{"alpha", "book"}, q) {
			t.Fatalf("MatchItem matched contradictory query %q", q)
		}
		if MatchItem(nil, q) {
			t.Fatalf("MatchItem(nil) matched contradictory query %q", q)
		}
	}

	// Duplicates do not consume the MaxQueryTokens budget before reaching the 16th unique token.
	var sb strings.Builder
	for i := 0; i < 8; i++ {
		fmt.Fprintf(&sb, "p%d P%d\u200c ", i, i)
	}
	for i := 0; i < 8; i++ {
		fmt.Fprintf(&sb, "-n%d -N%d\u200d ", i, i)
	}
	sb.WriteString("overflow17 -overflow18")
	pos, neg := parseMatchTokens(sb.String())
	if len(pos) != 8 || len(neg) != 8 {
		t.Fatalf("budget len(pos)=%d len(neg)=%d, want 8 and 8", len(pos), len(neg))
	}
	if slices.Contains(pos, "overflow17") || slices.Contains(neg, "overflow18") {
		t.Fatalf("expected 17th/18th tokens dropped: pos=%v neg=%v", pos, neg)
	}

	// MatchItem nil/empty edge cases and Query zero value safety.
	var q Query
	if !MatchItem(nil, q.Text) || !MatchItem([]string{}, "") {
		t.Fatal("empty query should match empty/nil fields")
	}
	if MatchItem(nil, "shelfbox") {
		t.Fatal("non-empty positive query must not match nil fields")
	}
	if !MatchItem(nil, "-excluded") {
		t.Fatal("negative-only query should match nil fields")
	}
	// Trailing/leading joiner-only tokens in middle of query do not leak literal "-".
	if !MatchItem([]string{"catalog"}, "-\u200c catalog -\u200d") {
		t.Fatal("joiner-only negations must not exclude item without hyphen")
	}
}

func TestSearchR140_EngineNilSafetyClearAndConcurrentRace(t *testing.T) {
	t.Parallel()

	// Nil SearchEngine and zero-value SearchEngine{} fail safely across all methods.
	var nilEng *SearchEngine
	nilEng.Upsert("id1", []string{"alpha"})
	nilEng.Delete("id1")
	nilEng.Clear()
	if nilEng.Count() != 0 || nilEng.Search("alpha") != nil {
		t.Fatal("nil SearchEngine did not return zero/nil")
	}

	var zeroEng SearchEngine
	if zeroEng.Count() != 0 || len(zeroEng.Search("")) != 0 {
		t.Fatal("zero SearchEngine should be empty")
	}
	zeroEng.Delete("missing")
	zeroEng.Clear()
	zeroEng.Upsert("", []string{"ignored"})
	if zeroEng.Count() != 0 {
		t.Fatal("empty ID Upsert must be ignored")
	}
	fields := []string{"Alpha", "Beta"}
	zeroEng.Upsert("doc-b", fields)
	zeroEng.Upsert("doc-a", []string{"alpha", "gamma"})
	// Mutating caller slice must not affect indexed document.
	fields[0] = "mutated"
	if got := zeroEng.Search("alpha"); !slices.Equal(got, []string{"doc-a", "doc-b"}) {
		t.Fatalf("Search(alpha) = %v, want sorted [doc-a doc-b]", got)
	}
	if got := zeroEng.Search("mutated"); len(got) != 0 {
		t.Fatalf("mutation leaked into index: %v", got)
	}
	zeroEng.Delete("")
	if zeroEng.Count() != 2 {
		t.Fatalf("empty ID Delete changed count to %d", zeroEng.Count())
	}
	zeroEng.Clear()
	if zeroEng.Count() != 0 {
		t.Fatalf("Clear left count=%d", zeroEng.Count())
	}

	// Concurrent Upsert/Delete/Search/Count/Clear + Tokenize/MatchItem under -race.
	eng := NewSearchEngine()
	var wg sync.WaitGroup
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 60; i++ {
				key := fmt.Sprintf("r140-%d-%d", id, i%8)
				eng.Upsert(key, []string{"catalog", fmt.Sprintf("shelf-%d", id), "r140"})
				if i%5 == 0 {
					eng.Delete(key)
				}
				if i%19 == 0 {
					eng.Clear()
				}
			}
		}(g)
	}
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			queries := []string{
				"catalog -excluded",
				strings.Repeat("a", MaxQueryBytes-3) + " -\u200c",
				fmt.Sprintf("shelf-%d -\u200d", id),
				"",
				"!!! \u200c\u200d ---",
			}
			for i := 0; i < 60; i++ {
				q := queries[i%len(queries)]
				res := eng.Search(q)
				if !slices.IsSorted(res) {
					t.Errorf("Search(%q) returned unsorted slice: %v", q, res)
					return
				}
				_ = eng.Count()
				_ = Tokenize(q)
				_ = MatchItem([]string{"catalog", "r140"}, q)
			}
		}(g)
	}
	wg.Wait()
}

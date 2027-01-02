package search

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

func TestSearchR151_JoinerPrefixedNegationTailRegression(t *testing.T) {
	t.Parallel()

	// Unit checks for stripTrailingJoinerNegToken.
	for _, tc := range []struct {
		name   string
		in     string
		want   string
		wantOK bool
	}{
		{"empty", "", "", false},
		{"bare_hyphen", "-", "", true},
		{"joiner_prefix_only", "\u200c\u200d-", "", true},
		{"space_hyphen", "foo -", "foo", true},
		{"space_zwnj_hyphen", "foo \u200c-", "foo", true},
		{"space_zwj_hyphen", "foo \u200d-", "foo", true},
		{"space_multi_joiner_hyphen", "foo \u200c\u200d-", "foo", true},
		{"multiple_spaces_before_joiner_hyphen", "foo   \u200c-", "foo", true},
		{"word_attached_hyphen", "foo-", "foo-", false},
		{"word_attached_joiner_hyphen", "foo\u200c-", "foo\u200c-", false},
		{"non_hyphen_suffix", "foo bar", "foo bar", false},
	} {
		got, ok := stripTrailingJoinerNegToken(tc.in)
		if got != tc.want || ok != tc.wantOK {
			t.Errorf("%s: stripTrailingJoinerNegToken(%q) = (%q, %v), want (%q, %v)", tc.name, tc.in, got, ok, tc.want, tc.wantOK)
		}
	}

	// Trailing joiner-prefixed negation tokens must be dropped consistently with
	// mid-query occurrences instead of collapsing into a literal positive "-" token.
	for _, tc := range []struct {
		name string
		raw  string
		want string
	}{
		{"trailing_zwnj_neg", "foo \u200c-\u200c", "foo"},
		{"trailing_zwj_neg", "foo \u200d-\u200c", "foo"},
		{"trailing_multi_joiner_neg", "foo \u200c\u200d-\u200d", "foo"},
		{"chained_joiner_prefixed_negs", "foo \u200c-\u200c \u200d-\u200d", "foo"},
		{"trailing_spaces_after_joiner_neg", "foo \u200c-\u200c   ", "foo"},
		{"invalid_utf8_after_joiner_neg", "foo \u200c-\u200c\xff", "foo"},
		{"bare_word_preserved_before_joiner_neg", "foo - \u200c-\u200c", "foo -"},
		{"unclosed_leading_joiner_hyphen_stays_literal", "foo \u200c-", "foo \u200c-"},
		{"chained_second_only_dropped", "foo \u200c- \u200d-\u200c", "foo \u200c-"},
		{"word_attached_joiner_hyphen_preserved", "foo\u200c-\u200c", "foo\u200c-"},
	} {
		if got := normalizeQuery(tc.raw); got != tc.want {
			t.Errorf("%s: normalizeQuery(%q) = %q, want %q", tc.name, tc.raw, got, tc.want)
		}
	}

	// parseMatchTokens and MatchItem must match mid-query vs trailing behavior.
	for _, q := range []string{
		"foo \u200c-\u200c",
		"foo \u200d-\u200c",
		"foo \u200c\u200d-\u200d",
		"foo \u200c-\u200c \u200d-\u200d",
		"foo \u200c-\u200c\xff",
	} {
		pos, neg := parseMatchTokens(q)
		if !slices.Equal(pos, []string{"foo"}) || len(neg) != 0 {
			t.Errorf("parseMatchTokens(%q) = (pos=%v, neg=%v), want ([foo], [])", q, pos, neg)
		}
		if !MatchItem([]string{"foo"}, q) {
			t.Errorf("MatchItem([foo], %q) = false, want true", q)
		}
	}

	// Truncation boundary right after joiner-prefixed "-" followed by joiner suffix.
	prefix := strings.Repeat("a", MaxQueryBytes-5)
	if got := normalizeQuery(prefix + " \u200c-\u200c"); got != prefix {
		t.Fatalf("truncated joiner-prefixed neg: len=%d, want %d", len(got), len(prefix))
	}
	if got := normalizeQuery(prefix + " \u200c-\u200d\xff"); got != prefix {
		t.Fatalf("truncated joiner-prefixed neg+invalid: len=%d, want %d", len(got), len(prefix))
	}
	// Word-attached variant truncated right after "-" must keep the word and hyphen.
	attachedPrefix := strings.Repeat("b", MaxQueryBytes-4)
	wantAttached := attachedPrefix + "\u200c-"
	if got := normalizeQuery(wantAttached + "\u200c"); got != wantAttached {
		t.Fatalf("truncated word-attached joiner hyphen = %q (len %d), want %q (len %d)", got, len(got), wantAttached, len(wantAttached))
	}
	if !utf8.ValidString(normalizeQuery(prefix + " \u200c-\u200c\xff")) {
		t.Fatal("normalized output must remain valid UTF-8")
	}
}

func TestSearchR151_TruncateUTF8AndTokenizeUnicodeEdges(t *testing.T) {
	t.Parallel()

	// truncateUTF8Bytes edge cases: non-positive maxBytes and splitting 2-, 3-, 4-byte runes.
	if got := truncateUTF8Bytes("abc", 0); got != "abc" {
		t.Fatalf("truncateUTF8Bytes(max=0) = %q, want abc", got)
	}
	if got := truncateUTF8Bytes("abc", -5); got != "abc" {
		t.Fatalf("truncateUTF8Bytes(max=-5) = %q, want abc", got)
	}
	for _, tc := range []struct {
		name string
		s    string
		max  int
		want string
	}{
		{"split_2byte", "a\u00e9b", 2, "a"},
		{"fit_2byte", "a\u00e9b", 3, "a\u00e9"},
		{"split_3byte_b1", "a\u20acb", 2, "a"},
		{"split_3byte_b2", "a\u20acb", 3, "a"},
		{"fit_3byte", "a\u20acb", 4, "a\u20ac"},
		{"split_4byte_b1", "a\U0001f4d6b", 2, "a"},
		{"split_4byte_b2", "a\U0001f4d6b", 3, "a"},
		{"split_4byte_b3", "a\U0001f4d6b", 4, "a"},
		{"fit_4byte", "a\U0001f4d6b", 5, "a\U0001f4d6"},
	} {
		got := truncateUTF8Bytes(tc.s, tc.max)
		if got != tc.want || !utf8.ValidString(got) {
			t.Errorf("%s: truncateUTF8Bytes(%q, %d) = %q (valid=%v), want %q", tc.name, tc.s, tc.max, got, utf8.ValidString(got), tc.want)
		}
	}

	// Tokenize strips leading combining marks, keeps trailing combining marks,
	// preserves Unicode digits, and preserves distinct i vs i+combining-dot-above
	// under Go's rune-wise strings.ToLower.
	toks := Tokenize("\u0301cafe cafe\u0301 \u0661\u0662 \uff11\uff12 \u0130stanbul i\u0307stanbul \u0130STANBUL")
	wantToks := []string{"cafe", "cafe\u0301", "\u0661\u0662", "\uff11\uff12", "istanbul", "i\u0307stanbul"}
	if !slices.Equal(toks, wantToks) {
		t.Fatalf("Tokenize unicode edges = %v, want %v", toks, wantToks)
	}
}

func TestSearchR151_EngineDefensiveCloneOverwriteAndConcurrentRace(t *testing.T) {
	t.Parallel()

	eng := NewSearchEngine()
	fields := []string{"InitialTitle", "Catalog"}
	eng.Upsert("doc-1", fields)

	// Mutating caller slice after Upsert must not affect indexed data.
	fields[0] = "MutatedTitle"
	if got := eng.Search("initialtitle"); !slices.Equal(got, []string{"doc-1"}) {
		t.Fatalf("caller mutation leaked into index: %v", got)
	}
	if got := eng.Search("mutatedtitle"); len(got) != 0 {
		t.Fatalf("unexpected match on mutated caller value: %v", got)
	}

	// Overwriting an existing document replaces its old terms cleanly.
	eng.Upsert("doc-1", []string{"ReplacementTitle", "Catalog"})
	if got := eng.Search("initialtitle"); len(got) != 0 {
		t.Fatalf("old term still matched after overwrite: %v", got)
	}
	if got := eng.Search("replacementtitle \u200c-\u200c"); !slices.Equal(got, []string{"doc-1"}) {
		t.Fatalf("new term with trailing joiner-prefixed neg = %v, want [doc-1]", got)
	}

	// Concurrent stress test exercising joiner-prefixed negation tails,
	// caller slice mutation, Upsert overwrites, and Delete.
	prefix := strings.Repeat("a", MaxQueryBytes-5)
	queries := []string{
		prefix + " \u200c-\u200c",
		"catalog \u200c-\u200c \u200d-\u200d",
		"catalog \u200c-\u200c\xff",
		"catalog \u200c-",
		"replacementtitle -absent",
	}
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 50 {
				local := []string{prefix, "catalog", fmt.Sprintf("tag-%d", id)}
				docID := fmt.Sprintf("r151-%d-%d", id, i%3)
				eng.Upsert(docID, local)
				local[1] = "corrupted"
				res := eng.Search(queries[i%len(queries)])
				if !slices.IsSorted(res) {
					t.Errorf("unsorted search results: %v", res)
					return
				}
				if i%7 == 0 {
					eng.Delete(docID)
				}
				_ = normalizeQuery(queries[i%len(queries)])
			}
		}(g)
	}
	wg.Wait()
}

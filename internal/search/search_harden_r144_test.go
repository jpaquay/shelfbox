package search

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

func TestSearchR144_JoinerTailTruncationAndMiddleJoinerTokens(t *testing.T) {
	t.Parallel()

	// Exercise startsWithJoinerOnlyTail returning false when a word char follows a joiner,
	// and returning true when a query separator (ZWSP/Zl/Zp/tab) follows a joiner.
	for _, tc := range []struct {
		tail string
		want bool
	}{
		{"\u200c", true},
		{"\u200d\u200c", true},
		{"\u200c\u200bword", true},
		{"\u200c\u2028word", true},
		{"\u200c\u2029word", true},
		{"\u200c\tword", true},
		{"\u200cword", false},
		{"\u200d\u200cword", false},
		{"word", false},
		{"\u200b\u200c", false},
	} {
		if got := startsWithJoinerOnlyTail(tc.tail); got != tc.want {
			t.Fatalf("startsWithJoinerOnlyTail(%q) = %v, want %v", tc.tail, got, tc.want)
		}
	}

	// Non-joiner-only tail split at MaxQueryBytes keeps trailing hyphen while separator-terminated joiner tail drops it.
	prefix := strings.Repeat("a", MaxQueryBytes-2)
	if got := normalizeQuery(prefix + " -\u200cword"); got != prefix+" -" {
		t.Fatalf("word-after-joiner tail got suffix %q, want %q", got[len(got)-4:], " -")
	}
	if got := normalizeQuery(prefix + " -\u200c\u200bword"); got != prefix {
		t.Fatalf("sep-after-joiner tail len=%d, want %d", len(got), len(prefix))
	}

	// ZWSP separator before trailing joiner negation split at MaxQueryBytes drops the dangling "-".
	zwspPrefix := strings.Repeat("a", MaxQueryBytes-4)
	if got := normalizeQuery(zwspPrefix + "\u200b-\u200c"); got != zwspPrefix {
		t.Fatalf("zwsp-delimited split joiner negation len=%d, want %d", len(got), len(zwspPrefix))
	}

	// Standalone joiner-only tokens in the middle of a query are skipped cleanly (line t == "")
	// and do not consume the MaxQueryTokens budget.
	pos, neg := parseMatchTokens("alpha \u200c \u200d\u200c beta")
	if !slices.Equal(pos, []string{"alpha", "beta"}) || len(neg) != 0 {
		t.Fatalf("middle joiner-only tokens = (pos=%v neg=%v), want ([alpha beta], [])", pos, neg)
	}
	var budget strings.Builder
	for i := 0; i < MaxQueryTokens; i++ {
		if i%2 == 0 {
			budget.WriteString("\u200c\u200d -\u200c\u200d- ")
		}
		fmt.Fprintf(&budget, "k%02d ", i)
	}
	posBudget, negBudget := parseMatchTokens(budget.String())
	if len(posBudget) != MaxQueryTokens || len(negBudget) != 0 {
		t.Fatalf("budget after joiner noise: pos=%d neg=%d, want %d and 0", len(posBudget), len(negBudget), MaxQueryTokens)
	}

	// Chained trailing joiner-only negations, joiner+invalid-UTF8 tail, and long leading Cf run.
	if got := normalizeQuery("foo -\u200c -\u200d"); got != "foo" {
		t.Fatalf("chained trailing joiner negations = %q, want foo", got)
	}
	if got := normalizeQuery("foo -\u200c\xff"); got != "foo" {
		t.Fatalf("joiner+invalid-UTF8 tail = %q, want foo", got)
	}
	if got := normalizeQuery("\u200c-\u200d"); got != "" {
		t.Fatalf("joiner-wrapped hyphen = %q, want empty", got)
	}
	if got := normalizeQuery(strings.Repeat("\u200b", 300) + "target"); got != "target" {
		t.Fatalf("long leading Cf run = %q, want target", got)
	}
}

func TestSearchR144_UTF8FourByteBoundaryLiteralFFFDAndCaseFold(t *testing.T) {
	t.Parallel()

	// truncateUTF8Bytes boundary matrix.
	if got := truncateUTF8Bytes("abc", 0); got != "abc" {
		t.Fatalf("truncateUTF8Bytes(0) = %q, want abc", got)
	}
	if got := truncateUTF8Bytes("abc", -5); got != "abc" {
		t.Fatalf("truncateUTF8Bytes(-5) = %q, want abc", got)
	}
	if got := truncateUTF8Bytes("abc", 10); got != "abc" {
		t.Fatalf("truncateUTF8Bytes(10) = %q, want abc", got)
	}
	if got := truncateUTF8Bytes("\xff\xff\xff", 2); got != "" {
		t.Fatalf("truncateUTF8Bytes(invalid) = %q, want empty", got)
	}

	// 4-byte UTF-8 rune right at MaxQueryBytes.
	emoji := "\U0001f4da"
	exact4 := strings.Repeat("x", MaxQueryBytes-4) + emoji
	if got := normalizeQuery(exact4); got != exact4 || len(got) != MaxQueryBytes || !utf8.ValidString(got) {
		t.Fatalf("exact4 len=%d valid=%v", len(got), utf8.ValidString(got))
	}
	for _, prefLen := range []int{MaxQueryBytes - 3, MaxQueryBytes - 2, MaxQueryBytes - 1} {
		split4 := strings.Repeat("x", prefLen) + emoji
		if got := normalizeQuery(split4); len(got) != prefLen || !utf8.ValidString(got) || strings.ContainsRune(got, utf8.RuneError) {
			t.Fatalf("split4 prefLen=%d got len=%d valid=%v", prefLen, len(got), utf8.ValidString(got))
		}
	}

	// Literal valid 3-byte U+FFFD is preserved both at start and exact MaxQueryBytes boundary.
	fffd := "\ufffd"
	if got := normalizeQuery(fffd + "book"); got != fffd+"book" {
		t.Fatalf("leading literal U+FFFD dropped: %q", got)
	}
	exactFFFD := strings.Repeat("x", MaxQueryBytes-3) + fffd
	if got := normalizeQuery(exactFFFD); got != exactFFFD || len(got) != MaxQueryBytes {
		t.Fatalf("exact literal U+FFFD len=%d, want %d", len(got), MaxQueryBytes)
	}

	// All separator classes map to spaces; leading combining marks trimmed while trailing preserved.
	mixed := "a\x00b\u0085c\u2028d\u2029e\u200ef\u202eg\ufeffh"
	if got := normalizeQuery(mixed); got != "a b c d e f g h" {
		t.Fatalf("mixed separators = %q", got)
	}
	if got := Tokenize("\u0301leading trailing\u0301 \U00020000"); !slices.Equal(got, []string{"leading", "trailing\u0301", "\U00020000"}) {
		t.Fatalf("Tokenize combining/non-BMP = %v", got)
	}

	// Multi-byte rune case folding (Turkish dotted capital İ -> ASCII i under Go simple lowercasing).
	if got := Tokenize("\u0130STANBUL"); !slices.Equal(got, []string{"istanbul"}) {
		t.Fatalf("Tokenize Turkish I-dot = %v", got)
	}
	if !MatchItem([]string{"\u0130STANBUL"}, "istanbul") {
		t.Fatal("MatchItem failed on Turkish I-dot fold")
	}

	// Multi-hyphen negation edges and cross-field substring match.
	pos, neg := parseMatchTokens("a\u200c-b -- --- -\u200c-\u200d- --bar -\u200c-baz")
	if !slices.Equal(pos, []string{"a\u200c-b"}) || !slices.Equal(neg, []string{"-bar", "-baz"}) {
		t.Fatalf("multi-hyphen parse = (pos=%v neg=%v)", pos, neg)
	}
	if !MatchItem([]string{"alpha", "beta"}, "alpha beta") {
		t.Fatal("cross-field MatchItem should match joined text")
	}
	if MatchItem([]string{"alpha", "beta"}, "alpha -beta") {
		t.Fatal("negative token should exclude item")
	}
}

func TestSearchR144_EngineOverwriteAndConcurrentRace(t *testing.T) {
	t.Parallel()

	eng := NewSearchEngine()
	eng.Upsert("doc-nil", nil)
	eng.Upsert("doc-empty", []string{})
	if eng.Count() != 2 {
		t.Fatalf("Count = %d, want 2", eng.Count())
	}
	if got := eng.Search(""); !slices.Equal(got, []string{"doc-empty", "doc-nil"}) {
		t.Fatalf("Search(empty) = %v", got)
	}
	if got := eng.Search("term"); len(got) != 0 {
		t.Fatalf("Search(term) on empty docs = %v", got)
	}

	// Overwrite drops previously indexed token; deleting missing key is a no-op.
	orig := []string{"oldtoken", "common"}
	eng.Upsert("doc-1", orig)
	orig[0] = "caller-mutated"
	if got := eng.Search("oldtoken"); !slices.Equal(got, []string{"doc-1"}) {
		t.Fatalf("Search(oldtoken) = %v, want [doc-1]", got)
	}
	eng.Upsert("doc-1", []string{"newtoken", "common"})
	if got := eng.Search("oldtoken"); len(got) != 0 {
		t.Fatalf("overwritten oldtoken still matched: %v", got)
	}
	if got := eng.Search("newtoken"); !slices.Equal(got, []string{"doc-1"}) {
		t.Fatalf("Search(newtoken) = %v, want [doc-1]", got)
	}
	eng.Delete("does-not-exist")
	if eng.Count() != 3 {
		t.Fatalf("Count after missing Delete = %d, want 3", eng.Count())
	}

	// Clear and re-populate cleanly.
	eng.Clear()
	eng.Clear()
	if eng.Count() != 0 {
		t.Fatalf("Count after double Clear = %d, want 0", eng.Count())
	}
	eng.Upsert("doc-2", []string{"reborn", "r144"})
	if got := eng.Search("reborn"); !slices.Equal(got, []string{"doc-2"}) {
		t.Fatalf("Search after re-upsert = %v, want [doc-2]", got)
	}

	// High-contention concurrent race across 10 goroutines.
	var wg sync.WaitGroup
	queries := []string{
		"r144 -\u200c\u200d- -missing",
		strings.Repeat("a", MaxQueryBytes-2) + " -\u200cword",
		strings.Repeat("x", MaxQueryBytes-3) + "\U0001f4da",
		"\u0130STANBUL \u200c \u200d",
		"\ufffdbook",
	}
	for g := 0; g < 10; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				key := fmt.Sprintf("k-%d-%d", id, i%5)
				if i%3 == 0 {
					eng.Upsert(key, []string{"r144", "\u0130STANBUL", fmt.Sprintf("g%d", id)})
				} else if i%7 == 0 {
					eng.Delete(key)
				} else if i%29 == 0 {
					eng.Clear()
				}
				res := eng.Search(queries[i%len(queries)])
				if !slices.IsSorted(res) {
					t.Errorf("unsorted Search result: %v", res)
					return
				}
				_ = eng.Count()
				_ = Tokenize(queries[i%len(queries)])
			}
		}(g)
	}
	wg.Wait()
}

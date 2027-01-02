package search

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestSearchR131_JoinerSeparatorsTruncationAndBudgets(t *testing.T) {
	t.Parallel()

	// Middle joiner-only token is skipped cleanly without polluting posTokens or negTokens.
	pos, neg := parseMatchTokens("alpha \u200c\u200d -beta \u200d gamma")
	if !slices.Equal(pos, []string{"alpha", "gamma"}) || !slices.Equal(neg, []string{"beta"}) {
		t.Fatalf("parseMatchTokens(middle joiners) = (pos=%v neg=%v), want ([alpha gamma], [beta])", pos, neg)
	}

	// Leading/trailing joiners around hyphens and pure separator tokens.
	pos2, neg2 := parseMatchTokens("\u200c-\u200d --- -\u200c-\u200d- \u200c-drop\u200d -\u200c-\u200ckeep")
	if len(pos2) != 0 || !slices.Equal(neg2, []string{"drop", "-\u200ckeep"}) {
		t.Fatalf("parseMatchTokens(joiner hyphens) = (pos=%v neg=%v), want ([], [drop -\\u200ckeep])", pos2, neg2)
	}

	// Joiner + space-only query normalizes to empty string.
	if got := normalizeQuery("\u200c \u200d\u200b\ufeff"); got != "" {
		t.Fatalf("normalizeQuery(joiners/spaces) = %q, want empty", got)
	}

	// Leading separators/invalid UTF-8 exceeding MaxQueryBytes are skipped BEFORE truncation.
	leadingNoise := strings.Repeat(" \u202e\x80", MaxQueryBytes)
	if got := normalizeQuery(leadingNoise + "shelfbox"); got != "shelfbox" {
		t.Fatalf("normalizeQuery(leading noise > MaxQueryBytes) = %q, want %q", got, "shelfbox")
	}

	// Exact MaxQueryBytes boundary with 3-byte UTF-8 rune (U+20AC).
	exact3 := strings.Repeat("a", MaxQueryBytes-3) + "\u20ac"
	if got := normalizeQuery(exact3); got != exact3 || len(got) != MaxQueryBytes {
		t.Fatalf("normalizeQuery(exact 256 with 3-byte rune) len=%d, want %d", len(got), MaxQueryBytes)
	}
	split3 := strings.Repeat("a", MaxQueryBytes-2) + "\u20ac"
	if got := normalizeQuery(split3); len(got) != MaxQueryBytes-2 || strings.ContainsRune(got, '\ufffd') {
		t.Fatalf("normalizeQuery(split 3-byte rune) = (len=%d %q), want len=%d with no replacement rune", len(got), got, MaxQueryBytes-2)
	}

	// Bidi override format chars split tokens while interior ZWNJ/ZWJ stays intact.
	if got := normalizeQuery("ab\u202ecd\u200bef\u200cgh"); got != "ab cd ef\u200cgh" {
		t.Fatalf("normalizeQuery(bidi + ZWNJ) = %q, want %q", got, "ab cd ef\u200cgh")
	}

	// Duplicate negative tokens must not consume MaxQueryTokens budget.
	negParts := make([]string, 0, MaxQueryTokens+6)
	for i := 0; i < 6; i++ {
		negParts = append(negParts, "-dup")
	}
	for i := 1; i < MaxQueryTokens; i++ {
		negParts = append(negParts, fmt.Sprintf("-n%d", i))
	}
	negParts = append(negParts, "-overflow")
	pNeg, nNeg := parseMatchTokens(strings.Join(negParts, " "))
	if len(pNeg) != 0 || len(nNeg) != MaxQueryTokens {
		t.Fatalf("deduped negative budget = (pos=%d neg=%d), want (0, %d)", len(pNeg), len(nNeg), MaxQueryTokens)
	}
	if nNeg[len(nNeg)-1] != fmt.Sprintf("n%d", MaxQueryTokens-1) {
		t.Fatalf("last neg token = %q, want n%d", nNeg[len(nNeg)-1], MaxQueryTokens-1)
	}

	// Mixed positive and negative tokens with interspersed duplicates share MaxQueryTokens budget cleanly.
	mixed := []string{"p0", "p0", "-x0", "-x0"}
	for i := 1; i < MaxQueryTokens/2; i++ {
		mixed = append(mixed, fmt.Sprintf("p%d", i), fmt.Sprintf("-x%d", i))
	}
	mixed = append(mixed, "extra-over-cap", "-neg-over-cap")
	pm, nm := parseMatchTokens(strings.Join(mixed, " "))
	if len(pm)+len(nm) != MaxQueryTokens {
		t.Fatalf("mixed budget total = %d (pos=%v neg=%v), want %d", len(pm)+len(nm), pm, nm, MaxQueryTokens)
	}

	// Tokenize edge cases: punctuation-only, duplicate-heavy budget, Turkish dotted I, combining marks.
	if got := Tokenize("!!! --- ... \u200c\u200d"); got != nil {
		t.Fatalf("Tokenize(punctuation only) = %v, want nil", got)
	}
	tokParts := make([]string, 0, MaxQueryTokens+5)
	for i := 0; i < 6; i++ {
		tokParts = append(tokParts, "Same")
	}
	for i := 1; i < MaxQueryTokens; i++ {
		tokParts = append(tokParts, fmt.Sprintf("t%d", i))
	}
	if got := Tokenize(strings.Join(tokParts, " ")); len(got) != MaxQueryTokens {
		t.Fatalf("Tokenize(deduped budget) len=%d, want %d", len(got), MaxQueryTokens)
	}
	if got := Tokenize("\u0130stanbul \u0301cafe\u0301"); !slices.Equal(got, []string{"istanbul", "cafe\u0301"}) {
		t.Fatalf("Tokenize(Turkish I + marks) = %v, want [istanbul cafe\\u0301]", got)
	}
}

func TestSearchR131_EngineMutationIsolationAndConcurrentRace(t *testing.T) {
	t.Parallel()

	eng := NewSearchEngine()
	if got := eng.Search("absent"); got != nil {
		t.Fatalf("empty Search(absent) = %#v, want nil", got)
	}

	// Replacing a document with nil fields clears old searchable tokens cleanly.
	eng.Upsert("doc-a", []string{"alpha", "r131"})
	if got := eng.Search("alpha"); !slices.Equal(got, []string{"doc-a"}) {
		t.Fatalf("Search(alpha) before replace = %v, want [doc-a]", got)
	}
	eng.Upsert("doc-a", nil)
	if got := eng.Search("alpha"); got != nil {
		t.Fatalf("Search(alpha) after nil replace = %v, want nil", got)
	}
	if got := eng.Search("-alpha"); !slices.Equal(got, []string{"doc-a"}) {
		t.Fatalf("Search(-alpha) after nil replace = %v, want [doc-a]", got)
	}

	// Mutating returned search slice must not affect subsequent searches.
	eng.Upsert("doc-a", []string{"alpha", "r131"})
	eng.Upsert("doc-b", []string{"beta", "r131"})
	first := eng.Search("r131")
	if !slices.Equal(first, []string{"doc-a", "doc-b"}) {
		t.Fatalf("first Search(r131) = %v, want [doc-a doc-b]", first)
	}
	first[0] = "tampered"
	second := eng.Search("r131")
	if !slices.Equal(second, []string{"doc-a", "doc-b"}) {
		t.Fatalf("second Search(r131) = %v, want [doc-a doc-b]", second)
	}

	// Concurrent Upsert/Search/Delete/Count/Clear with joiner/bidi/negative queries under -race.
	queries := []string{
		"alpha \u200c\u200d -beta",
		"\u200c-\u200d --- -\u200c-\u200d-",
		"ab\u202ecd\u200bef\u200cgh",
		"-dup -dup -alpha",
		"",
	}
	var wg sync.WaitGroup
	errCh := make(chan error, 16)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 60; i++ {
				docID := fmt.Sprintf("r131-%d-%d", id, i%6)
				fields := []string{"alpha", fmt.Sprintf("tag-%d", id), "r131"}
				eng.Upsert(docID, fields)
				fields[0] = "mutated"
				if i%7 == 0 {
					eng.Upsert(docID, nil)
				}
				q := queries[i%len(queries)]
				res := eng.Search(q)
				if !slices.IsSorted(res) {
					errCh <- fmt.Errorf("unsorted search results for %q: %v", q, res)
					return
				}
				_ = Tokenize(q)
				if i%5 == 0 {
					eng.Delete(docID)
				}
				if i%12 == 0 {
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

package search

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestSearchR126_UnicodeNormalizationAndMatchTokenEdges(t *testing.T) {
	t.Parallel()

	// Unicode casing and combining-mark edges in Tokenize.
	if got := Tokenize("\u212aelvin \u00df \u03a3 \u0301e\u0301"); !slices.Equal(got, []string{"kelvin", "\u00df", "\u03c3", "e\u0301"}) {
		t.Fatalf("Tokenize(unicode casing/marks) = %v, want [kelvin ß σ e\\u0301]", got)
	}

	// Format/separator characters (BOM, NEL, Zl, Zp) act as separators cleanly.
	if got := Tokenize("\ufeffalpha\u0085beta\u2028gamma\u2029delta"); !slices.Equal(got, []string{"alpha", "beta", "gamma", "delta"}) {
		t.Fatalf("Tokenize(separators) = %v, want [alpha beta gamma delta]", got)
	}

	// Trailing joiner after space followed by invalid UTF-8 strips trailing space cleanly.
	if got := normalizeQuery("alpha \u200c\x80"); got != "alpha" {
		t.Fatalf("normalizeQuery(trailing joiner + invalid utf8) = %q, want %q", got, "alpha")
	}

	// Pure invalid continuation bytes exceeding MaxQueryBytes truncate cleanly to empty string.
	if got := normalizeQuery(strings.Repeat("\x80", MaxQueryBytes+32)); got != "" {
		t.Fatalf("normalizeQuery(invalid bytes) = %q, want empty", got)
	}

	// Duplicate positive tokens must not consume MaxQueryTokens budget.
	dupParts := make([]string, 0, MaxQueryTokens+5)
	for i := 0; i < 6; i++ {
		dupParts = append(dupParts, "repeat")
	}
	for i := 1; i < MaxQueryTokens; i++ {
		dupParts = append(dupParts, fmt.Sprintf("u%d", i))
	}
	posDup, negDup := parseMatchTokens(strings.Join(dupParts, " "))
	if len(posDup) != MaxQueryTokens || len(negDup) != 0 {
		t.Fatalf("deduped budget = (pos=%d neg=%d), want (%d, 0)", len(posDup), len(negDup), MaxQueryTokens)
	}
	if posDup[len(posDup)-1] != fmt.Sprintf("u%d", MaxQueryTokens-1) {
		t.Fatalf("last token = %q, want u%d", posDup[len(posDup)-1], MaxQueryTokens-1)
	}

	// Contradicting positive and negative token always evaluates to false.
	if MatchItem([]string{"alpha", "beta"}, "alpha -alpha") {
		t.Fatal("MatchItem(alpha -alpha) = true on matching field, want false")
	}
	if MatchItem(nil, "alpha -alpha") {
		t.Fatal("MatchItem(nil, alpha -alpha) = true, want false")
	}

	// Double-hyphen negation excludes literal "-draft" without excluding plain "draft".
	if !MatchItem([]string{"final draft"}, "--draft") {
		t.Fatal("MatchItem(final draft, --draft) = false, want true")
	}
	if MatchItem([]string{"final -draft"}, "--draft") {
		t.Fatal("MatchItem(final -draft, --draft) = true, want false")
	}

	// Non-ASCII space between '-' and word splits into two positive tokens.
	posSplit, negSplit := parseMatchTokens("-\u00a0alpha")
	if !slices.Equal(posSplit, []string{"-", "alpha"}) || len(negSplit) != 0 {
		t.Fatalf("parseMatchTokens(-\\u00a0alpha) = (pos=%v neg=%v), want ([- alpha], [])", posSplit, negSplit)
	}

	// Interior joiner inside negative token is preserved while outer joiners are trimmed.
	posJoin, negJoin := parseMatchTokens("-\u200ca\u200cb\u200d -a\u200cb")
	if len(posJoin) != 0 || !slices.Equal(negJoin, []string{"a\u200cb"}) {
		t.Fatalf("parseMatchTokens(negative interior joiner) = (pos=%v neg=%v), want ([], [a\\u200cb])", posJoin, negJoin)
	}

	// Cross-field join boundary matching and nil fields behavior.
	var zeroQ Query
	if !MatchItem(nil, zeroQ.Text) {
		t.Fatal("MatchItem(nil, empty) = false, want true")
	}
	if !MatchItem(nil, "-absent") {
		t.Fatal("MatchItem(nil, -absent) = false, want true")
	}
	if MatchItem(nil, "needed") {
		t.Fatal("MatchItem(nil, needed) = true, want false")
	}
	if !MatchItem([]string{"foo", "bar"}, "o b") {
		t.Fatal("MatchItem cross-field boundary failed, want true")
	}
}

func TestSearchR126_ZeroValueAndNilEngineConcurrentRace(t *testing.T) {
	t.Parallel()

	// Nil receiver safety.
	var nilEng *SearchEngine
	nilEng.Upsert("id1", []string{"alpha"})
	nilEng.Delete("id1")
	nilEng.Clear()
	if got := nilEng.Search("alpha"); got != nil {
		t.Fatalf("nil Search = %v, want nil", got)
	}
	if got := nilEng.Count(); got != 0 {
		t.Fatalf("nil Count = %d, want 0", got)
	}

	// Zero-value SearchEngine safety (not created via NewSearchEngine).
	var zeroEng SearchEngine
	if got := zeroEng.Search(""); got == nil || len(got) != 0 {
		t.Fatalf("zero Search('') = %#v, want non-nil empty slice", got)
	}
	zeroEng.Upsert("", []string{"ignored"})
	if got := zeroEng.Count(); got != 0 {
		t.Fatalf("Count after empty-id Upsert = %d, want 0", got)
	}
	srcFields := []string{"alpha", "r126"}
	zeroEng.Upsert("doc-1", srcFields)
	srcFields[0] = "mutated"
	if got := zeroEng.Search("alpha"); !slices.Equal(got, []string{"doc-1"}) {
		t.Fatalf("defensive copy broken: Search('alpha') = %v, want [doc-1]", got)
	}

	// Concurrent stress across zero-value and initialized engines under -race.
	initEng := NewSearchEngine()
	engines := []*SearchEngine{&zeroEng, initEng}
	queries := []string{
		"",
		"alpha -mutated",
		"-\u00a0alpha",
		"--draft r126",
		"\ufeffalpha\u0085r126",
		"alpha -alpha",
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 16)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 60; i++ {
				eng := engines[(id+i)%len(engines)]
				docID := fmt.Sprintf("r126-%d-%d", id, i%5)
				fields := []string{"alpha", "r126", fmt.Sprintf("worker-%d", id)}
				eng.Upsert(docID, fields)
				fields[0] = "mutated"
				eng.Upsert("", fields)

				q := queries[i%len(queries)]
				_ = Tokenize(q)
				if q == "alpha -alpha" && MatchItem(fields, q) {
					errCh <- fmt.Errorf("contradictory query %q matched", q)
					return
				}
				res := eng.Search(q)
				if !slices.IsSorted(res) {
					errCh <- fmt.Errorf("unsorted results for %q: %v", q, res)
					return
				}
				if i%4 == 0 {
					eng.Delete(docID)
				}
				if i%15 == 0 {
					_ = eng.Count()
				}
				if id == 0 && i == 25 {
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

	for _, eng := range engines {
		eng.Clear()
		if got := eng.Count(); got != 0 {
			t.Fatalf("Count after Clear = %d, want 0", got)
		}
	}
}

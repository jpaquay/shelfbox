package search

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

func TestSearchR117_NormalizeAndBoundaryTruncationEdgeCases(t *testing.T) {
	t.Parallel()

	// Leading invalid UTF-8 bytes are skipped without consuming MaxQueryBytes budget.
	leadingInvalid := "\xff\xfe\xfd" + strings.Repeat("a", MaxQueryBytes)
	norm := normalizeQuery(leadingInvalid)
	if len(norm) != MaxQueryBytes || !utf8.ValidString(norm) {
		t.Fatalf("normalizeQuery(leadingInvalid) = len %d valid=%v, want len %d", len(norm), utf8.ValidString(norm), MaxQueryBytes)
	}

	// Interior control, line/paragraph separator, and non-joiner format runes become spaces;
	// interior ZWNJ/ZWJ remain intact and trailing ZWNJ/ZWJ are stripped.
	raw := "\u200b\u200calpha\u200dbeta\u2028gamma\u2029delta\u0085epsilon\u0007zeta\u200c\u200d"
	gotNorm := normalizeQuery(raw)
	wantNorm := "alpha\u200dbeta gamma delta epsilon zeta"
	if gotNorm != wantNorm {
		t.Fatalf("normalizeQuery(separators) = %q, want %q", gotNorm, wantNorm)
	}

	// Multi-byte rune straddling MaxQueryBytes is cleanly trimmed without producing invalid UTF-8.
	straddle := strings.Repeat("k", MaxQueryBytes-1) + "\u00e9" + "tail"
	gotStraddle := normalizeQuery(straddle)
	if len(gotStraddle) != MaxQueryBytes-1 || !utf8.ValidString(gotStraddle) {
		t.Fatalf("normalizeQuery(straddle) = len %d valid=%v, want len %d", len(gotStraddle), utf8.ValidString(gotStraddle), MaxQueryBytes-1)
	}

	// Separator-only, invalid-UTF-8-only, and joiner-only inputs collapse to empty query.
	for _, empty := range []string{"", "   ", "\t\n\r", "\xff\xfe", "\u200b\u200c\u200d", "\u2028\u2029\u0085"} {
		if got := normalizeQuery(empty); got != "" {
			t.Errorf("normalizeQuery(%q) = %q, want empty", empty, got)
		}
		if toks := Tokenize(empty); toks != nil {
			t.Errorf("Tokenize(%q) = %v, want nil", empty, toks)
		}
		pos, neg := parseMatchTokens(empty)
		if pos != nil || neg != nil {
			t.Errorf("parseMatchTokens(%q) = (%v, %v), want (nil, nil)", empty, pos, neg)
		}
		if !MatchItem([]string{"any", "item"}, empty) {
			t.Errorf("MatchItem(non-empty, %q) = false, want true", empty)
		}
	}
}

func TestSearchR117_ParseMatchTokensNegationAndBudgetIsolation(t *testing.T) {
	t.Parallel()

	// Pure hyphen/joiner negations must neither exclude items nor eat MaxQueryTokens budget.
	// 6 repetitions = 24 noise tokens (> MaxQueryTokens) while staying within MaxQueryBytes.
	noise := strings.Repeat("-- --- -\u200c-\u200d- \u200c-\u200c ", 6)
	q := noise + "catalog -archived"
	pos, neg := parseMatchTokens(q)
	if !slices.Equal(pos, []string{"catalog"}) || !slices.Equal(neg, []string{"archived"}) {
		t.Fatalf("parseMatchTokens(noise) = (pos=%v, neg=%v), want ([catalog], [archived])", pos, neg)
	}
	if !MatchItem([]string{"catalog", "shelf"}, q) {
		t.Fatal("expected MatchItem to ignore pure hyphen/joiner noise negations")
	}
	if MatchItem([]string{"catalog", "archived"}, q) {
		t.Fatal("expected MatchItem to exclude archived item")
	}

	// Negative-only vs positive-only against nil/empty fields and contradictory terms.
	if !MatchItem(nil, "-excluded") {
		t.Fatal("MatchItem(nil, -excluded) = false, want true")
	}
	if !MatchItem([]string{}, "-excluded") {
		t.Fatal("MatchItem(empty, -excluded) = false, want true")
	}
	if MatchItem(nil, "required") {
		t.Fatal("MatchItem(nil, required) = true, want false")
	}
	if MatchItem([]string{"alpha", "beta"}, "alpha -ALPHA") {
		t.Fatal("MatchItem contradictory query = true, want false")
	}

	// Duplicate positive and negative tokens collapse independently so trailing valid terms survive.
	// 8 repetitions each = 32 duplicate tokens (> MaxQueryTokens) within MaxQueryBytes (226 bytes).
	dupQuery := strings.Repeat("dup DUP dup\u200c ", 8) + strings.Repeat("-skip -SKIP ", 8) + "keep -drop"
	posDup, negDup := parseMatchTokens(dupQuery)
	if !slices.Equal(posDup, []string{"dup", "keep"}) || !slices.Equal(negDup, []string{"skip", "drop"}) {
		t.Fatalf("parseMatchTokens(dups) = (pos=%v, neg=%v), want ([dup keep], [skip drop])", posDup, negDup)
	}

	// Tokenize keeps internal hyphens and trailing combining marks while deduplicating case-insensitively.
	gotToks := Tokenize("Sci-Fi! sci-fi, cafe\u0301\u200d. !!! --- (R117)")
	wantToks := []string{"sci-fi", "cafe\u0301", "r117"}
	if !slices.Equal(gotToks, wantToks) {
		t.Fatalf("Tokenize = %v, want %v", gotToks, wantToks)
	}
}

func TestSearchR117_SearchEngineZeroNilMutationAndConcurrentRace(t *testing.T) {
	t.Parallel()

	// Nil receiver is completely safe across all methods.
	var nilEng *SearchEngine
	nilEng.Upsert("id-1", []string{"alpha"})
	nilEng.Delete("id-1")
	if res := nilEng.Search("alpha"); res != nil {
		t.Fatalf("nilEng.Search = %v, want nil", res)
	}
	if got := nilEng.Count(); got != 0 {
		t.Fatalf("nilEng.Count = %d, want 0", got)
	}
	nilEng.Clear()

	// Zero-value SearchEngine works without calling NewSearchEngine and initializes lazily on Upsert.
	var zeroEng SearchEngine
	if got := zeroEng.Count(); got != 0 {
		t.Fatalf("zeroEng.Count = %d, want 0", got)
	}
	if got := zeroEng.Search("alpha"); len(got) != 0 {
		t.Fatalf("zeroEng.Search = %v, want empty", got)
	}
	zeroEng.Delete("missing")
	zeroEng.Clear()

	// Empty ID is ignored on Upsert/Delete.
	zeroEng.Upsert("", []string{"ignored"})
	if got := zeroEng.Count(); got != 0 {
		t.Fatalf("zeroEng.Count after empty id = %d, want 0", got)
	}

	// Defensive clone: mutating caller's slice after Upsert cannot mutate indexed content.
	fields := []string{"catalog", "immutable-r117"}
	zeroEng.Upsert("doc-clone", fields)
	fields[1] = "mutated-outside"
	if got := zeroEng.Search("immutable-r117"); !slices.Equal(got, []string{"doc-clone"}) {
		t.Fatalf("Search(immutable-r117) = %v, want [doc-clone]", got)
	}
	if got := zeroEng.Search("mutated-outside"); len(got) != 0 {
		t.Fatalf("Search(mutated-outside) = %v, want empty", got)
	}

	// Concurrent stress mixing Upsert (with immediate caller slice mutation), Delete, Search, Count, and Clear.
	eng := NewSearchEngine()
	queries := []string{
		"",
		"catalog r117 -dropped",
		"-\u200c- r117",
		"sci-fi -excluded",
		"\u200b\u200c",
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 16)

	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 80; i++ {
				docID := fmt.Sprintf("r117-doc-%d-%d", id, i%8)
				buf := []string{"catalog", "r117", fmt.Sprintf("grp-%d", id)}
				if i%3 == 0 {
					buf = append(buf, "sci-fi")
				}
				eng.Upsert(docID, buf)
				// Mutate caller slice immediately to verify clone isolation under -race.
				buf[0] = "corrupted"
				buf[1] = "dropped"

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
				if i%4 == 0 {
					eng.Delete(docID)
				}
				if i%17 == 0 {
					_ = eng.Count()
				}
				if id == 0 && i == 40 {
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
		t.Fatalf("Count after final Clear = %d, want 0", got)
	}
}

package search

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

func TestSearchHardenR102_TruncateUTF8AndLiteralReplacementRune(t *testing.T) {
	t.Parallel()

	// maxBytes <= 0 returns input unchanged per helper contract.
	if got := truncateUTF8Bytes("catalog", 0); got != "catalog" {
		t.Fatalf("truncateUTF8Bytes(0) = %q, want catalog", got)
	}
	if got := truncateUTF8Bytes("catalog", -5); got != "catalog" {
		t.Fatalf("truncateUTF8Bytes(-5) = %q, want catalog", got)
	}

	// Valid literal U+FFFD (3 bytes: \xef\xbf\xbd) ending exactly at MaxQueryBytes must be preserved.
	const fffd = "\xef\xbf\xbd"
	exact := strings.Repeat("a", MaxQueryBytes-len(fffd)) + fffd + "tail"
	if got := truncateUTF8Bytes(exact, MaxQueryBytes); got != strings.Repeat("a", MaxQueryBytes-len(fffd))+fffd {
		t.Fatalf("truncateUTF8Bytes dropped valid U+FFFD at boundary: len=%d", len(got))
	}

	// Truncating inside a 3-byte U+FFFD or 4-byte rune strips all trailing incomplete bytes.
	partial3 := strings.Repeat("a", MaxQueryBytes-2) + fffd
	got3 := truncateUTF8Bytes(partial3, MaxQueryBytes)
	if len(got3) != MaxQueryBytes-2 || !utf8.ValidString(got3) {
		t.Fatalf("truncateUTF8Bytes(partial3) = len %d valid=%v, want len %d", len(got3), utf8.ValidString(got3), MaxQueryBytes-2)
	}
	partial4 := strings.Repeat("a", MaxQueryBytes-1) + "\U0001f4da"
	got4 := truncateUTF8Bytes(partial4, MaxQueryBytes)
	if len(got4) != MaxQueryBytes-1 || !utf8.ValidString(got4) {
		t.Fatalf("truncateUTF8Bytes(partial4) = len %d valid=%v, want len %d", len(got4), utf8.ValidString(got4), MaxQueryBytes-1)
	}

	// Combining mark cut off at MaxQueryBytes boundary stays valid UTF-8.
	cutMark := strings.Repeat("a", MaxQueryBytes-1) + "\u0301"
	norm := normalizeQuery(cutMark)
	if !utf8.ValidString(norm) || len(norm) != MaxQueryBytes-1 {
		t.Fatalf("normalizeQuery(cutMark) = len %d valid=%v, want len %d", len(norm), utf8.ValidString(norm), MaxQueryBytes-1)
	}
}

func TestSearchHardenR102_ContradictoryAndJoinerVariantDeduplication(t *testing.T) {
	t.Parallel()

	// Contradictory positive and negative terms (including case and joiner variants) never match.
	docs := [][]string{
		{"alpha", "catalog"},
		{"catalog", "other"},
		{},
	}
	for _, q := range []string{
		"alpha -alpha",
		"ALPHA -alpha",
		"alpha\u200c -\u200calpha\u200d",
		"\u200dalpha\u200c \u200c-ALPHA",
	} {
		for _, doc := range docs {
			if MatchItem(doc, q) {
				t.Errorf("MatchItem(%v, %q) = true, want false for contradictory query", doc, q)
			}
		}
	}

	// Duplicate joiner/case variants must collapse and not crowd out trailing terms under MaxQueryTokens.
	parts := make([]string, 0, MaxQueryTokens+2)
	for i := 0; i < MaxQueryTokens; i++ {
		if i%2 == 0 {
			parts = append(parts, "alpha\u200c")
		} else {
			parts = append(parts, "ALPHA\u200d")
		}
	}
	parts = append(parts, "target", "-excluded")
	q := strings.Join(parts, " ")
	pos, neg := parseMatchTokens(q)
	if !slices.Equal(pos, []string{"alpha", "target"}) || !slices.Equal(neg, []string{"excluded"}) {
		t.Fatalf("parseMatchTokens(dedup joiner variants) = (pos=%v, neg=%v), want ([alpha target], [excluded])", pos, neg)
	}
	if !MatchItem([]string{"alpha", "target"}, q) {
		t.Fatal("expected match for deduplicated joiner query")
	}
	if MatchItem([]string{"alpha", "target", "excluded"}, q) {
		t.Fatal("expected exclusion for deduplicated joiner query")
	}

	// Tokenize keeps trailing combining marks while stripping trailing joiners and punctuation.
	gotToks := Tokenize("cafe\u0301\u200c!, \u200cresume\u0301\u200d.")
	wantToks := []string{"cafe\u0301", "resume\u0301"}
	if !slices.Equal(gotToks, wantToks) {
		t.Fatalf("Tokenize(marks+joiners) = %v, want %v", gotToks, wantToks)
	}
}

func TestSearchHardenR102_NilZeroEngineAndDefensiveCopy(t *testing.T) {
	t.Parallel()

	var nilEng *SearchEngine
	nilEng.Upsert("id-1", []string{"alpha"})
	nilEng.Delete("id-1")
	if got := nilEng.Search("alpha"); got != nil {
		t.Fatalf("nil SearchEngine.Search = %v, want nil", got)
	}

	var zeroEng SearchEngine
	fields := []string{"alpha", "catalog"}
	zeroEng.Upsert("item-1", fields)
	fields[0] = "mutated"
	if got := zeroEng.Search("alpha"); !slices.Equal(got, []string{"item-1"}) {
		t.Fatalf("zeroEng.Search(alpha) after caller mutation = %v, want [item-1]", got)
	}
	if got := zeroEng.Search("mutated"); len(got) != 0 {
		t.Fatalf("zeroEng.Search(mutated) = %v, want empty", got)
	}
	// Empty query on empty engine returns non-nil empty slice.
	zeroEng.Delete("item-1")
	if got := zeroEng.Search(""); got == nil || len(got) != 0 {
		t.Fatalf("zeroEng.Search(\"\") on empty engine = %#v, want non-nil empty slice", got)
	}
}

func TestSearchHardenR102_ConcurrentMixedEdgeQueriesRace(t *testing.T) {
	t.Parallel()

	eng := NewSearchEngine()
	eng.Upsert("keep-r102", []string{"alpha", "catalog", "target"})
	eng.Upsert("drop-r102", []string{"alpha", "catalog", "target", "excluded"})

	contradictory := "alpha\u200c -\u200calpha\u200d"
	dedup := strings.Repeat("ALPHA\u200c alpha\u200d ", MaxQueryTokens/2) + "target -excluded"
	boundary := strings.Repeat("a", MaxQueryBytes-2) + "\xef\xbf\xbd"

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				docID := fmt.Sprintf("dyn-r102-%d-%d", id, i%4)
				buf := []string{"alpha", "catalog", "target"}
				eng.Upsert(docID, buf)
				buf[0] = "corrupted"

				if res := eng.Search(contradictory); len(res) != 0 {
					errCh <- fmt.Errorf("contradictory query matched: %v", res)
					return
				}
				res := eng.Search(dedup)
				if !slices.IsSorted(res) || !slices.Contains(res, "keep-r102") || slices.Contains(res, "drop-r102") {
					errCh <- fmt.Errorf("dedup query unexpected results: %v", res)
					return
				}
				_ = eng.Search(boundary)
				_ = Tokenize(boundary)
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

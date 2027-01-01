package search

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

func TestSearchHardenR50_TokenizeUnicodePunctuationAndTruncate(t *testing.T) {
	tokens := Tokenize("«Catalog» — Volume… €42 l’histoire!")
	want := []string{"catalog", "volume", "42", "l’histoire"}
	if !slices.Equal(tokens, want) {
		t.Fatalf("Tokenize unicode punctuation = %v, want %v", tokens, want)
	}

	// Exact boundary split of a 2-byte UTF-8 rune must never emit invalid bytes.
	input := strings.Repeat("x", MaxQueryBytes-1) + "é"
	got := truncateUTF8Bytes(input, MaxQueryBytes)
	if len(got) != MaxQueryBytes-1 || !utf8.ValidString(got) {
		t.Fatalf("truncateUTF8Bytes len=%d valid=%v, want len=%d valid=true", len(got), utf8.ValidString(got), MaxQueryBytes-1)
	}

	// Exact boundary split of a 4-byte UTF-8 rune must drop all partial bytes.
	emojiInput := strings.Repeat("x", MaxQueryBytes-2) + "😀"
	gotEmoji := truncateUTF8Bytes(emojiInput, MaxQueryBytes)
	if len(gotEmoji) != MaxQueryBytes-2 || !utf8.ValidString(gotEmoji) {
		t.Fatalf("truncateUTF8Bytes(4-byte) len=%d valid=%v, want len=%d valid=true", len(gotEmoji), utf8.ValidString(gotEmoji), MaxQueryBytes-2)
	}

	// Non-positive maxBytes returns input unchanged per helper contract.
	if got0 := truncateUTF8Bytes("abc", 0); got0 != "abc" {
		t.Fatalf("truncateUTF8Bytes(0) = %q, want %q", got0, "abc")
	}
}

func TestSearchHardenR50_MatchItemBoundsAndInvalidUTF8Separator(t *testing.T) {
	// Invalid UTF-8 byte between tokens must split words into separate positive tokens ("alpha", "beta").
	if !MatchItem([]string{"alpha", "gamma", "beta"}, "alpha\xffbeta") {
		t.Fatal("expected invalid UTF-8 separator to split tokens 'alpha' and 'beta'")
	}
	if MatchItem([]string{"alpha gamma"}, "alpha\xffbeta") {
		t.Fatal("expected split token 'beta' to be required independently")
	}

	// Tokens past MaxQueryTokens must be ignored by MatchItem.
	var parts []string
	for i := 0; i < MaxQueryTokens; i++ {
		parts = append(parts, fmt.Sprintf("k%d", i))
	}
	fields := []string{strings.Join(parts, " ")}
	query := strings.Join(append(slices.Clone(parts), "overflow-missing-token"), " ")
	if !MatchItem(fields, query) {
		t.Fatal("expected MatchItem to bound query tokens at MaxQueryTokens")
	}

	// Oversized query beyond MaxQueryBytes must stay bounded and valid UTF-8.
	longNeg := strings.Repeat("z", MaxQueryBytes+50) + " -k0"
	if MatchItem(fields, longNeg) {
		// Truncated token is all 'z's, so it must not match fields containing only k0..k15.
		t.Fatal("expected oversized query prefix not to match unrelated fields")
	}
}

func TestSearchHardenR50_DeterministicSortedSearchAndRace(t *testing.T) {
	engine := NewSearchEngine()
	ids := []string{"doc-d", "doc-a", "doc-c", "doc-b"}
	for _, id := range ids {
		engine.Upsert(id, []string{"shelf item", id, "dummy-key-r50"})
	}

	want := []string{"doc-a", "doc-b", "doc-c", "doc-d"}
	for i := 0; i < 20; i++ {
		got := engine.Search("shelf dummy-key-r50")
		if !slices.Equal(got, want) {
			t.Fatalf("iter %d: Search order = %v, want %v", i, got, want)
		}
	}

	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 30; i++ {
				id := fmt.Sprintf("doc-r50-%d", i%5)
				engine.Upsert(id, []string{"concurrent", fmt.Sprintf("w%d", worker)})
				res := engine.Search("concurrent")
				if !slices.IsSorted(res) {
					t.Errorf("Search returned unsorted slice: %v", res)
					return
				}
				if i%3 == 0 {
					engine.Delete(id)
				}
			}
		}(w)
	}
	wg.Wait()
}

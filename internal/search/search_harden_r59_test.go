package search

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

func TestSearchHardenR59_TruncateUTF8BytesAndTokenCap(t *testing.T) {
	t.Parallel()

	// Build a query whose byte boundary at MaxQueryBytes cuts inside a 3-byte rune.
	prefix := strings.Repeat("a", MaxQueryBytes-1)
	raw := prefix + "é" + " trailing"
	norm := normalizeQuery(raw)
	if !utf8.ValidString(norm) {
		t.Fatalf("normalizeQuery produced invalid UTF-8: %q", norm)
	}
	if len(norm) > MaxQueryBytes {
		t.Fatalf("normalizeQuery exceeded MaxQueryBytes: got %d > %d", len(norm), MaxQueryBytes)
	}

	// Verify MaxQueryTokens caps both positive and negative tokens.
	parts := make([]string, 0, MaxQueryTokens+8)
	for i := 0; i < MaxQueryTokens+8; i++ {
		if i%2 == 0 {
			parts = append(parts, fmt.Sprintf("tok%d", i))
		} else {
			parts = append(parts, fmt.Sprintf("-neg%d", i))
		}
	}
	joined := strings.Join(parts, " ")
	pos, neg := parseMatchTokens(joined)
	if total := len(pos) + len(neg); total > MaxQueryTokens {
		t.Fatalf("parseMatchTokens exceeded MaxQueryTokens: got %d > %d", total, MaxQueryTokens)
	}
	if got := Tokenize(joined); len(got) > MaxQueryTokens {
		t.Fatalf("Tokenize exceeded MaxQueryTokens: got %d > %d", len(got), MaxQueryTokens)
	}
}

func TestSearchHardenR59_ConcurrentUpsertDeleteSearchRace(t *testing.T) {
	t.Parallel()

	eng := NewSearchEngine()
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			docID := fmt.Sprintf("doc-%d", id)
			for i := 0; i < 100; i++ {
				fields := []string{fmt.Sprintf("alpha%d", id), "common", "series"}
				eng.Upsert(docID, fields)
				// Mutate caller slice immediately to ensure isolation under -race.
				fields[0] = "mutated"
				_ = eng.Search("common -mutated")
				if i%3 == 0 {
					eng.Delete(docID)
				}
			}
		}(g)
	}
	wg.Wait()
}

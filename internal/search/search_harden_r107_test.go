package search

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

func TestSearchHardenR107_NormalizationAndTokenizationEdgeCases(t *testing.T) {
	t.Parallel()

	// Truncation and zero/negative bytes handling
	if got := truncateUTF8Bytes("shelfbox", 0); got != "shelfbox" {
		t.Fatalf("truncateUTF8Bytes(0) = %q, want shelfbox", got)
	}
	if got := truncateUTF8Bytes("shelfbox", -10); got != "shelfbox" {
		t.Fatalf("truncateUTF8Bytes(-10) = %q, want shelfbox", got)
	}

	// Normalizing queries with complex joiners, control chars, and combining marks
	q := "  \u200ccatalog\u200d item\u0301   -excluded\u200c  "
	norm := normalizeQuery(q)
	if !utf8.ValidString(norm) {
		t.Fatalf("normalizeQuery returned invalid UTF-8: %q", norm)
	}

	tokens := Tokenize("  \u200cCatalog\u200d Item\u0301!  -excluded\u200c  ")
	wantTokens := []string{"catalog", "item\u0301", "excluded"}
	if !slices.Equal(tokens, wantTokens) {
		t.Fatalf("Tokenize = %v, want %v", tokens, wantTokens)
	}
}

func TestSearchHardenR107_MatchItemAndParseMatchTokensBoundaries(t *testing.T) {
	t.Parallel()

	docs := [][]string{
		{"catalog", "item", "r107"},
		{"other", "document"},
	}

	// Positive and negative token parsing and matching
	if !MatchItem(docs[0], "catalog item -other") {
		t.Fatal("expected MatchItem to succeed for positive/negative query")
	}
	if MatchItem(docs[0], "catalog item -item") {
		t.Fatal("expected MatchItem to fail when negative term matches")
	}

	// MaxQueryTokens limit enforcement
	parts := make([]string, 0, MaxQueryTokens+5)
	for i := 0; i < MaxQueryTokens+5; i++ {
		parts = append(parts, fmt.Sprintf("term%02d", i))
	}
	q := strings.Join(parts, " ")
	pos, _ := parseMatchTokens(q)
	if len(pos) > MaxQueryTokens {
		t.Fatalf("parseMatchTokens exceeded MaxQueryTokens: len=%d", len(pos))
	}
}

func TestSearchHardenR107_ConcurrentSearchEngineRace(t *testing.T) {
	t.Parallel()

	eng := NewSearchEngine()
	eng.Upsert("doc-r107-1", []string{"catalog", "bookshelf", "r107"})
	eng.Upsert("doc-r107-2", []string{"catalog", "scans", "excluded"})

	queries := []string{
		"catalog r107 -excluded",
		"bookshelf -\u200c-excluded",
		"catalog",
		"-excluded",
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 8)

	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				docID := fmt.Sprintf("dyn-r107-%d-%d", id, i%5)
				eng.Upsert(docID, []string{"catalog", fmt.Sprintf("tag-%d", id), "r107"})

				q := queries[i%len(queries)]
				res := eng.Search(q)
				if !slices.IsSorted(res) {
					errCh <- fmt.Errorf("unsorted search results for %q: %v", q, res)
					return
				}

				if i%3 == 0 {
					eng.Delete(docID)
				}
			}
		}(g)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("race error: %v", err)
	}
}

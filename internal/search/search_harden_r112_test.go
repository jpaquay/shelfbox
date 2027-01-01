package search

import (
	"fmt"
	"slices"
	"sync"
	"testing"
	"unicode/utf8"
)

func TestSearchR112_AdvancedQueryParsingAndTokenizationRace(t *testing.T) {
	t.Parallel()

	if got := truncateUTF8Bytes("shelfbox-r112", 0); got != "shelfbox-r112" {
		t.Fatalf("truncateUTF8Bytes(0) = %q", got)
	}
	if got := truncateUTF8Bytes("shelfbox-r112", -5); got != "shelfbox-r112" {
		t.Fatalf("truncateUTF8Bytes(-5) = %q", got)
	}

	q := "  \u200ccatalog\u200d r112 item\u0301   -excluded\u200c  "
	norm := normalizeQuery(q)
	if !utf8.ValidString(norm) {
		t.Fatalf("normalizeQuery returned invalid UTF-8: %q", norm)
	}

	tokens := Tokenize("  \u200cCatalog\u200d R112 Item\u0301!  -excluded\u200c  ")
	wantTokens := []string{"catalog", "r112", "item\u0301", "excluded"}
	if !slices.Equal(tokens, wantTokens) {
		t.Fatalf("Tokenize = %v, want %v", tokens, wantTokens)
	}
}

func TestSearchR112_ConcurrentSearchEngineRaceStress(t *testing.T) {
	t.Parallel()

	eng := NewSearchEngine()
	eng.Upsert("doc-r112-1", []string{"catalog", "bookshelf", "r112"})
	eng.Upsert("doc-r112-2", []string{"catalog", "scans", "excluded"})

	queries := []string{
		"catalog r112 -excluded",
		"bookshelf -\u200c-excluded",
		"catalog",
		"-excluded",
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 16)

	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				docID := fmt.Sprintf("dyn-r112-%d-%d", id, i%10)
				eng.Upsert(docID, []string{"catalog", fmt.Sprintf("tag-%d", id), "r112"})

				q := queries[i%len(queries)]
				res := eng.Search(q)
				if !slices.IsSorted(res) {
					errCh <- fmt.Errorf("unsorted search results for %q: %v", q, res)
					return
				}

				if i%4 == 0 {
					eng.Delete(docID)
				}
				if i == 50 && id == 0 {
					_ = eng.Count()
				}
			}
		}(g)
	}

	wg.Wait()
	close(errCh)

	for err := range errCh {
		if err != nil {
			t.Fatal(err)
		}
	}

	eng.Clear()
	if got := eng.Count(); got != 0 {
		t.Fatalf("expected count 0 after Clear, got %d", got)
	}
}

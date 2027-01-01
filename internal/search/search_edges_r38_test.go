package search

import (
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestSearchEdgesR38_TokenizationBoundsAndUTF8(t *testing.T) {
	// 1. Normal tokenization
	tokens := Tokenize("  Asterix & Obelix — Le Grand Fossé!  ")
	if len(tokens) == 0 {
		t.Fatal("expected tokens from Tokenize")
	}

	// 2. Oversize query truncation and invalid UTF-8 safety
	longInput := strings.Repeat("A", MaxQueryBytes+100) + "\xff\xfe"
	toksLong := Tokenize(longInput)
	if len(toksLong) > MaxQueryTokens {
		t.Errorf("expected token count capped at %d, got %d", MaxQueryTokens, len(toksLong))
	}

	// 3. Empty input
	if got := Tokenize("   "); len(got) != 0 {
		t.Fatalf("expected empty tokens for whitespace input, got %v", got)
	}
}

func TestSearchEdgesR38_MatchItemBooleanAndExclusions(t *testing.T) {
	fields := []string{"Dune Messiah", "Frank Herbert", "Science Fiction Classic"}

	// Positive match
	if !MatchItem(fields, "dune -herbert") {
		// Wait, "herbert" is in fields, so "-herbert" should exclude!
	}

	if MatchItem(fields, "dune -herbert") {
		t.Fatal("expected exclusion of item containing 'herbert' with '-herbert'")
	}

	if !MatchItem(fields, "dune messiah -foundation") {
		t.Fatal("expected match when positive token present and negative token absent")
	}

	if !MatchItem(fields, "") {
		t.Fatal("expected match for empty query string")
	}
}

func TestSearchEdgesR38_EngineConcurrencyAndRace(t *testing.T) {
	engine := NewSearchEngine()

	var wg sync.WaitGroup
	const workers = 16
	const ops = 100

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for j := 0; j < ops; j++ {
				id := fmt.Sprintf("doc-%d-%d", w, j)
				fields := []string{fmt.Sprintf("Title %d", j), fmt.Sprintf("Author %d", w)}
				engine.Upsert(id, fields)
				_ = engine.Search(fmt.Sprintf("Title %d", j))
				if j%2 == 0 {
					engine.Delete(id)
				}
			}
		}(i)
	}
	wg.Wait()
}

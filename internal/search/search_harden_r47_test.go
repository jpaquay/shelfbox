package search

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

func TestSearchHardenR47_NilAndZeroValueEngine(t *testing.T) {
	var nilEngine *SearchEngine
	nilEngine.Upsert("doc-nil", []string{"alpha", "beta"})
	nilEngine.Delete("doc-nil")
	nilEngine.Delete("")
	if got := nilEngine.Search("alpha"); len(got) != 0 {
		t.Fatalf("nil SearchEngine.Search returned %v, want empty", got)
	}

	var zeroEngine SearchEngine
	zeroEngine.Delete("missing")
	if got := zeroEngine.Search("alpha"); len(got) != 0 {
		t.Fatalf("zero SearchEngine.Search returned %v, want empty", got)
	}
	zeroEngine.Upsert("", []string{"ignored"})
	zeroEngine.Upsert("doc-zero", []string{"gamma", "delta"})
	got := zeroEngine.Search("gamma -epsilon")
	if len(got) != 1 || got[0] != "doc-zero" {
		t.Fatalf("zero SearchEngine.Search returned %v, want [doc-zero]", got)
	}
	zeroEngine.Delete("doc-zero")
	if got := zeroEngine.Search("gamma"); len(got) != 0 {
		t.Fatalf("zero SearchEngine.Search after Delete returned %v, want empty", got)
	}
}

func TestSearchHardenR47_UpsertDefensivelyClonesFields(t *testing.T) {
	engine := NewSearchEngine()
	fields := []string{"catalog alpha", "topic history"}
	engine.Upsert("doc-1", fields)

	// Mutating caller-owned slice after Upsert must not alter indexed state.
	fields[0] = "mutated-value"
	fields[1] = "other-topic"

	if got := engine.Search("alpha history"); len(got) != 1 || got[0] != "doc-1" {
		t.Fatalf("expected doc-1 to keep original indexed fields, got %v", got)
	}
	if got := engine.Search("mutated-value"); len(got) != 0 {
		t.Fatalf("expected mutated caller slice not to affect index, got %v", got)
	}

	// Nil fields slice stores safely and matches only empty queries.
	engine.Upsert("doc-nil-fields", nil)
	if got := engine.Search("alpha"); len(got) != 1 || got[0] != "doc-1" {
		t.Fatalf("unexpected matches with nil-field doc: %v", got)
	}
	if got := engine.Search(""); len(got) != 2 {
		t.Fatalf("expected 2 docs for empty query, got %v", got)
	}
}

func TestSearchHardenR47_ConcurrentSliceReuseAndMutationsRace(t *testing.T) {
	engine := NewSearchEngine()
	const workers = 16
	const ops = 60

	var wg sync.WaitGroup
	errCh := make(chan error, workers*2)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			buf := make([]string, 2)
			for i := 0; i < ops; i++ {
				docID := fmt.Sprintf("doc-r47-%d-%d", id, i%8)
				token := fmt.Sprintf("tok-%d-%d", id, i)
				buf[0] = "item " + token
				buf[1] = fmt.Sprintf("group-%d", id)
				engine.Upsert(docID, buf)

				// Immediately overwrite the reused slice while other goroutines call Search.
				buf[0] = "overwritten-r47"
				buf[1] = "stale-r47"

				if matches := engine.Search("overwritten-r47"); len(matches) != 0 {
					errCh <- fmt.Errorf("worker %d iter %d observed caller buffer mutation: %v", id, i, matches)
					return
				}
				_ = engine.Search(token)
				if i%4 == 0 {
					engine.Delete(docID)
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}

func TestSearchHardenR47_TokenizeAndMatchItemBoundaries(t *testing.T) {
	// Multi-byte UTF-8 rune spanning MaxQueryBytes boundary must stay valid UTF-8.
	longUTF8 := strings.Repeat("a", MaxQueryBytes-1) + "éé" + " trailing"
	toks := Tokenize(longUTF8)
	if len(toks) == 0 || len(toks) > MaxQueryTokens {
		t.Fatalf("unexpected token count: %d", len(toks))
	}
	for _, tok := range toks {
		if !utf8.ValidString(tok) {
			t.Fatalf("Tokenize emitted invalid UTF-8 token %q", tok)
		}
	}

	// Duplicate tokens and MaxQueryTokens cap.
	many := strings.Repeat("dup ", 20)
	for i := 0; i < MaxQueryTokens+10; i++ {
		many += fmt.Sprintf("u%d ", i)
	}
	got := Tokenize(many)
	if len(got) != MaxQueryTokens {
		t.Fatalf("expected %d unique tokens, got %d (%v)", MaxQueryTokens, len(got), got)
	}

	// Punctuation-only input returns empty slice.
	if p := Tokenize("... --- !!!"); len(p) != 0 {
		t.Fatalf("expected empty tokens for punctuation-only input, got %v", p)
	}

	// MatchItem edge cases: nil fields, bare hyphen token, exclusion override.
	if !MatchItem(nil, "   ") {
		t.Fatal("expected empty query to match nil fields")
	}
	if MatchItem(nil, "alpha") {
		t.Fatal("expected non-empty query not to match nil fields")
	}
	if !MatchItem([]string{"part-a", "section-b"}, "-") {
		t.Fatal("expected bare '-' to match field containing '-'")
	}
	if MatchItem([]string{"alpha", "beta"}, "alpha -beta") {
		t.Fatal("expected negative term to exclude matching document")
	}
}

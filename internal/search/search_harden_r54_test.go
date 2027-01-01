package search

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

func TestSearchHardenR54_NormalizeQueryLeadingPaddingAndInvalidUTF8(t *testing.T) {
	// Huge leading whitespace and invalid UTF-8 bytes must be skipped without dropping the needle.
	padded := strings.Repeat(" \t\u00a0", 8000) + strings.Repeat("\xff\xfe", 4000) + "  Catalog Needle  "
	got := Tokenize(padded)
	want := []string{"catalog", "needle"}
	if !slices.Equal(got, want) {
		t.Fatalf("Tokenize(padded) = %v, want %v", got, want)
	}
	if !MatchItem([]string{"shelf catalog", "needle item"}, padded) {
		t.Fatal("expected MatchItem to match padded query")
	}

	// Only invalid UTF-8 and whitespace normalizes to empty.
	onlyNoise := strings.Repeat("\xff\x80 \n\t", 200)
	if n := normalizeQuery(onlyNoise); n != "" {
		t.Fatalf("normalizeQuery(noise) = %q, want empty", n)
	}
	if toks := Tokenize(onlyNoise); len(toks) != 0 {
		t.Fatalf("Tokenize(noise) = %v, want empty", toks)
	}

	// Multi-byte rune split at MaxQueryBytes after leading noise stays valid UTF-8.
	splitUTF8 := "\xff  " + strings.Repeat("a", MaxQueryBytes-2) + "😀" + strings.Repeat("z", 1000)
	norm := normalizeQuery(splitUTF8)
	if len(norm) > MaxQueryBytes || !utf8.ValidString(norm) {
		t.Fatalf("normalizeQuery(splitUTF8) len=%d valid=%v", len(norm), utf8.ValidString(norm))
	}
	if len(norm) != MaxQueryBytes-2 {
		t.Fatalf("normalizeQuery(splitUTF8) len=%d, want %d", len(norm), MaxQueryBytes-2)
	}
}

func TestSearchHardenR54_SearchPreParsesAndMatchesConsistently(t *testing.T) {
	engine := NewSearchEngine()
	docs := map[string][]string{
		"doc-1": {"CAFÉ Guide", "Edition A", "dummy-key-r54"},
		"doc-2": {"Über Index", "Part-B", "excluded-flag"},
		"doc-3": {"Catalog Entry", "straße", "dummy-key-r54"},
	}
	for id, fields := range docs {
		engine.Upsert(id, fields)
	}

	queries := []string{
		"",
		"   \t\xff  ",
		"-excluded-flag",
		"café -excluded-flag",
		"ÜBER -dummy-key-r54",
		"STRASSE",
		"-",
		"dummy-key-r54",
	}
	for _, q := range queries {
		got := engine.Search(q)
		var want []string
		for id, fields := range docs {
			if MatchItem(fields, q) {
				want = append(want, id)
			}
		}
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Fatalf("Search(%q) = %v, want %v", q, got, want)
		}
	}
}

func TestSearchHardenR54_ConcurrentSearchReadWriteIsolationRace(t *testing.T) {
	engine := NewSearchEngine()
	const workers = 12
	const iters = 40

	var wg sync.WaitGroup
	errCh := make(chan error, workers*2)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			buf := make([]string, 2)
			for i := 0; i < iters; i++ {
				docID := fmt.Sprintf("r54-doc-%02d-%02d", id, i%6)
				buf[0] = "dummy-key-r54 " + fmt.Sprintf("tag-%d", i%4)
				buf[1] = fmt.Sprintf("worker-%02d", id)
				engine.Upsert(docID, buf)
				buf[0] = "corrupted-r54"

				for _, q := range []string{"", "dummy-key-r54 -tag-3", strings.Repeat("\xff ", 64) + "dummy-key-r54"} {
					res := engine.Search(q)
					if !slices.IsSorted(res) {
						errCh <- fmt.Errorf("unsorted result for %q: %v", q, res)
						return
					}
					if len(res) > 0 {
						res[0] = "caller-mutated"
					}
				}
				if bad := engine.Search("corrupted-r54"); len(bad) != 0 {
					errCh <- fmt.Errorf("observed caller mutation: %v", bad)
					return
				}
				if i%3 == 0 {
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

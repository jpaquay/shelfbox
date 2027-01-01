package search

import (
	"slices"
	"strings"
	"sync"
	"unicode/utf8"
)

const (
	MaxQueryBytes  = 256
	MaxQueryTokens = 16
)

// Query represents a search query against items or documents.
type Query struct {
	Text    string
	Author  string
	Series  string
	ISBN    string
	MinYear int
	MaxYear int
	Tags    []string
}

// Tokenize normalizes and tokenizes a search query string into bounded valid UTF-8 tokens.
func Tokenize(q string) []string {
	q = strings.ToValidUTF8(strings.TrimSpace(q), " ")
	if len(q) > MaxQueryBytes {
		b := q[:MaxQueryBytes]
		for len(b) > 0 && !utf8.FullRuneInString(b[max(0, len(b)-utf8.UTFMax):]) {
			b = b[:len(b)-1]
		}
		for len(b) > 0 && !utf8.ValidString(b) {
			b = b[:len(b)-1]
		}
		q = b
	}

	fields := strings.Fields(q)
	seen := make(map[string]bool, min(len(fields), MaxQueryTokens))
	var out []string

	for _, f := range fields {
		if len(out) >= MaxQueryTokens {
			break
		}
		f = strings.TrimFunc(f, func(r rune) bool {
			return !('a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9' || r > 127)
		})
		f = strings.ToLower(f)
		if f == "" || seen[f] {
			continue
		}
		seen[f] = true
		out = append(out, f)
	}
	return out
}

// MatchItem checks whether target text fields match all positive tokens and none of the negative (prefixed with '-') tokens.
func MatchItem(textFields []string, queryString string) bool {
	queryString = strings.ToValidUTF8(queryString, "")
	rawTokens := strings.Fields(queryString)
	if len(rawTokens) == 0 {
		return true
	}

	var posTokens []string
	var negTokens []string

	for _, t := range rawTokens {
		t = strings.TrimSpace(t)
		if t == "" {
			continue
		}
		if strings.HasPrefix(t, "-") && len(t) > 1 {
			negTokens = append(negTokens, strings.ToLower(strings.TrimPrefix(t, "-")))
		} else {
			posTokens = append(posTokens, strings.ToLower(t))
		}
	}

	combined := strings.ToLower(strings.Join(textFields, " "))

	// Check negative exclusions
	for _, neg := range negTokens {
		if neg != "" && strings.Contains(combined, neg) {
			return false
		}
	}

	// Check positive requirements (AND logic across tokens)
	for _, pos := range posTokens {
		if pos != "" && !strings.Contains(combined, pos) {
			return false
		}
	}

	return true
}

// SearchEngine provides a concurrency-safe in-memory document/item search index for testing and edge cases.
type SearchEngine struct {
	mu   sync.RWMutex
	docs map[string][]string // id -> text fields
}

// NewSearchEngine creates a new SearchEngine.
func NewSearchEngine() *SearchEngine {
	return &SearchEngine{
		docs: make(map[string][]string),
	}
}

// Upsert adds or updates a document with a defensive copy of fields.
func (e *SearchEngine) Upsert(id string, fields []string) {
	if e == nil || id == "" {
		return
	}
	cloned := slices.Clone(fields)
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.docs == nil {
		e.docs = make(map[string][]string)
	}
	e.docs[id] = cloned
}

// Delete removes a document.
func (e *SearchEngine) Delete(id string) {
	if e == nil || id == "" {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.docs, id)
}

// Search queries documents matching queryString.
func (e *SearchEngine) Search(queryString string) []string {
	if e == nil {
		return nil
	}
	e.mu.RLock()
	defer e.mu.RUnlock()

	var matches []string
	for id, fields := range e.docs {
		if MatchItem(fields, queryString) {
			matches = append(matches, id)
		}
	}
	return matches
}

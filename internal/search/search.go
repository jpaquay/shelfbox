package search

import (
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

const (
	MaxQueryBytes  = 256
	MaxQueryTokens = 16
)

// truncateUTF8Bytes caps s to at most maxBytes without splitting a multi-byte UTF-8 rune.
func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	b := s[:maxBytes]
	for len(b) > 0 {
		r, size := utf8.DecodeLastRuneInString(b)
		if r != utf8.RuneError || size != 1 {
			break
		}
		b = b[:len(b)-1]
	}
	return b
}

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
	q = truncateUTF8Bytes(q, MaxQueryBytes)

	fields := strings.Fields(q)
	seen := make(map[string]bool, min(len(fields), MaxQueryTokens))
	var out []string

	for _, f := range fields {
		if len(out) >= MaxQueryTokens {
			break
		}
		f = strings.TrimFunc(f, func(r rune) bool {
			return !(unicode.IsLetter(r) || unicode.IsDigit(r))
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
	queryString = strings.ToValidUTF8(strings.TrimSpace(queryString), " ")
	queryString = truncateUTF8Bytes(queryString, MaxQueryBytes)
	rawTokens := strings.Fields(queryString)
	if len(rawTokens) == 0 {
		return true
	}
	if len(rawTokens) > MaxQueryTokens {
		rawTokens = rawTokens[:MaxQueryTokens]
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
	slices.Sort(matches)
	return matches
}

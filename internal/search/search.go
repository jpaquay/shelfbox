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

func isQuerySeparator(r rune) bool {
	if unicode.IsSpace(r) || unicode.IsControl(r) ||
		unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) {
		return true
	}
	// Treat all Unicode format (Cf) characters as query separators except
	// ZWNJ (U+200C) and ZWJ (U+200D), which stay intact inside words.
	return unicode.Is(unicode.Cf, r) && r != '\u200c' && r != '\u200d'
}

func startsWithJoinerOnlyTail(tail string) bool {
	sawJoiner := false
	for i := 0; i < len(tail); {
		r, size := utf8.DecodeRuneInString(tail[i:])
		i += size
		if r == '\u200c' || r == '\u200d' {
			sawJoiner = true
			continue
		}
		if (r == utf8.RuneError && size == 1) || isQuerySeparator(r) {
			return sawJoiner
		}
		return false
	}
	return sawJoiner
}

// stripTrailingJoinerNegToken removes a trailing standalone "-" token that may be
// preceded by ZWNJ/ZWJ characters (e.g. "foo -" or "foo \u200c-"), returning the
// space-trimmed prefix and true if stripped. Hyphens attached to words (e.g. "foo-"
// or "foo\u200c-") are left untouched.
func stripTrailingJoinerNegToken(s string) (string, bool) {
	if !strings.HasSuffix(s, "-") {
		return s, false
	}
	base := strings.TrimRightFunc(s[:len(s)-1], func(r rune) bool {
		return r == '\u200c' || r == '\u200d'
	})
	if len(base) == 0 || base[len(base)-1] == ' ' {
		return strings.TrimRight(base, " "), true
	}
	return s, false
}

// normalizeQuery skips leading whitespace, control/separator characters, and invalid UTF-8 byte runs without allocating,
// bounds the remaining slice to MaxQueryBytes without splitting a UTF-8 rune, and replaces
// any remaining invalid UTF-8 sequences or non-space separator/control characters with spaces.
func normalizeQuery(q string) string {
	i := 0
	for i < len(q) {
		r, size := utf8.DecodeRuneInString(q[i:])
		if r == utf8.RuneError && size == 1 {
			i++
			continue
		}
		if isQuerySeparator(r) || r == '\u200c' || r == '\u200d' {
			i += size
			continue
		}
		break
	}
	q = q[i:]
	if len(q) == 0 {
		return ""
	}
	truncated := truncateUTF8Bytes(q, MaxQueryBytes)
	rawTail := q[len(truncated):]
	truncatedJoinerNeg := len(rawTail) > 0 &&
		strings.HasSuffix(truncated, "-") &&
		startsWithJoinerOnlyTail(rawTail)
	q = truncated
	q = strings.ToValidUTF8(q, " ")
	if strings.ContainsFunc(q, func(r rune) bool { return r != ' ' && isQuerySeparator(r) }) {
		q = strings.Map(func(r rune) rune {
			if r != ' ' && isQuerySeparator(r) {
				return ' '
			}
			return r
		}, q)
	}
	q = strings.TrimSpace(q)
	// Also drop a trailing standalone "-" (including joiner-prefixed forms like
	// "\u200c-") when MaxQueryBytes split it from a following joiner-only suffix.
	if truncatedJoinerNeg {
		q, _ = stripTrailingJoinerNegToken(q)
	}
	for {
		trimmed := strings.TrimRightFunc(q, func(r rune) bool {
			return r == ' ' || r == '\u200c' || r == '\u200d'
		})
		// Drop trailing joiner-only negation tokens (e.g. "-\u200c", "foo -\u200d",
		// "foo \u200c-\u200c") before trimming can collapse them into a literal
		// positive "-" token.
		if len(trimmed) < len(q) {
			if next, ok := stripTrailingJoinerNegToken(trimmed); ok {
				q = next
				continue
			}
		}
		return trimmed
	}
}

// Tokenize normalizes and tokenizes a search query string into bounded valid UTF-8 tokens.
func Tokenize(q string) []string {
	q = normalizeQuery(q)
	if q == "" {
		return nil
	}

	fields := strings.Fields(q)
	seen := make(map[string]bool, min(len(fields), MaxQueryTokens))
	var out []string

	for _, f := range fields {
		if len(out) >= MaxQueryTokens {
			break
		}
		f = strings.TrimLeftFunc(f, func(r rune) bool {
			return !(unicode.IsLetter(r) || unicode.IsDigit(r))
		})
		f = strings.TrimRightFunc(f, func(r rune) bool {
			return !(unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r))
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

func parseMatchTokens(queryString string) (posTokens, negTokens []string) {
	queryString = normalizeQuery(queryString)
	rawTokens := strings.Fields(queryString)
	if len(rawTokens) == 0 {
		return nil, nil
	}

	seenPos := make(map[string]struct{}, min(len(rawTokens), MaxQueryTokens))
	seenNeg := make(map[string]struct{}, min(len(rawTokens), MaxQueryTokens))
	for _, t := range rawTokens {
		if len(posTokens)+len(negTokens) >= MaxQueryTokens {
			break
		}
		// Trim leading ZWNJ/ZWJ before checking '-' so joiner-only negations like "-\u200c"
		// do not collapse into a literal "-" positive token, while keeping joiners inside words.
		t = strings.TrimLeft(t, "\u200c\u200d")
		if t == "" {
			continue
		}
		if strings.HasPrefix(t, "-") && len(t) > 1 {
			tok := strings.Trim(strings.ToLower(strings.TrimPrefix(t, "-")), "\u200c\u200d")
			// Ignore pure multi-hyphen/joiner separators (e.g. "--", "---", "-\u200c-\u200d-")
			// and joiner-only negations so they do not exclude unrelated items or consume MaxQueryTokens budget.
			if tok == "" || strings.Trim(tok, "-\u200c\u200d") == "" {
				continue
			}
			if _, ok := seenNeg[tok]; ok {
				continue
			}
			seenNeg[tok] = struct{}{}
			negTokens = append(negTokens, tok)
		} else {
			tok := strings.TrimRight(strings.ToLower(t), "\u200c\u200d")
			if tok == "" {
				continue
			}
			if _, ok := seenPos[tok]; ok {
				continue
			}
			seenPos[tok] = struct{}{}
			posTokens = append(posTokens, tok)
		}
	}
	return posTokens, negTokens
}

func matchParsed(textFields, posTokens, negTokens []string) bool {
	if len(posTokens) == 0 && len(negTokens) == 0 {
		return true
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

// MatchItem checks whether target text fields match all positive tokens and none of the negative (prefixed with '-') tokens.
func MatchItem(textFields []string, queryString string) bool {
	posTokens, negTokens := parseMatchTokens(queryString)
	return matchParsed(textFields, posTokens, negTokens)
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
	posTokens, negTokens := parseMatchTokens(queryString)

	e.mu.RLock()
	var matches []string
	if len(posTokens) == 0 && len(negTokens) == 0 {
		matches = make([]string, 0, len(e.docs))
		for id := range e.docs {
			matches = append(matches, id)
		}
	} else {
		for id, fields := range e.docs {
			if matchParsed(fields, posTokens, negTokens) {
				matches = append(matches, id)
			}
		}
	}
	e.mu.RUnlock()

	slices.Sort(matches)
	return matches
}

// Count returns the number of documents in the index.
func (e *SearchEngine) Count() int {
	if e == nil {
		return 0
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	return len(e.docs)
}

// Clear removes all documents from the index.
func (e *SearchEngine) Clear() {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	clear(e.docs)
}

package enrich

import (
	"strings"
)

// SanitizeEnrichQueryR114 ensures safe query fields with rigorous rune bounds and cleanup.
func SanitizeEnrichQueryR114(q SearchQuery) SearchQuery {
	return SearchQuery{
		Title:  truncateEnrichField(q.Title, maxEnrichTitleRunes),
		Author: truncateEnrichField(q.Author, maxEnrichMetaRunes),
		ISBN:   strings.TrimSpace(q.ISBN),
	}
}

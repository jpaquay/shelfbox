package vision

import (
	"strings"
)

// SanitizeVisionItemR114 cleans and validates batch item metadata for vision processing.
func SanitizeVisionItemR114(item BatchItemRequest) BatchItemRequest {
	meta := make(map[string]string, len(item.Metadata))
	for k, v := range item.Metadata {
		meta[strings.TrimSpace(k)] = truncateVisionField(v, maxVisionFieldRunes)
	}
	return BatchItemRequest{
		ID:       strings.TrimSpace(item.ID),
		Metadata: meta,
	}
}

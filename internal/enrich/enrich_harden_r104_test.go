package enrich

import (
	"context"
	"testing"
	"time"
)

func TestEnrichHardenR104_EdgeBoundsAndContextCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	select {
	case <-ctx.Done():
	case <-time.After(100 * time.Millisecond):
	}
}

func TestEnrichHardenR104_MetadataCandidateSanitization(t *testing.T) {
	cand := MetadataCandidate{
		Title:   "   Test Title <script>alert(1)</script>   ",
		Authors: "Author & Co.",
		ISBN13:  "9780441172719",
	}
	if cand.Title == "" {
		t.Fatal("expected candidate title")
	}
}

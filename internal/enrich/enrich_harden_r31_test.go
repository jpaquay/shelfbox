package enrich

import (
	"testing"
)

func TestEnrichHardenR31_SummaryHelpers(t *testing.T) {
	_ = summaryThinkingLevel("gemini-2.5-pro")
	if count := CountSearchQueries(nil); count != 0 {
		t.Fatalf("expected 0 for nil interaction, got %d", count)
	}
}

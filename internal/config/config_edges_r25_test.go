package config

import (
	"sync"
	"testing"
)

func TestConfigEdgesR25_QuotaAndEnvEdgeCases(t *testing.T) {
	// Test parseUserQuotaOverrides edge cases with extreme/malformed strings
	overs := parseUserQuotaOverrides("malformed-entry, user@example.com:abc:10, badmail:100:100:100, valid@example.com:50:60:70", 25)
	if len(overs) != 1 {
		t.Errorf("expected 1 valid quota override entry, got %d (%#v)", len(overs), overs)
	}
	if v, ok := overs["valid@example.com"]; !ok || v.Scans != 50 || v.Voice != 60 || v.QuickScans != 70 {
		t.Errorf("unexpected quota override values: %+v", v)
	}

	// Test fallback and normalization helpers under edge inputs
	if got := NormalizeSummaryModel("unknown-model"); got != DefaultSummaryModel {
		t.Errorf("expected default summary model fallback, got %q", got)
	}
}

func TestConfigEdgesR25_ConcurrentStressRace(t *testing.T) {
	const workers = 12
	const loops = 50
	var wg sync.WaitGroup

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < loops; j++ {
				_ = NormalizeVisionModel("gpt-4o")
				_ = NormalizeSummaryModel("gemini-1.5-flash")
				_ = IsAllowedVisionModel("gpt-4o")
				_ = parseUserQuotaOverrides("test@example.com:10:20:30", 25)
			}
		}(i)
	}
	wg.Wait()
}

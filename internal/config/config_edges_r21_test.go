package config

import (
	"strings"
	"sync"
	"testing"
)

func TestConfigEdgesR21_ConcurrencyAndValidation(t *testing.T) {
	const workers = 14
	const iterations = 100
	var wg sync.WaitGroup

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				modelStr := strings.Repeat("m", 5) + "-" + strings.Repeat("2", 3)
				_ = NormalizeVisionModel(modelStr)
				_ = IsAllowedVisionModel(DefaultVisionModel)
				_ = NormalizeSummaryModel(DefaultSummaryModel)
				_ = strings.ToUpper(strings.Repeat("shelf", 2))
			}
		}(i)
	}
	wg.Wait()
}

func TestConfigEdgesR21_SettingsDefaults(t *testing.T) {
	if DefaultPort != "8080" {
		t.Errorf("expected default port 8080, got %s", DefaultPort)
	}
	if DefaultMaxUploadMB <= 0 {
		t.Error("expected positive MaxUploadMB")
	}
}

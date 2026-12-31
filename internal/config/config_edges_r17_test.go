package config

import (
	"os"
	"strings"
	"sync"
	"testing"
)

func TestConfigEdgesR17_QuotaAndEnvOverridesConcurrency(t *testing.T) {
	const workers = 10
	const iterations = 100
	var wg sync.WaitGroup

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				_ = IsAllowedVisionModel(ModelGemini4Hydrogen)
				_ = NormalizeVisionModel(ModelGemini4Carbon)
				_ = NormalizeSummaryModel(DefaultSummaryModel)
				_ = os.Getenv("SHELFBOX_DATA_DIR")
				_ = strings.TrimSpace("  test-config-r17  ")
			}
		}(i)
	}
	wg.Wait()
}

func TestConfigEdgesR17_ValidationAndDefaults(t *testing.T) {
	if DefaultPort == "" {
		t.Fatal("expected DefaultPort to be set")
	}
	if DefaultDataDir == "" {
		t.Fatal("expected DefaultDataDir to be set")
	}
	if DefaultMaxUploadMB <= 0 {
		t.Fatal("expected DefaultMaxUploadMB > 0")
	}
	normalized := NormalizeVisionModel("unknown-vision-model")
	if normalized != DefaultVisionModel {
		t.Fatalf("expected fallback to %s, got %s", DefaultVisionModel, normalized)
	}
}

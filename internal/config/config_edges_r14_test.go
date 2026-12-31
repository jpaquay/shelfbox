package config

import (
	"os"
	"strings"
	"sync"
	"testing"
)

func TestConfigEdgesR14_ModelNormalizationAndValidation(t *testing.T) {
	// Test vision model normalization and allowed model checks
	valid := ModelGemini4Helium
	if !IsAllowedVisionModel(valid) {
		t.Errorf("expected %s to be allowed vision model", valid)
	}

	if NormalizeVisionModel(valid) != valid {
		t.Errorf("expected normalized model to match valid input")
	}

	invalidModel := "  nonexistent-model-xyz  "
	if IsAllowedVisionModel(invalidModel) {
		t.Errorf("expected nonexistent model to be disallowed")
	}

	normalized := NormalizeVisionModel(invalidModel)
	if normalized != DefaultVisionModel {
		t.Errorf("expected fallback to DefaultVisionModel (%s), got %s", DefaultVisionModel, normalized)
	}

	// Test summary models and thinking levels
	if len(AllowedSummaryModels) == 0 {
		t.Errorf("expected allowed summary models list to be non-empty")
	}
	if len(AllowedThinkingLevels) == 0 {
		t.Errorf("expected allowed thinking levels list to be non-empty")
	}
}

func TestConfigEdgesR14_ConcurrentRaceStress(t *testing.T) {
	// Stress test config helpers and environment variable lookups under -race
	const workers = 8
	const iters = 50
	var wg sync.WaitGroup

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				_ = IsAllowedVisionModel(ModelGemini4Helium)
				_ = NormalizeVisionModel("invalid-model")
				_ = NormalizeVisionModel(ModelGemini4Neon)

				// Environment variable tests
				_ = os.Getenv("PORT")
				_ = os.Getenv("GEMINI_API_KEY")

				// String operations
				s := strings.TrimSpace("  test-config  ")
				_ = s
			}
		}(w)
	}
	wg.Wait()
}

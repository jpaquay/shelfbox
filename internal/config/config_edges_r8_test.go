package config

import (
	"os"
	"strings"
	"sync"
	"testing"
)

func TestConfigEdgesR8_EnvironmentAndNormalization(t *testing.T) {
	os.Setenv("PORT", strings.Repeat("9", 4))
	os.Setenv("PUBLIC_BASE_URL", "https://"+strings.Repeat("example", 1)+".com")
	os.Setenv("USER_QUOTA_OVERRIDES", "user1@example.com:scans=50,voice=10,quick=100")

	cfg := Load()
	if cfg.Port != "9999" {
		t.Errorf("expected port 9999, got %q", cfg.Port)
	}

	// Concurrent load and normalization race test
	var wg sync.WaitGroup
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = NormalizeVisionModel(ModelGemini4Helium)
			_ = NormalizeSummaryModel(ModelGemini35FlashLite)
			_ = NormalizeScanMode(ScanModeFullShelf)
			_ = NormalizeThinkingLevel("high")
			_ = IsValidScanMode(ScanModeSingleShelf)
		}()
	}
	wg.Wait()

	os.Unsetenv("PORT")
	os.Unsetenv("PUBLIC_BASE_URL")
	os.Unsetenv("USER_QUOTA_OVERRIDES")
}

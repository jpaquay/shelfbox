package config

import (
	"strings"
	"sync"
	"testing"
)

func TestConfigConcurrentLoadAndRaceR13(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("USER_QUOTA_OVERRIDES", "user1@example.com:10:20:30, invalid-override, user2@example.com:abc:xyz:99,   ")
	t.Setenv("GEMINI_VISION_MODEL", "   "+ModelGemini4Neon+"   ")
	t.Setenv("GEMINI_SUMMARY_MODEL", "unknown-summary-model")
	t.Setenv("GEMINI_LIVE_MODEL", "unknown-live-model")
	t.Setenv("SCAN_DEFAULT_MODE", "unknown-mode")
	t.Setenv("VISION_SINGLE_SHELF_RESOLUTION", "unknown-res")

	var wg sync.WaitGroup
	const workers = 16
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			cfg := Load()
			_ = cfg.EffectiveDefaultScanMode()
			_ = cfg.EffectiveScanMaxDim(ScanModeSingleShelf)
			_ = cfg.EffectiveScanMaxDim(ScanModeFullShelf)
			_ = cfg.EffectiveScanMaxDimQuickIdentify()
			_ = cfg.EffectiveScanMaxDimCover()
			_ = cfg.EffectiveScanPollIntervalMs()
			_ = cfg.EffectiveScanStreamKeepaliveSec()
			_ = cfg.EffectiveVisionResolution(ScanModeSingleShelf)
			_ = cfg.EffectiveVisionTileTimeoutSec()
			_ = cfg.EffectiveVisionTileRetryBaseMs()
			_ = cfg.EffectiveVisionTileWorkers()
			_ = cfg.EffectiveVisionBooksPerTile()
			_ = cfg.EffectiveVisionMaxTiles()
			_ = cfg.EffectiveVisionTriageTimeoutSec()
			_ = cfg.EffectiveVisionSingleTriageTimeoutSec()
			_ = cfg.EffectiveHTTPWriteTimeoutSec()
			_ = cfg.MaxUploadBytes()
			_ = NormalizeVisionModel("invalid")
			_ = NormalizeSummaryModel("invalid")
			_ = NormalizeLiveModel("invalid")
			_ = NormalizeThinkingLevel("invalid")
			_ = NormalizeScanMode("invalid")
			_ = NormalizeMediaResolution("invalid", "invalid")
		}(i)
	}
	wg.Wait()
}

func TestConfigQuotaOverridesEdgeCasesR13(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("USER_QUOTA_OVERRIDES", "test@example.com:5:10:15; other@example.com:20:25:30 , badformat, :1:2:3, "+strings.Repeat("x", 5)+"@example.com:10:10:10")
	cfg := Load()
	if len(cfg.UserQuotaOverrides) == 0 {
		t.Fatal("expected user quota overrides to be parsed")
	}
}

func TestConfigModelAndResolutionNormalizersR13(t *testing.T) {
	if got := NormalizeVisionModel("   "); got != DefaultVisionModel {
		t.Fatalf("expected default vision model, got %q", got)
	}
	if got := NormalizeSummaryModel("   "); got != DefaultSummaryModel {
		t.Fatalf("expected default summary model, got %q", got)
	}
	if got := NormalizeLiveModel("   "); got != DefaultLiveModel {
		t.Fatalf("expected default live model, got %q", got)
	}
	if got := NormalizeThinkingLevel("   "); got != DefaultGeminiSummaryThinkingLevel {
		t.Fatalf("expected default thinking level, got %q", got)
	}
	if got := NormalizeScanMode("   "); got != DefaultScanMode {
		t.Fatalf("expected default scan mode, got %q", got)
	}
	if got := NormalizeMediaResolution("   ", "   "); got != MediaResolutionHigh {
		t.Fatalf("expected default media resolution high, got %q", got)
	}
}

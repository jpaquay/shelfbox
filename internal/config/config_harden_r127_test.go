package config

import (
	"path/filepath"
	"slices"
	"sync"
	"testing"
)

func TestConfigEnvBoundariesAndDerivationsR127(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("DATA_DIR", "/tmp/shelfbox-r127")
	t.Setenv("ALLOW_SERVER_GEMINI_KEY", "false")
	t.Setenv("ENABLE_GEMINI_SEARCH_GROUNDING", "on")
	t.Setenv("GEMINI_SUMMARY_MAX_OUTPUT_TOKENS", "32")
	t.Setenv("ENRICH_MISSING_BATCH_LIMIT", "1")
	t.Setenv("VISION_TILE_MAX_RETRIES", "0")
	t.Setenv("STARTER_SCAN_LIMIT", "0")
	t.Setenv("STARTER_VOICE_LIMIT", "1000")
	t.Setenv("STARTER_QUICK_SCAN_LIMIT", "5000")
	t.Setenv("SERVER_DAILY_SCAN_CAP", "0")
	t.Setenv("SERVER_DAILY_VOICE_CAP", "100000")
	t.Setenv("SERVER_DAILY_QUICK_SCAN_CAP", "100000")
	t.Setenv("SERVER_DAILY_ENRICH_CAP", "0")
	t.Setenv("SERVER_DAILY_GROUNDING_CAP", "100000")
	t.Setenv("UNLIMITED_EMAILS", " \tADMIN@EXAMPLE.COM; one@example.com,\nbad@example.com, @nope.com, user@, a@b@c.com, two@example.com\t ")
	t.Setenv("ALLOWED_ORIGINS", "https://Case.Example.com, , \thttps://tab.example.com, https://bad.example.com\x07, https://valid.example.com/")

	cfg := Load()
	if cfg.CoversDir != filepath.Join("/tmp/shelfbox-r127", "covers") ||
		cfg.ScansDir != filepath.Join("/tmp/shelfbox-r127", "scans") ||
		cfg.DBPath != filepath.Join("/tmp/shelfbox-r127", "shelfbox.db") {
		t.Fatalf("unexpected derived paths: covers=%q scans=%q db=%q", cfg.CoversDir, cfg.ScansDir, cfg.DBPath)
	}
	if cfg.AllowServerGeminiKey || !cfg.EnableGeminiSearchGrounding {
		t.Fatalf("bool flags mismatch: allowServer=%v grounding=%v", cfg.AllowServerGeminiKey, cfg.EnableGeminiSearchGrounding)
	}
	if cfg.GeminiSummaryMaxOutputTokens != 32 || cfg.EnrichMissingBatchLimit != 1 || cfg.VisionTileMaxRetries != 0 {
		t.Fatalf("min boundary mismatch: tokens=%d batch=%d retries=%d", cfg.GeminiSummaryMaxOutputTokens, cfg.EnrichMissingBatchLimit, cfg.VisionTileMaxRetries)
	}
	if cfg.StarterScanLimit != 0 || cfg.StarterVoiceLimit != 1000 || cfg.StarterQuickScanLimit != 5000 {
		t.Fatalf("starter limits mismatch: %d/%d/%d", cfg.StarterScanLimit, cfg.StarterVoiceLimit, cfg.StarterQuickScanLimit)
	}
	if cfg.ServerDailyScanCap != 0 || cfg.ServerDailyVoiceCap != 100000 || cfg.ServerDailyQuickScanCap != 100000 || cfg.ServerDailyEnrichCap != 0 || cfg.ServerDailyGroundingCap != 100000 {
		t.Fatalf("daily caps mismatch: %d/%d/%d/%d/%d", cfg.ServerDailyScanCap, cfg.ServerDailyVoiceCap, cfg.ServerDailyQuickScanCap, cfg.ServerDailyEnrichCap, cfg.ServerDailyGroundingCap)
	}
	wantEmails := []string{"admin@example.com", "one@example.com", "two@example.com"}
	if !slices.Equal(cfg.UnlimitedEmails, wantEmails) {
		t.Fatalf("UnlimitedEmails = %#v, want %#v", cfg.UnlimitedEmails, wantEmails)
	}
	wantOrigins := []string{"https://Case.Example.com", "https://valid.example.com/"}
	if !slices.Equal(cfg.AllowedOrigins, wantOrigins) {
		t.Fatalf("AllowedOrigins = %#v, want %#v", cfg.AllowedOrigins, wantOrigins)
	}

	// Out-of-range, signed zero, and control chars fall back cleanly.
	clearConfigEnv(t)
	t.Setenv("DATA_DIR", "\u00a0/tmp/bad")
	t.Setenv("ALLOW_SERVER_GEMINI_KEY", "\u00a0false")
	t.Setenv("ENABLE_GEMINI_SEARCH_GROUNDING", "yes\n")
	t.Setenv("GEMINI_SUMMARY_MAX_OUTPUT_TOKENS", "31")
	t.Setenv("ENRICH_MISSING_BATCH_LIMIT", "0")
	t.Setenv("VISION_TILE_MAX_RETRIES", "6")
	t.Setenv("STARTER_SCAN_LIMIT", "-0")
	t.Setenv("STARTER_VOICE_LIMIT", "+1")
	t.Setenv("FIREBASE_PROJECT_ID", "")
	t.Setenv("FIRESTORE_PROJECT_ID", "")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "gcp-fallback-r127")
	cfg = Load()
	if cfg.DataDir != DefaultDataDir {
		t.Fatalf("DataDir fallback = %q, want %q", cfg.DataDir, DefaultDataDir)
	}
	if !cfg.AllowServerGeminiKey || cfg.EnableGeminiSearchGrounding {
		t.Fatalf("invalid bool fallback mismatch: allow=%v grounding=%v", cfg.AllowServerGeminiKey, cfg.EnableGeminiSearchGrounding)
	}
	if cfg.GeminiSummaryMaxOutputTokens != DefaultGeminiSummaryMaxOutputTokens ||
		cfg.EnrichMissingBatchLimit != DefaultEnrichMissingBatchLimit ||
		cfg.VisionTileMaxRetries != DefaultVisionTileMaxRetries ||
		cfg.StarterScanLimit != 5 || cfg.StarterVoiceLimit != 5 {
		t.Fatalf("int fallback mismatch: %+v", cfg)
	}
	if cfg.FirestoreProjectID != "gcp-fallback-r127" || cfg.FirebaseProjectID != "gcp-fallback-r127" {
		t.Fatalf("project fallback mismatch: fs=%q fb=%q", cfg.FirestoreProjectID, cfg.FirebaseProjectID)
	}
}

func TestConfigURLOverridesAndEffectiveFallbacksR127(t *testing.T) {
	// IPv6, percent-encoded paths, and trailing-slash/port canonicalization.
	urlCases := []struct {
		in   string
		want string
	}{
		{"https://[::1]:00443/app///", "https://[::1]:443/app"},
		{"http://[::1]:00080/api/", "http://[::1]:80/api"},
		{"https://example.com:00443/a%20b///", "https://example.com:443/a%20b"},
		{"https://example.com:00443/", "https://example.com:443"},
		{"  https://example.com/   ", "https://example.com"},
		{"https://example.com/a//b/", "https://example.com/a//b"},
		{"https://[::1]:", ""},
		{"https://example.com:65536/app", ""},
		{"https://example.com:+443/app", ""},
		{"https://example.com:80:90/app", ""},
		{"https://:443/app", ""},
		{"https://example.com/\u00a0", ""},
		{"http:example.com", ""},
		{"//example.com", ""},
		{"ftp://example.com", ""},
	}
	for _, tc := range urlCases {
		if got := normalizePublicBaseURL(tc.in); got != tc.want {
			t.Fatalf("normalizePublicBaseURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// parseUserQuotaOverrides strict edge cases.
	ov := parseUserQuotaOverrides(
		"ZERO@EXAMPLE.COM:0:0:0, half@example.com:0:0, over@example.com:9999:9999, "+
			"huge@example.com:999999999999999999999999:1, empty4@example.com:1:2:, "+
			"plus1@example.com:+1:2, plus2@example.com:1:+2, plus3@example.com:1:2:+3, "+
			"neg@example.com:1:2:-3, short@example.com:1, extra@example.com:1:2:3:4, "+
			"badutf@example.com"+string([]byte{0xff})+":1:2",
		12,
	)
	if len(ov) != 3 {
		t.Fatalf("expected 3 valid overrides, got %d: %#v", len(ov), ov)
	}
	if ov["zero@example.com"] != (UserQuotaOverride{Scans: 0, Voice: 0, QuickScans: 0}) {
		t.Fatalf("zero override mismatch: %+v", ov["zero@example.com"])
	}
	if ov["half@example.com"] != (UserQuotaOverride{Scans: 0, Voice: 0, QuickScans: 12}) {
		t.Fatalf("half override mismatch: %+v", ov["half@example.com"])
	}
	if ov["over@example.com"] != (UserQuotaOverride{Scans: 5000, Voice: 5000, QuickScans: 5000}) {
		t.Fatalf("over override mismatch: %+v", ov["over@example.com"])
	}

	// Out-of-bounds Effective* methods fall back to Default* constants.
	lowCfg := Config{
		MaxUploadMB:                  0,
		DefaultScanMode:              "invalid_mode",
		ScanMaxDimSingleShelf:        511,
		ScanMaxDimFullShelf:          511,
		ScanMaxDimQuickIdentify:      511,
		ScanMaxDimCover:              511,
		ScanPollIntervalMs:           499,
		ScanStreamKeepaliveSec:       1,
		VisionSingleShelfResolution:  "invalid",
		VisionFullShelfResolution:    "invalid",
		VisionTileTimeoutSec:         9,
		VisionTileRetryBaseMs:        99,
		VisionTileWorkers:            0,
		VisionBooksPerTile:           7,
		VisionMaxTiles:               0,
		VisionTriageTimeoutSec:       2,
		VisionSingleTriageTimeoutSec: 2,
		HTTPWriteTimeoutSec:          29,
	}
	if lowCfg.MaxUploadBytes() != int64(DefaultMaxUploadMB)*1024*1024 ||
		lowCfg.EffectiveDefaultScanMode() != DefaultScanMode ||
		lowCfg.EffectiveScanMaxDim("unknown") != DefaultScanMaxDimSingleShelf ||
		lowCfg.EffectiveScanMaxDim(ScanModeFullShelf) != DefaultScanMaxDimFullShelf ||
		lowCfg.EffectiveScanMaxDimQuickIdentify() != DefaultScanMaxDimQuickIdentify ||
		lowCfg.EffectiveScanMaxDimCover() != DefaultScanMaxDimCover ||
		lowCfg.EffectiveScanPollIntervalMs() != DefaultScanPollIntervalMs ||
		lowCfg.EffectiveScanStreamKeepaliveSec() != DefaultScanStreamKeepaliveSec ||
		lowCfg.EffectiveVisionResolution("unknown") != DefaultVisionSingleShelfResolution ||
		lowCfg.EffectiveVisionResolution(ScanModeFullShelf) != DefaultVisionFullShelfResolution ||
		lowCfg.EffectiveVisionTileTimeoutSec() != DefaultVisionTileTimeoutSec ||
		lowCfg.EffectiveVisionTileRetryBaseMs() != DefaultVisionTileRetryBaseMs ||
		lowCfg.EffectiveVisionTileWorkers() != DefaultVisionTileWorkers ||
		lowCfg.EffectiveVisionBooksPerTile() != DefaultVisionBooksPerTile ||
		lowCfg.EffectiveVisionMaxTiles() != DefaultVisionMaxTiles ||
		lowCfg.EffectiveVisionTriageTimeoutSec() != DefaultVisionTriageTimeoutSec ||
		lowCfg.EffectiveVisionSingleTriageTimeoutSec() != DefaultVisionSingleTriageTimeoutSec ||
		lowCfg.EffectiveHTTPWriteTimeoutSec() != DefaultHTTPWriteTimeoutSec {
		t.Fatal("Effective* methods failed to fall back below minimum bounds")
	}

	// NormalizeMediaResolution fallback chain when both res and fallback are invalid.
	if got := NormalizeMediaResolution("bad", "also_bad"); got != MediaResolutionHigh {
		t.Fatalf("NormalizeMediaResolution(bad, also_bad) = %q, want %q", got, MediaResolutionHigh)
	}
	if got := NormalizeMediaResolution("bad", "  LOW "); got != MediaResolutionLow {
		t.Fatalf("NormalizeMediaResolution(bad, LOW) = %q, want %q", got, MediaResolutionLow)
	}
}

func TestConfigR127ConcurrentRace(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("DATA_DIR", "/tmp/r127-race")
	t.Setenv("PUBLIC_BASE_URL", "https://[::1]:00443/app///")
	t.Setenv("GEMINI_SUMMARY_MAX_OUTPUT_TOKENS", "4096")
	t.Setenv("ENRICH_MISSING_BATCH_LIMIT", "5000")
	t.Setenv("VISION_TILE_MAX_RETRIES", "5")
	t.Setenv("UNLIMITED_EMAILS", "a@example.com; b@example.com")
	t.Setenv("USER_QUOTA_OVERRIDES", "u@example.com:0:0:0, v@example.com:2:3")

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				cfg := Load()
				if cfg.PublicBaseURL != "https://[::1]:443/app" || cfg.GeminiSummaryMaxOutputTokens != 4096 || cfg.EnrichMissingBatchLimit != 5000 || cfg.VisionTileMaxRetries != 5 {
					t.Errorf("unexpected cfg: %+v", cfg)
				}
				_ = normalizePublicBaseURL("https://example.com:00443/a%20b///")
				_ = parseUserQuotaOverrides("r@example.com:0:0:0", 10)
				_ = NormalizeMediaResolution("invalid", "low")
				_ = IsValidScanMode("FULL_SHELF")
				_ = cfg.EffectiveScanMaxDim("unknown")
			}
		}()
	}
	wg.Wait()
}

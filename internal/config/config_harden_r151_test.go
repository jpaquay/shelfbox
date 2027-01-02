package config

import (
	"slices"
	"sync"
	"testing"
)

func TestConfigR151_AIBackendAndFallbackChains(t *testing.T) {
	// Explicit GEMINI_SERVER_BACKEND="auto" or invalid non-empty value prevents
	// GOOGLE_GENAI_USE_VERTEXAI=true from overriding it.
	for _, tc := range []struct {
		name      string
		server    string
		aiBackend string
		useVertex string
		want      string
	}{
		{"explicit_auto_blocks_vertex_flag", "auto", "", "true", "auto"},
		{"explicit_bogus_blocks_vertex_flag", "bogus-backend", "", "true", "auto"},
		{"whitespace_server_falls_back_to_ai_backend", "   ", "vertexai", "false", "vertex"},
		{"empty_both_uses_vertex_flag", "", "", "true", "vertex"},
		{"empty_both_vertex_flag_off", "", "", "false", "auto"},
		{"api_key_alias", "API_KEY", "", "true", "aistudio"},
		{"gemini_alias", "gemini", "", "true", "aistudio"},
		{"aistudio_alias", "aistudio", "", "false", "aistudio"},
		{"vertex_alias", "VERTEX", "", "false", "vertex"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GEMINI_SERVER_BACKEND", tc.server)
			t.Setenv("AI_BACKEND", tc.aiBackend)
			t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", tc.useVertex)
			if got := Load().AIBackend; got != tc.want {
				t.Fatalf("AIBackend = %q, want %q", got, tc.want)
			}
		})
	}

	// VERTEX_PROJECT_ID and VERTEX_LOCATION fallback chains skip poisoned/empty values.
	t.Setenv("VERTEX_PROJECT_ID", "bad\x07proj")
	t.Setenv("VERTEX_AI_PROJECT", "\u00a0edge-space")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "gcp-fallback-r151")
	t.Setenv("FIRESTORE_PROJECT_ID", "fs-fallback-r151")
	t.Setenv("VERTEX_LOCATION", "   ")
	t.Setenv("VERTEX_AI_LOCATION", "bad\tloc")
	t.Setenv("GOOGLE_CLOUD_LOCATION", "")
	t.Setenv("GOOGLE_CLOUD_REGION", "europe-west1")
	cfg := Load()
	if cfg.VertexProjectID != "gcp-fallback-r151" {
		t.Fatalf("VertexProjectID = %q, want gcp-fallback-r151", cfg.VertexProjectID)
	}
	if cfg.VertexLocation != "europe-west1" {
		t.Fatalf("VertexLocation = %q, want europe-west1", cfg.VertexLocation)
	}

	// When GOOGLE_CLOUD_REGION is also invalid, VertexLocation falls back to DefaultVertexLocation.
	t.Setenv("GOOGLE_CLOUD_REGION", "bad\xffregion")
	if got := Load().VertexLocation; got != DefaultVertexLocation {
		t.Fatalf("VertexLocation fallback = %q, want %q", got, DefaultVertexLocation)
	}
}

func TestConfigR151_ModelCaseSensitivityAndEffectiveBounds(t *testing.T) {
	// Model allowlists are case-sensitive while scan mode, thinking level, and
	// media resolution normalizers lowercase inputs.
	if IsAllowedVisionModel("GEMINI-4-HELIUM") || NormalizeVisionModel("GEMINI-4-HELIUM") != DefaultVisionModel {
		t.Fatal("vision model allowlist should be case-sensitive")
	}
	if IsAllowedSummaryModel("GEMINI-3.5-FLASH-LITE") || NormalizeSummaryModel("GEMINI-3.5-FLASH-LITE") != DefaultSummaryModel {
		t.Fatal("summary model allowlist should be case-sensitive")
	}
	if IsAllowedLiveModel("GEMINI-LIVE-1") || NormalizeLiveModel("GEMINI-LIVE-1") != DefaultLiveModel {
		t.Fatal("live model allowlist should be case-sensitive")
	}
	if !IsValidScanMode("FULL_SHELF") || NormalizeScanMode("FULL_SHELF") != ScanModeFullShelf {
		t.Fatal("scan mode normalization should be case-insensitive")
	}
	if NormalizeThinkingLevel("  HIGH ") != "high" || NormalizeThinkingLevel("extreme") != DefaultGeminiSummaryThinkingLevel {
		t.Fatal("thinking level normalization mismatch")
	}
	if NormalizeMediaResolution(" ULTRA_HIGH ", MediaResolutionLow) != MediaResolutionUltraHigh {
		t.Fatal("media resolution normalization should be case-insensitive")
	}
	if NormalizeMediaResolution("bogus", "also-bogus") != MediaResolutionHigh {
		t.Fatal("NormalizeMediaResolution with two invalid inputs should return MediaResolutionHigh")
	}

	// Zero-value and out-of-range Config values fall back to exported defaults across all Effective* helpers.
	zero := Config{}
	if zero.MaxUploadBytes() != int64(DefaultMaxUploadMB)*1024*1024 {
		t.Fatalf("zero MaxUploadBytes = %d", zero.MaxUploadBytes())
	}
	if zero.EffectiveDefaultScanMode() != DefaultScanMode {
		t.Fatalf("zero EffectiveDefaultScanMode = %q", zero.EffectiveDefaultScanMode())
	}
	if zero.EffectiveScanMaxDim(ScanModeSingleShelf) != DefaultScanMaxDimSingleShelf ||
		zero.EffectiveScanMaxDim(ScanModeFullShelf) != DefaultScanMaxDimFullShelf ||
		zero.EffectiveScanMaxDim("unknown") != DefaultScanMaxDimSingleShelf {
		t.Fatal("zero EffectiveScanMaxDim mismatch")
	}
	if zero.EffectiveScanMaxDimQuickIdentify() != DefaultScanMaxDimQuickIdentify ||
		zero.EffectiveScanMaxDimCover() != DefaultScanMaxDimCover ||
		zero.EffectiveScanPollIntervalMs() != DefaultScanPollIntervalMs ||
		zero.EffectiveScanStreamKeepaliveSec() != DefaultScanStreamKeepaliveSec {
		t.Fatal("zero scan Effective* defaults mismatch")
	}
	if zero.EffectiveVisionResolution(ScanModeSingleShelf) != DefaultVisionSingleShelfResolution ||
		zero.EffectiveVisionResolution(ScanModeFullShelf) != DefaultVisionFullShelfResolution {
		t.Fatal("zero EffectiveVisionResolution mismatch")
	}
	if zero.EffectiveVisionTileTimeoutSec() != DefaultVisionTileTimeoutSec ||
		zero.EffectiveVisionTileRetryBaseMs() != DefaultVisionTileRetryBaseMs ||
		zero.EffectiveVisionTileWorkers() != DefaultVisionTileWorkers ||
		zero.EffectiveVisionBooksPerTile() != DefaultVisionBooksPerTile ||
		zero.EffectiveVisionMaxTiles() != DefaultVisionMaxTiles ||
		zero.EffectiveVisionTriageTimeoutSec() != DefaultVisionTriageTimeoutSec ||
		zero.EffectiveVisionSingleTriageTimeoutSec() != DefaultVisionSingleTriageTimeoutSec ||
		zero.EffectiveHTTPWriteTimeoutSec() != DefaultHTTPWriteTimeoutSec {
		t.Fatal("zero vision/HTTP Effective* defaults mismatch")
	}

	high := Config{
		MaxUploadMB:                  101,
		ScanMaxDimSingleShelf:        10001,
		ScanMaxDimFullShelf:          511,
		ScanMaxDimQuickIdentify:      10001,
		ScanMaxDimCover:              511,
		ScanPollIntervalMs:           499,
		ScanStreamKeepaliveSec:       61,
		VisionTileTimeoutSec:         301,
		VisionTileRetryBaseMs:        99,
		VisionTileWorkers:            13,
		VisionBooksPerTile:           7,
		VisionMaxTiles:               25,
		VisionTriageTimeoutSec:       2,
		VisionSingleTriageTimeoutSec: 61,
		HTTPWriteTimeoutSec:          29,
	}
	if high.MaxUploadBytes() != int64(DefaultMaxUploadMB)*1024*1024 ||
		high.EffectiveScanMaxDim(ScanModeSingleShelf) != DefaultScanMaxDimSingleShelf ||
		high.EffectiveScanMaxDim(ScanModeFullShelf) != DefaultScanMaxDimFullShelf ||
		high.EffectiveScanMaxDimQuickIdentify() != DefaultScanMaxDimQuickIdentify ||
		high.EffectiveScanMaxDimCover() != DefaultScanMaxDimCover ||
		high.EffectiveScanPollIntervalMs() != DefaultScanPollIntervalMs ||
		high.EffectiveScanStreamKeepaliveSec() != DefaultScanStreamKeepaliveSec ||
		high.EffectiveVisionTileTimeoutSec() != DefaultVisionTileTimeoutSec ||
		high.EffectiveVisionTileRetryBaseMs() != DefaultVisionTileRetryBaseMs ||
		high.EffectiveVisionTileWorkers() != DefaultVisionTileWorkers ||
		high.EffectiveVisionBooksPerTile() != DefaultVisionBooksPerTile ||
		high.EffectiveVisionMaxTiles() != DefaultVisionMaxTiles ||
		high.EffectiveVisionTriageTimeoutSec() != DefaultVisionTriageTimeoutSec ||
		high.EffectiveVisionSingleTriageTimeoutSec() != DefaultVisionSingleTriageTimeoutSec ||
		high.EffectiveHTTPWriteTimeoutSec() != DefaultHTTPWriteTimeoutSec {
		t.Fatal("out-of-range Effective* helpers did not fall back to defaults")
	}
}

func TestConfigR151_QuotaClampingBoolIntURLAndConcurrentRace(t *testing.T) {
	// Clamping boundaries and duplicate-key overwrite semantics in parseUserQuotaOverrides.
	raw := "dup@example.test:1:2:3, dup@example.test:10:6000, dup@example.test:bad:val, cap@example.test:6000:7000:8000, small@example.test:2:3\t"
	got := parseUserQuotaOverrides(raw, 25)
	if len(got) != 3 {
		t.Fatalf("parseUserQuotaOverrides len = %d, want 3: %+v", len(got), got)
	}
	if d := got["dup@example.test"]; d.Scans != 10 || d.Voice != 5000 || d.QuickScans != 50 {
		t.Fatalf("dup override mismatch: %+v (want 10/5000/50)", d)
	}
	if c := got["cap@example.test"]; c.Scans != 5000 || c.Voice != 5000 || c.QuickScans != 5000 {
		t.Fatalf("cap override mismatch: %+v (want 5000/5000/5000)", c)
	}
	if s := got["small@example.test"]; s.Scans != 2 || s.Voice != 3 || s.QuickScans != 25 {
		t.Fatalf("small override mismatch: %+v (want 2/3/25)", s)
	}
	// Negative defaultQuickScans clamps to 0; >5000 clamps to 5000.
	if neg := parseUserQuotaOverrides("z@example.test:0:0", -10); neg["z@example.test"].QuickScans != 0 {
		t.Fatalf("negative defaultQuickScans = %+v", neg)
	}
	if over := parseUserQuotaOverrides("o@example.test:0:0", 9000); over["o@example.test"].QuickScans != 5000 {
		t.Fatalf("over defaultQuickScans = %+v", over)
	}
	// Newline inside entry poisons that entry via hasControlChar.
	if poisoned := parseUserQuotaOverrides("bad@example.test:1:2\n,ok@example.test:3:4", 10); len(poisoned) != 1 || poisoned["ok@example.test"].Scans != 3 {
		t.Fatalf("newline-poisoned overrides = %+v", poisoned)
	}

	// getEnvInt sign and overflow behavior.
	for _, tc := range []struct {
		raw    string
		minVal int
		maxVal int
		want   int
	}{
		{"-0", 0, 10, 7},
		{"+5", 0, 10, 7},
		{"-2", -5, 5, -2},
		{"+2", -5, 5, 2},
		{"99999999999999999999999999", 0, 100, 7},
		{"5\t", 0, 10, 7},
		{" 5 ", 0, 10, 5},
	} {
		t.Setenv("TEST_INT_R151", tc.raw)
		if got := getEnvInt("TEST_INT_R151", 7, tc.minVal, tc.maxVal); got != tc.want {
			t.Errorf("getEnvInt(%q, min=%d) = %d, want %d", tc.raw, tc.minVal, got, tc.want)
		}
	}

	// getEnvBool full matrix.
	for _, truthy := range []string{"true", "TRUE", "1", "yes", " ON "} {
		t.Setenv("TEST_BOOL_R151", truthy)
		if !getEnvBool("TEST_BOOL_R151", false) {
			t.Errorf("getEnvBool(%q, false) = false, want true", truthy)
		}
	}
	for _, falsy := range []string{"false", "FALSE", "0", "no", " off "} {
		t.Setenv("TEST_BOOL_R151", falsy)
		if getEnvBool("TEST_BOOL_R151", true) {
			t.Errorf("getEnvBool(%q, true) = true, want false", falsy)
		}
	}
	for _, fallbackVal := range []string{"maybe", "true\t", "true\n"} {
		t.Setenv("TEST_BOOL_R151", fallbackVal)
		if !getEnvBool("TEST_BOOL_R151", true) || getEnvBool("TEST_BOOL_R151", false) {
			t.Errorf("getEnvBool(%q) did not return fallback", fallbackVal)
		}
	}

	// normalizePublicBaseURL extra edges and idempotence.
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{"https://@example.test/base", ""},
		{"https://example.test:99999999999999999999999999/", ""},
		{"http://[2001:db8::1]:0000080/a/b///", "http://[2001:db8::1]:80/a/b"},
		{"https://example.test/path%20with%20space/", "https://example.test/path%20with%20space"},
		{"https://example.test/\u00a0path", ""},
	} {
		out := normalizePublicBaseURL(tc.raw)
		if out != tc.want {
			t.Errorf("normalizePublicBaseURL(%q) = %q, want %q", tc.raw, out, tc.want)
		}
		if out != "" && normalizePublicBaseURL(out) != out {
			t.Errorf("normalizePublicBaseURL(%q) not idempotent", out)
		}
	}

	// Concurrent -race check over pure helpers and Config methods.
	cfg := Config{
		MaxUploadMB:               25,
		VisionTileWorkers:         6,
		DefaultScanMode:           "FULL_SHELF",
		VisionFullShelfResolution: "ULTRA_HIGH",
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 60 {
				if normalizeAIBackend("vertexai") != "vertex" {
					t.Error("normalizeAIBackend mismatch")
					return
				}
				if !slices.Contains(AllowedMediaResolutions, cfg.EffectiveVisionResolution(ScanModeFullShelf)) {
					t.Error("EffectiveVisionResolution mismatch")
					return
				}
				if cfg.EffectiveVisionTileWorkers() != 6 || cfg.EffectiveDefaultScanMode() != ScanModeFullShelf {
					t.Error("Config effective mismatch")
					return
				}
				ov := parseUserQuotaOverrides("r151@example.test:4:5", 10)
				if ov["r151@example.test"].QuickScans != 20 {
					t.Error("parseUserQuotaOverrides mismatch")
					return
				}
			}
		}()
	}
	wg.Wait()
}

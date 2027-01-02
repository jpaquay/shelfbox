package config

import (
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestConfigHardenR130_SecretPortHostAndURLValidation(t *testing.T) {
	// getEnvSecretNoControl edges.
	secretKey := "SHELFBOX_R130_SECRET_TEST"
	t.Setenv(secretKey, "  \t\r\n dummy-value-r130 \r\n\t ")
	if got := getEnvSecretNoControl(secretKey); got != "dummy-value-r130" {
		t.Fatalf("getEnvSecretNoControl trim = %q", got)
	}
	for _, bad := range []string{
		"dummy\x07value",
		"dummy\nvalue",
		"dummy" + string([]byte{0xff}) + "value",
		"\u00a0dummy",
		"dummy\u2003",
	} {
		t.Setenv(secretKey, bad)
		if got := getEnvSecretNoControl(secretKey); got != "" {
			t.Fatalf("getEnvSecretNoControl(%q) = %q, want empty", bad, got)
		}
	}

	// getEnvNoControl rejects unicode edge space and control chars, allows interior ASCII space.
	envKey := "SHELFBOX_R130_VAL_TEST"
	t.Setenv(envKey, "hello world")
	if got := getEnvNoControl(envKey, "fallback"); got != "hello world" {
		t.Fatalf("getEnvNoControl interior space = %q", got)
	}
	for _, bad := range []string{"\u00a0abc", "abc\u00a0", "a\x07b", "a\tb", string([]byte{0xfe})} {
		t.Setenv(envKey, bad)
		if got := getEnvNoControl(envKey, "fallback"); got != "fallback" {
			t.Fatalf("getEnvNoControl(%q) = %q, want fallback", bad, got)
		}
	}

	// Port normalization and boundaries.
	portCases := []struct {
		in   string
		want string
	}{
		{"1", "1"},
		{"65535", "65535"},
		{"00080", "80"},
		{" 443 ", "443"},
		{"\t443\t", DefaultPort},
		{"0", DefaultPort},
		{"65536", DefaultPort},
		{"+80", DefaultPort},
		{"-80", DefaultPort},
		{"80a", DefaultPort},
		{"80\n", DefaultPort},
		{"", DefaultPort},
	}
	for _, tc := range portCases {
		if got := normalizePort(tc.in); got != tc.want {
			t.Fatalf("normalizePort(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// Public base URL canonicalization and rejection matrix.
	urlCases := []struct {
		in   string
		want string
	}{
		{"https://app.example.test///", "https://app.example.test"},
		{"http://app.example.test:00080/sub/", "http://app.example.test:80/sub"},
		{"https://[::1]:00443/v1/", "https://[::1]:443/v1"},
		{"https://app.example.test?a=1", ""},
		{"https://app.example.test?", ""},
		{"https://app.example.test#frag", ""},
		{"https://user:pass@app.example.test", ""},
		{"https:app.example.test", ""},
		{"https://app.example.test\\", ""},
		{"https://app.example.test/with space", ""},
		{"https://app.example.test:", ""},
		{"https://app.example.test:0", ""},
		{"https://app.example.test:65536", ""},
		{"https://app.example.test/" + string([]byte{0xff}), ""},
		{"https://app.example.test/\x07", ""},
		{"ftp://app.example.test", ""},
		{"", ""},
	}
	for _, tc := range urlCases {
		if got := normalizePublicBaseURL(tc.in); got != tc.want {
			t.Fatalf("normalizePublicBaseURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestConfigHardenR130_BackendModelAndQuotaNormalization(t *testing.T) {
	// AI backend normalization and GOOGLE_GENAI_USE_VERTEXAI precedence.
	backendCases := map[string]string{
		"vertex":     "vertex",
		"VERTEXAI":   "vertex",
		"aistudio":   "aistudio",
		"gemini":     "aistudio",
		"api_key":    "aistudio",
		"unexpected": DefaultAIBackend,
		"":           DefaultAIBackend,
	}
	for in, want := range backendCases {
		if got := normalizeAIBackend(in); got != want {
			t.Fatalf("normalizeAIBackend(%q) = %q, want %q", in, got, want)
		}
	}

	clearConfigEnv(t)
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "true")
	if cfg := Load(); cfg.AIBackend != "vertex" {
		t.Fatalf("expected GOOGLE_GENAI_USE_VERTEXAI=true to select vertex, got %q", cfg.AIBackend)
	}
	t.Setenv("GEMINI_SERVER_BACKEND", "aistudio")
	if cfg := Load(); cfg.AIBackend != "aistudio" {
		t.Fatalf("expected explicit GEMINI_SERVER_BACKEND=aistudio to override vertex flag, got %q", cfg.AIBackend)
	}

	// Model, thinking level, scan mode, and media resolution normalizers.
	if got := NormalizeVisionModel(" " + ModelGemini4Neon + " "); got != ModelGemini4Neon {
		t.Fatalf("NormalizeVisionModel valid = %q", got)
	}
	if got := NormalizeVisionModel("unknown-model"); got != DefaultVisionModel {
		t.Fatalf("NormalizeVisionModel fallback = %q", got)
	}
	if got := NormalizeSummaryModel("unknown-summary"); got != DefaultSummaryModel {
		t.Fatalf("NormalizeSummaryModel fallback = %q", got)
	}
	if got := NormalizeLiveModel("unknown-live"); got != DefaultLiveModel {
		t.Fatalf("NormalizeLiveModel fallback = %q", got)
	}
	if got := NormalizeThinkingLevel("  HIGH "); got != "high" {
		t.Fatalf("NormalizeThinkingLevel = %q", got)
	}
	if got := NormalizeThinkingLevel("extreme"); got != DefaultGeminiSummaryThinkingLevel {
		t.Fatalf("NormalizeThinkingLevel fallback = %q", got)
	}
	if got := NormalizeScanMode("FULL_SHELF"); got != ScanModeFullShelf {
		t.Fatalf("NormalizeScanMode = %q", got)
	}
	if got := NormalizeScanMode("panoramic"); got != DefaultScanMode {
		t.Fatalf("NormalizeScanMode fallback = %q", got)
	}
	if got := NormalizeMediaResolution("invalid", "also-invalid"); got != MediaResolutionHigh {
		t.Fatalf("NormalizeMediaResolution double fallback = %q", got)
	}
	if got := NormalizeMediaResolution("invalid", "LOW"); got != MediaResolutionLow {
		t.Fatalf("NormalizeMediaResolution fallback = %q", got)
	}

	// Effective* getters clamp out-of-range struct values safely.
	badCfg := Config{
		MaxUploadMB:                  999,
		DefaultScanMode:              "invalid",
		ScanMaxDimSingleShelf:        1,
		ScanMaxDimFullShelf:          99999,
		ScanMaxDimQuickIdentify:      0,
		ScanMaxDimCover:              -5,
		ScanPollIntervalMs:           10,
		ScanStreamKeepaliveSec:       999,
		VisionSingleShelfResolution:  "invalid",
		VisionFullShelfResolution:    "invalid",
		VisionTileTimeoutSec:         1,
		VisionTileRetryBaseMs:        1,
		VisionTileWorkers:            999,
		VisionBooksPerTile:           1,
		VisionMaxTiles:               999,
		VisionTriageTimeoutSec:       1,
		VisionSingleTriageTimeoutSec: 999,
		HTTPWriteTimeoutSec:          1,
	}
	if badCfg.MaxUploadBytes() != int64(DefaultMaxUploadMB)*1024*1024 ||
		badCfg.EffectiveDefaultScanMode() != DefaultScanMode ||
		badCfg.EffectiveScanMaxDim(ScanModeSingleShelf) != DefaultScanMaxDimSingleShelf ||
		badCfg.EffectiveScanMaxDim(ScanModeFullShelf) != DefaultScanMaxDimFullShelf ||
		badCfg.EffectiveScanMaxDimQuickIdentify() != DefaultScanMaxDimQuickIdentify ||
		badCfg.EffectiveScanMaxDimCover() != DefaultScanMaxDimCover ||
		badCfg.EffectiveScanPollIntervalMs() != DefaultScanPollIntervalMs ||
		badCfg.EffectiveScanStreamKeepaliveSec() != DefaultScanStreamKeepaliveSec ||
		badCfg.EffectiveVisionResolution(ScanModeSingleShelf) != DefaultVisionSingleShelfResolution ||
		badCfg.EffectiveVisionResolution(ScanModeFullShelf) != DefaultVisionFullShelfResolution ||
		badCfg.EffectiveVisionTileTimeoutSec() != DefaultVisionTileTimeoutSec ||
		badCfg.EffectiveVisionTileRetryBaseMs() != DefaultVisionTileRetryBaseMs ||
		badCfg.EffectiveVisionTileWorkers() != DefaultVisionTileWorkers ||
		badCfg.EffectiveVisionBooksPerTile() != DefaultVisionBooksPerTile ||
		badCfg.EffectiveVisionMaxTiles() != DefaultVisionMaxTiles ||
		badCfg.EffectiveVisionTriageTimeoutSec() != DefaultVisionTriageTimeoutSec ||
		badCfg.EffectiveVisionSingleTriageTimeoutSec() != DefaultVisionSingleTriageTimeoutSec ||
		badCfg.EffectiveHTTPWriteTimeoutSec() != DefaultHTTPWriteTimeoutSec {
		t.Fatalf("Effective* getters did not fall back as expected for %+v", badCfg)
	}

	// parseUserQuotaOverrides mixed separators, clamping, and negative defaultQuickScans.
	ov := parseUserQuotaOverrides("a@example.test:2:3; B@example.test:9000:9000\tbad@example.test:1:2\x07, c@example.test:4:5:6", -10)
	if len(ov) != 3 {
		t.Fatalf("override count = %d, want 3 (%+v)", len(ov), ov)
	}
	if ov["a@example.test"] != (UserQuotaOverride{Scans: 2, Voice: 3, QuickScans: 10}) {
		t.Fatalf("a override = %+v", ov["a@example.test"])
	}
	if ov["b@example.test"] != (UserQuotaOverride{Scans: 5000, Voice: 5000, QuickScans: 5000}) {
		t.Fatalf("b override = %+v", ov["b@example.test"])
	}
	if ov["c@example.test"] != (UserQuotaOverride{Scans: 4, Voice: 5, QuickScans: 6}) {
		t.Fatalf("c override = %+v", ov["c@example.test"])
	}
	if parseUserQuotaOverrides("   ; , \t  ", 25) != nil {
		t.Fatal("expected empty/delimiter-only overrides to return nil")
	}
	if !slices.Contains(AllowedVisionModels, DefaultVisionModel) {
		t.Fatal("DefaultVisionModel must be in AllowedVisionModels")
	}
}

func TestConfigHardenR130_ConcurrentHelpersRace(t *testing.T) {
	t.Parallel()

	cfg := Config{
		MaxUploadMB:         25,
		DefaultScanMode:     ScanModeFullShelf,
		ScanMaxDimFullShelf: 3200,
		VisionTileWorkers:   4,
	}
	const workers = 12
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				if normalizePort("00443") != "443" {
					t.Errorf("worker %d bad port", id)
				}
				if normalizePublicBaseURL("https://[::1]:00443/x/") != "https://[::1]:443/x" {
					t.Errorf("worker %d bad url", id)
				}
				ov := parseUserQuotaOverrides(strings.Repeat("u@example.test:1:2,", 2)+"x@example.test:3:4:5", 10)
				if ov["x@example.test"].QuickScans != 5 {
					t.Errorf("worker %d bad override", id)
				}
				if NormalizeVisionModel(ModelGemini4Helium) != ModelGemini4Helium {
					t.Errorf("worker %d bad vision model", id)
				}
				if cfg.EffectiveVisionTileWorkers() != 4 || cfg.EffectiveScanMaxDim(ScanModeFullShelf) != 3200 {
					t.Errorf("worker %d bad effective config", id)
				}
			}
		}(i)
	}
	wg.Wait()
}

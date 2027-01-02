package config

import (
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestConfigHardenR135_PublicBaseURLAndHostValidation(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"empty", "", ""},
		{"https_trimmed", "  https://example.test/app///  ", "https://example.test/app"},
		{"http_with_port", "http://example.test:8080/", "http://example.test:8080"},
		{"canonicalize_leading_zero_port", "https://example.test:00443/app/", "https://example.test:443/app"},
		{"ipv6_literal_host", "https://[::1]:8443/", "https://[::1]:8443"},
		{"reject_ftp", "ftp://example.test", ""},
		{"reject_javascript", "javascript:alert(1)", ""},
		{"reject_userinfo", "https://user:pass@example.test", ""},
		{"reject_query", "https://example.test?a=1", ""},
		{"reject_force_query", "https://example.test?", ""},
		{"reject_fragment", "https://example.test#frag", ""},
		{"reject_backslash", `https://example.test\path`, ""},
		{"reject_trailing_colon", "https://example.test:", ""},
		{"reject_port_zero", "https://example.test:0", ""},
		{"reject_port_overflow", "https://example.test:65536", ""},
		{"reject_port_alpha", "https://example.test:abc", ""},
		{"reject_internal_space", "https://example.test/with space", ""},
		{"reject_control_char", "https://example.test\r\n", ""},
		{"reject_invalid_utf8", "https://example.test/\xff", ""},
		{"reject_opaque", "https:example.test", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := normalizePublicBaseURL(tc.raw); got != tc.want {
				t.Fatalf("normalizePublicBaseURL(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestConfigHardenR135_PortEnvParsingAndLoadSanitization(t *testing.T) {
	portCases := []struct {
		raw  string
		want string
	}{
		{"", DefaultPort},
		{"0", DefaultPort},
		{"65536", DefaultPort},
		{"-80", DefaultPort},
		{"+80", DefaultPort},
		{"80.0", DefaultPort},
		{"8080\x00", DefaultPort},
		{"08080", "8080"},
		{" 443\t", DefaultPort},
		{" 443 ", "443"},
	}
	for _, tc := range portCases {
		if got := normalizePort(tc.raw); got != tc.want {
			t.Fatalf("normalizePort(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	t.Run("secret_and_env_control_guards", func(t *testing.T) {
		t.Setenv("TEST_SECRET_OK", "  dummy-secret-value-0001  \r\n")
		if got := getEnvSecretNoControl("TEST_SECRET_OK"); got != "dummy-secret-value-0001" {
			t.Fatalf("unexpected secret: %q", got)
		}
		t.Setenv("TEST_SECRET_CTRL", "dummy\x07secret")
		if got := getEnvSecretNoControl("TEST_SECRET_CTRL"); got != "" {
			t.Fatalf("expected empty secret for control char, got %q", got)
		}
		t.Setenv("TEST_SECRET_NBSP", "\u00a0dummy-secret")
		if got := getEnvSecretNoControl("TEST_SECRET_NBSP"); got != "" {
			t.Fatalf("expected empty secret for edge NBSP, got %q", got)
		}
		t.Setenv("TEST_SECRET_UTF8", "dummy-\xff-secret")
		if got := getEnvSecretNoControl("TEST_SECRET_UTF8"); got != "" {
			t.Fatalf("expected empty secret for invalid UTF-8, got %q", got)
		}
		t.Setenv("TEST_ENV_NBSP", "val\u00a0")
		if got := getEnvNoControl("TEST_ENV_NBSP", "fallback"); got != "fallback" {
			t.Fatalf("expected fallback for edge NBSP, got %q", got)
		}
		t.Setenv("TEST_ENV_CTRL", "val\tbad")
		if got := getEnvNoControl("TEST_ENV_CTRL", "fallback"); got != "fallback" {
			t.Fatalf("expected fallback for control char, got %q", got)
		}
	})

	t.Run("quota_overrides_boundaries", func(t *testing.T) {
		raw := strings.Join([]string{
			"Reader@Example.test:10:5",
			"Power@Example.test:9000:8000:9999",
			"bad-no-at:1:2",
			"a@b@c:1:2",
			"signed@example.test:+1:2",
			"neg@example.test:1:-2",
			"negq@example.test:1:2:-3",
			"arity2@example.test:1",
			"arity5@example.test:1:2:3:4",
			"ctrl@example.test:1\x00:2",
		}, ", ")
		got := parseUserQuotaOverrides(raw, 25)
		if len(got) != 2 {
			t.Fatalf("expected 2 valid overrides, got %+v", got)
		}
		r := got["reader@example.test"]
		if r.Scans != 10 || r.Voice != 5 || r.QuickScans != 50 {
			t.Fatalf("unexpected reader override: %+v", r)
		}
		p := got["power@example.test"]
		if p.Scans != 5000 || p.Voice != 5000 || p.QuickScans != 5000 {
			t.Fatalf("expected clamped power override, got %+v", p)
		}
		if parseUserQuotaOverrides("invalid-only, bad@:1:2", 25) != nil {
			t.Fatal("expected nil map when all entries invalid")
		}
	})

	t.Run("load_sanitization", func(t *testing.T) {
		t.Setenv("STORAGE_BACKEND", "postgres")
		t.Setenv("AUTH_MODE", "basic")
		t.Setenv("GEMINI_SERVER_BACKEND", "")
		t.Setenv("AI_BACKEND", "")
		t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "true")
		t.Setenv("ALLOWED_ORIGINS", "https://app.example.test, https://bad origin.test, https://ctrl\r.test, https://utf8\xff.test")
		t.Setenv("UNLIMITED_EMAILS", "Admin@Example.test; bad@@example.test; ctrl\n@example.test; space @example.test")
		t.Setenv("MAX_UPLOAD_MB", "+25")
		t.Setenv("PUBLIC_BASE_URL", "https://user:pass@example.test")
		t.Setenv("GEMINI_API_KEY", "dummy\nkey")
		t.Setenv("SESSION_SECRET", strings.Repeat("s", 32))
		t.Setenv("KEY_ENCRYPTION_SECRET", "  "+strings.Repeat("k", 32)+"  ")

		cfg := Load()
		if cfg.StorageBackend != "sqlite" || cfg.AuthMode != "none" {
			t.Fatalf("unexpected safe fallbacks: backend=%q auth=%q", cfg.StorageBackend, cfg.AuthMode)
		}
		if cfg.AIBackend != "vertex" {
			t.Fatalf("AIBackend = %q, want vertex", cfg.AIBackend)
		}
		if !slices.Equal(cfg.AllowedOrigins, []string{"https://app.example.test"}) {
			t.Fatalf("AllowedOrigins = %v", cfg.AllowedOrigins)
		}
		if !slices.Equal(cfg.UnlimitedEmails, []string{"admin@example.test"}) {
			t.Fatalf("UnlimitedEmails = %v", cfg.UnlimitedEmails)
		}
		if cfg.MaxUploadMB != DefaultMaxUploadMB {
			t.Fatalf("MaxUploadMB = %d, want default %d", cfg.MaxUploadMB, DefaultMaxUploadMB)
		}
		if cfg.PublicBaseURL != "" || cfg.GeminiAPIKey != "" {
			t.Fatalf("expected sanitized empty URL/key, got url=%q key=%q", cfg.PublicBaseURL, cfg.GeminiAPIKey)
		}
		if len(cfg.KeyEncryptionSecret) != 32 {
			t.Fatalf("expected trimmed 32-byte key secret, got len=%d", len(cfg.KeyEncryptionSecret))
		}
	})
}

func TestConfigHardenR135_ConcurrentConfigHelpersRace(t *testing.T) {
	cfg := Config{
		MaxUploadMB:                  999,
		DefaultScanMode:              "invalid",
		ScanMaxDimSingleShelf:        100,
		ScanMaxDimFullShelf:          20000,
		VisionSingleShelfResolution:  "bogus",
		VisionFullShelfResolution:    "ULTRA_HIGH",
		VisionTileWorkers:            0,
		HTTPWriteTimeoutSec:          5,
		ScanStreamKeepaliveSec:       1,
		VisionTriageTimeoutSec:       999,
		VisionSingleTriageTimeoutSec: -5,
	}

	var wg sync.WaitGroup
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				_ = normalizePublicBaseURL("https://example.test:00443/app/")
				_ = normalizePublicBaseURL("https://user:pass@example.test")
				_ = normalizePort("08080")
				_ = parseUserQuotaOverrides("user1@example.test:5:10:20, bad@:x:y", 10)
				_ = isValidEmailAddr("user1@example.test")
				_ = NormalizeVisionModel("unknown")
				_ = NormalizeSummaryModel(ModelGemini35FlashLite)
				_ = NormalizeLiveModel("unknown")
				_ = NormalizeThinkingLevel("HIGH")
				if cfg.MaxUploadBytes() != int64(DefaultMaxUploadMB)*1024*1024 {
					t.Error("unexpected MaxUploadBytes")
					return
				}
				if cfg.EffectiveDefaultScanMode() != DefaultScanMode {
					t.Error("unexpected EffectiveDefaultScanMode")
					return
				}
				if cfg.EffectiveVisionResolution(ScanModeFullShelf) != MediaResolutionUltraHigh {
					t.Error("unexpected EffectiveVisionResolution")
					return
				}
				_ = cfg.EffectiveScanMaxDim(ScanModeSingleShelf)
				_ = cfg.EffectiveScanMaxDim(ScanModeFullShelf)
				_ = cfg.EffectiveVisionTileWorkers()
				_ = cfg.EffectiveHTTPWriteTimeoutSec()
				_ = cfg.EffectiveScanStreamKeepaliveSec()
				_ = cfg.EffectiveVisionTriageTimeoutSec()
				_ = cfg.EffectiveVisionSingleTriageTimeoutSec()
			}
		}()
	}
	wg.Wait()
}

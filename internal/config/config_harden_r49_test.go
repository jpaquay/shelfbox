package config

import (
	"sync"
	"testing"
)

func TestNormalizePublicBaseURLAndPortR49(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{"valid https", "https://app.example.com/", "https://app.example.com"},
		{"valid http with port", "http://localhost:8080/", "http://localhost:8080"},
		{"reject backslash", "https://app.example.com\\evil.example", ""},
		{"reject opaque", "https:app.example.com", ""},
		{"reject userinfo", "https://user:pass@app.example.com", ""},
		{"reject query", "https://app.example.com?x=1", ""},
		{"reject fragment", "https://app.example.com#frag", ""},
		{"reject bad port zero", "https://app.example.com:0", ""},
		{"reject bad port high", "https://app.example.com:70000", ""},
		{"reject control char", "https://app.example.com\r\n", ""},
		{"reject ftp scheme", "ftp://app.example.com", ""},
		{"reject whitespace", "https://app.example.com /x", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := normalizePublicBaseURL(tc.raw); got != tc.want {
				t.Fatalf("normalizePublicBaseURL(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestConfigHelpersConcurrentRaceR49(t *testing.T) {
	t.Setenv("ALLOWED_ORIGINS", "https://app.example.com, https://bad.example\r\n, https://alt.example.com:8443")
	t.Setenv("PUBLIC_BASE_URL", "https://app.example.com\\evil.example")
	t.Setenv("PORT", "65536")
	t.Setenv("GEMINI_API_KEY", "dummy-key-r49")

	cfg := Load()
	if cfg.PublicBaseURL != "" {
		t.Fatalf("expected backslash PUBLIC_BASE_URL to normalize empty, got %q", cfg.PublicBaseURL)
	}
	if cfg.Port != DefaultPort {
		t.Fatalf("expected out-of-range PORT fallback %q, got %q", DefaultPort, cfg.Port)
	}
	if len(cfg.AllowedOrigins) != 2 || cfg.AllowedOrigins[0] != "https://app.example.com" || cfg.AllowedOrigins[1] != "https://alt.example.com:8443" {
		t.Fatalf("unexpected AllowedOrigins: %#v", cfg.AllowedOrigins)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				_ = normalizePublicBaseURL("https://app.example.com\\bad")
				_ = normalizePort("8080")
				_ = NormalizeVisionModel("unknown-r49")
				_ = NormalizeSummaryModel("unknown-r49")
				_ = NormalizeLiveModel("unknown-r49")
				_ = NormalizeThinkingLevel("HIGH")
				_ = NormalizeScanMode("FULL_SHELF")
				_ = NormalizeMediaResolution("invalid", MediaResolutionMedium)
				_ = cfg.EffectiveHTTPWriteTimeoutSec()
				_ = cfg.MaxUploadBytes()
			}
		}()
	}
	wg.Wait()
}

package config

import (
	"sync"
	"testing"
)

func TestParseUserQuotaOverridesEdgeControlCharsR67(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want int
	}{
		{"leading newline rejected", "\nuser1@example.com:10:5:25", 0},
		{"trailing crlf rejected", "user1@example.com:10:5:25\r\n", 0},
		{"only valid entry kept when trailing entry has crlf", "user1@example.com:10:5:25, user2@example.com:4:2:8\r\n", 1},
		{"spaces and tabs around valid entry allowed", " \t user1@example.com:10:5:25 \t ", 1},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseUserQuotaOverrides(tc.raw, 15)
			if len(got) != tc.want {
				t.Fatalf("len(parseUserQuotaOverrides(%q)) = %d, want %d (%#v)", tc.raw, len(got), tc.want, got)
			}
		})
	}
}

func TestGetEnvIntAndBoolRejectControlCharsR67(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("MAX_UPLOAD_MB", "42\n")
	t.Setenv("HTTP_WRITE_TIMEOUT_SEC", "\r120")
	t.Setenv("ALLOW_SERVER_GEMINI_KEY", "false\n")
	t.Setenv("ENABLE_GEMINI_SEARCH_GROUNDING", "\ttrue")

	cfg := Load()
	if cfg.MaxUploadMB != DefaultMaxUploadMB {
		t.Fatalf("MaxUploadMB = %d, want default %d", cfg.MaxUploadMB, DefaultMaxUploadMB)
	}
	if cfg.HTTPWriteTimeoutSec != DefaultHTTPWriteTimeoutSec {
		t.Fatalf("HTTPWriteTimeoutSec = %d, want default %d", cfg.HTTPWriteTimeoutSec, DefaultHTTPWriteTimeoutSec)
	}
	if !cfg.AllowServerGeminiKey {
		t.Fatalf("AllowServerGeminiKey = false, want default true")
	}
	if cfg.EnableGeminiSearchGrounding {
		t.Fatalf("EnableGeminiSearchGrounding = true, want default false")
	}
}

func TestNormalizePublicBaseURLRejectsUnicodeWhitespaceR67(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"nbsp in path rejected", "https://app.example.com/a\u00a0b", ""},
		{"em space in host rejected", "https://app\u2003.example.com", ""},
		{"uppercase canonical scheme preserved", "HTTPS://Example.COM:443/sub/", "HTTPS://Example.COM:443/sub"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := normalizePublicBaseURL(tc.raw); got != tc.want {
				t.Fatalf("normalizePublicBaseURL(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestConfigR67ConcurrentRace(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("MAX_UPLOAD_MB", "50\n")
	t.Setenv("ALLOW_SERVER_GEMINI_KEY", "false\r")
	t.Setenv("USER_QUOTA_OVERRIDES", "ok@example.com:3:2:10, bad@example.com:1:1:1\n")
	t.Setenv("PUBLIC_BASE_URL", "https://app.example.com/a\u00a0b")

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				cfg := Load()
				if cfg.MaxUploadMB != DefaultMaxUploadMB || !cfg.AllowServerGeminiKey {
					t.Errorf("unexpected control-char env accepted: %+v", cfg)
				}
				if len(cfg.UserQuotaOverrides) != 1 || cfg.PublicBaseURL != "" {
					t.Errorf("unexpected overrides/url: ov=%#v url=%q", cfg.UserQuotaOverrides, cfg.PublicBaseURL)
				}
			}
		}()
	}
	wg.Wait()
}

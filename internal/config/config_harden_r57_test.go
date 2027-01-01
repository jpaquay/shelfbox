package config

import (
	"sync"
	"testing"
)

func TestNormalizePublicBaseURLQueryHashAndEmptyPortR57(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{"reject bare trailing question mark", "https://app.example.com?", ""},
		{"reject slash trailing question mark", "https://app.example.com/?", ""},
		{"reject subpath trailing question mark", "https://app.example.com/app?", ""},
		{"reject bare trailing hash", "https://app.example.com#", ""},
		{"reject slash trailing hash", "https://app.example.com/#", ""},
		{"reject subpath trailing hash", "https://app.example.com/app#", ""},
		{"reject trailing empty port colon", "https://app.example.com:", ""},
		{"reject trailing empty port colon with slash", "https://app.example.com:/", ""},
		{"reject ipv6 trailing empty port colon", "http://[::1]:", ""},
		{"reject ipv6 trailing empty port colon with path", "http://[::1]:/sub", ""},
		{"accept valid https subpath", "https://app.example.com/sub///", "https://app.example.com/sub"},
		{"accept valid ipv6 with port", "http://[::1]:8080/", "http://[::1]:8080"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := normalizePublicBaseURL(tc.raw); got != tc.want {
				t.Fatalf("normalizePublicBaseURL(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestLoadSecretControlCharsAndTrailingNewlineR57(t *testing.T) {
	clearConfigEnv(t)

	// Trailing newline (common with mounted secret files) is trimmed cleanly.
	t.Setenv("SESSION_SECRET", "dummy-session-secret-r57-0123456789\n")
	t.Setenv("KEY_ENCRYPTION_SECRET", "dummy-vault-secret-r57-0123456789ab\r\n")
	t.Setenv("GEMINI_API_KEY", "dummy-api-key-r57-0123456789\n")

	cfg := Load()
	if cfg.SessionSecret != "dummy-session-secret-r57-0123456789" {
		t.Fatalf("unexpected trimmed SessionSecret: %q", cfg.SessionSecret)
	}
	if cfg.KeyEncryptionSecret != "dummy-vault-secret-r57-0123456789ab" {
		t.Fatalf("unexpected trimmed KeyEncryptionSecret: %q", cfg.KeyEncryptionSecret)
	}
	if cfg.GeminiAPIKey != "dummy-api-key-r57-0123456789" {
		t.Fatalf("unexpected trimmed GeminiAPIKey: %q", cfg.GeminiAPIKey)
	}

	// Embedded control characters fail closed to empty string (use \x7f since POSIX setenv forbids NUL).
	t.Setenv("SESSION_SECRET", "dummy-session\r\nsecret-r57-0123456789")
	t.Setenv("KEY_ENCRYPTION_SECRET", "dummy-vault\x7fsecret-r57-0123456789")
	t.Setenv("GEMINI_API_KEY", "dummy-api\tkey-r57-0123456789")

	cfgBad := Load()
	if cfgBad.SessionSecret != "" || cfgBad.KeyEncryptionSecret != "" || cfgBad.GeminiAPIKey != "" {
		t.Fatalf("expected embedded control chars cleared: session=%q vault=%q api=%q",
			cfgBad.SessionSecret, cfgBad.KeyEncryptionSecret, cfgBad.GeminiAPIKey)
	}
}

func TestConfigLoadAndNormalizationConcurrentRaceR57(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("PUBLIC_BASE_URL", "https://app.example.com/?")
	t.Setenv("SESSION_SECRET", "dummy-session\nsecret-r57-0123456789")
	t.Setenv("PORT", "008443")

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				cfg := Load()
				if cfg.PublicBaseURL != "" {
					t.Errorf("expected PublicBaseURL cleared, got %q", cfg.PublicBaseURL)
				}
				if cfg.SessionSecret != "" {
					t.Errorf("expected SessionSecret cleared, got %q", cfg.SessionSecret)
				}
				if cfg.Port != "8443" {
					t.Errorf("expected Port 8443, got %q", cfg.Port)
				}
			}
		}()
	}
	wg.Wait()
}

package config

import (
	"slices"
	"sync"
	"testing"
)

func TestConfigRejectsLeadingTabOriginsAndC1ControlsR93(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("ALLOWED_ORIGINS", "\thttps://badtab.example.com, https://ok1.example.com, https://badc1\u009b.example.com, https://ok2.example.com")
	t.Setenv("UNLIMITED_EMAILS", "ok@example.com, badc1\u0085@example.com")
	t.Setenv("USER_QUOTA_OVERRIDES", "ok@example.com:4:2:10, badc1\u009b@example.com:4:2:10")
	t.Setenv("PUBLIC_BASE_URL", "https://app.example.com\u009b")
	t.Setenv("PORT", "8081\u0085")
	t.Setenv("HOST", "127.0.0.1\u0080")
	t.Setenv("SESSION_SECRET", "dummy-session-secret-r93-012345\u009b")
	t.Setenv("KEY_ENCRYPTION_SECRET", "dummy-vault-secret-r93-01234567\u0085")

	cfg := Load()
	wantOrigins := []string{"https://ok1.example.com", "https://ok2.example.com"}
	if !slices.Equal(cfg.AllowedOrigins, wantOrigins) {
		t.Fatalf("AllowedOrigins = %#v, want %#v", cfg.AllowedOrigins, wantOrigins)
	}
	wantEmails := []string{"ok@example.com"}
	if !slices.Equal(cfg.UnlimitedEmails, wantEmails) {
		t.Fatalf("UnlimitedEmails = %#v, want %#v", cfg.UnlimitedEmails, wantEmails)
	}
	if len(cfg.UserQuotaOverrides) != 1 {
		t.Fatalf("expected only ok@example.com override, got %#v", cfg.UserQuotaOverrides)
	}
	if cfg.PublicBaseURL != "" {
		t.Fatalf("PublicBaseURL = %q, want empty", cfg.PublicBaseURL)
	}
	if cfg.Port != DefaultPort {
		t.Fatalf("Port = %q, want %q", cfg.Port, DefaultPort)
	}
	if cfg.Host != DefaultHost {
		t.Fatalf("Host = %q, want %q", cfg.Host, DefaultHost)
	}
	if cfg.SessionSecret != "" || cfg.KeyEncryptionSecret != "" {
		t.Fatalf("expected C1-contaminated secrets cleared: session=%q vault=%q", cfg.SessionSecret, cfg.KeyEncryptionSecret)
	}
}

func TestConfigR93ConcurrentRace(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("ALLOWED_ORIGINS", "\thttps://bad.example.com, https://good.example.com")
	t.Setenv("UNLIMITED_EMAILS", "acct@example.com, bad\u009b@example.com")
	t.Setenv("PUBLIC_BASE_URL", "https://app.example.com\u0085")

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				cfg := Load()
				if len(cfg.AllowedOrigins) != 1 || cfg.AllowedOrigins[0] != "https://good.example.com" {
					t.Errorf("unexpected AllowedOrigins: %#v", cfg.AllowedOrigins)
				}
				if len(cfg.UnlimitedEmails) != 1 || cfg.UnlimitedEmails[0] != "acct@example.com" {
					t.Errorf("unexpected UnlimitedEmails: %#v", cfg.UnlimitedEmails)
				}
				if cfg.PublicBaseURL != "" {
					t.Errorf("unexpected PublicBaseURL: %q", cfg.PublicBaseURL)
				}
			}
		}()
	}
	wg.Wait()
}

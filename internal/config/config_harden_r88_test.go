package config

import (
	"slices"
	"sync"
	"testing"
)

func TestConfigRejectsUnicodePaddedOriginsEmailsAndOverridesR88(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("ALLOWED_ORIGINS", "\u00a0https://bad1.example.com, https://ok1.example.com, https://bad2.example.com\u2003, https://ok2.example.com")
	t.Setenv("UNLIMITED_EMAILS", "\u00a0bad1@example.com, ok1@example.com, bad2@example.com\u2003, ok2@example.com")
	t.Setenv("USER_QUOTA_OVERRIDES", "good@example.com:4:2:10, \u00a0bad1@example.com:4:2:10, bad2@example.com\u2003:4:2:10")

	cfg := Load()
	wantOrigins := []string{"https://ok1.example.com", "https://ok2.example.com"}
	if !slices.Equal(cfg.AllowedOrigins, wantOrigins) {
		t.Fatalf("AllowedOrigins = %#v, want %#v", cfg.AllowedOrigins, wantOrigins)
	}
	wantEmails := []string{"ok1@example.com", "ok2@example.com"}
	if !slices.Equal(cfg.UnlimitedEmails, wantEmails) {
		t.Fatalf("UnlimitedEmails = %#v, want %#v", cfg.UnlimitedEmails, wantEmails)
	}
	if len(cfg.UserQuotaOverrides) != 1 {
		t.Fatalf("expected only good@example.com in UserQuotaOverrides, got %#v", cfg.UserQuotaOverrides)
	}
	if ov, ok := cfg.UserQuotaOverrides["good@example.com"]; !ok || ov.Scans != 4 || ov.Voice != 2 || ov.QuickScans != 10 {
		t.Fatalf("unexpected override entry: %#v (ok=%v)", ov, ok)
	}
}

func TestConfigR88ConcurrentRace(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("ALLOWED_ORIGINS", "https://good.example.com, \u00a0https://bad.example.com")
	t.Setenv("UNLIMITED_EMAILS", "acct@example.com, bad@example.com\u00a0")
	t.Setenv("USER_QUOTA_OVERRIDES", "acct@example.com:3:1:9, \u2003bad@example.com:3:1:9")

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
				if len(cfg.UserQuotaOverrides) != 1 {
					t.Errorf("unexpected UserQuotaOverrides: %#v", cfg.UserQuotaOverrides)
				}
			}
		}()
	}
	wg.Wait()
}

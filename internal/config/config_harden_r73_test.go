package config

import (
	"sync"
	"testing"
)

func TestNormalizePublicBaseURLPreservesIPv6ZoneEncodingR73(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "ipv6 zone id with leading zero port stays percent-encoded",
			raw:  "https://[fe80::1%25eth0]:08080/sub/",
			want: "https://[fe80::1%25eth0]:8080/sub",
		},
		{
			name: "ipv6 zone id with canonical port preserved",
			raw:  "http://[fe80::1%25eth0]:8080/api/",
			want: "http://[fe80::1%25eth0]:8080/api",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := normalizePublicBaseURL(tc.raw)
			if got != tc.want {
				t.Fatalf("normalizePublicBaseURL(%q) = %q, want %q", tc.raw, got, tc.want)
			}
			// Must be idempotent when fed back into normalizePublicBaseURL.
			if second := normalizePublicBaseURL(got); second != got {
				t.Fatalf("normalizePublicBaseURL not idempotent: first=%q second=%q", got, second)
			}
		})
	}
}

func TestIsValidEmailAddrRejectsUnicodeWhitespaceR73(t *testing.T) {
	clearConfigEnv(t)
	badEmails := []string{
		"user\u00a0name@example.com",
		"user@example\u2003.com",
		"\u00a0user@example.com",
		"user@example.com\u00a0",
	}
	for _, e := range badEmails {
		if isValidEmailAddr(e) {
			t.Fatalf("expected isValidEmailAddr(%q) == false", e)
		}
	}

	t.Setenv("UNLIMITED_EMAILS", "ok@example.com, bad\u00a0user@example.com")
	t.Setenv("USER_QUOTA_OVERRIDES", "ok@example.com:5:3:15, bad\u00a0user@example.com:9:9:99")

	cfg := Load()
	if len(cfg.UnlimitedEmails) != 1 || cfg.UnlimitedEmails[0] != "ok@example.com" {
		t.Fatalf("unexpected UnlimitedEmails: %#v", cfg.UnlimitedEmails)
	}
	if len(cfg.UserQuotaOverrides) != 1 {
		t.Fatalf("unexpected UserQuotaOverrides: %#v", cfg.UserQuotaOverrides)
	}
	if _, ok := cfg.UserQuotaOverrides["ok@example.com"]; !ok {
		t.Fatalf("expected ok@example.com in overrides: %#v", cfg.UserQuotaOverrides)
	}
}

func TestConfigR73ConcurrentRace(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("PUBLIC_BASE_URL", "https://[fe80::1%25eth0]:008443/v1/")
	t.Setenv("UNLIMITED_EMAILS", "acct@example.com, bad\u00a0acct@example.com")
	t.Setenv("USER_QUOTA_OVERRIDES", "acct@example.com:2:1:5, bad\u00a0acct@example.com:3:3:9")

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				cfg := Load()
				if cfg.PublicBaseURL != "https://[fe80::1%25eth0]:8443/v1" {
					t.Errorf("PublicBaseURL = %q, want canonical zone-encoded URL", cfg.PublicBaseURL)
				}
				if len(cfg.UnlimitedEmails) != 1 || len(cfg.UserQuotaOverrides) != 1 {
					t.Errorf("unexpected email/override filtering: emails=%#v ov=%#v", cfg.UnlimitedEmails, cfg.UserQuotaOverrides)
				}
			}
		}()
	}
	wg.Wait()
}

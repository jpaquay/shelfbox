package config

import (
	"sync"
	"testing"
)

func TestNormalizePublicBaseURLCanonicalizesLeadingZeroPortR62(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"https leading zero port", "https://app.example.com:08080/", "https://app.example.com:8080"},
		{"https multiple leading zeros with path", "https://app.example.com:008443/sub///", "https://app.example.com:8443/sub"},
		{"ipv6 leading zero port", "http://[::1]:008080/api/", "http://[::1]:8080/api"},
		{"canonical port unchanged", "https://app.example.com:8443/app", "https://app.example.com:8443/app"},
		{"all-zero port rejected", "https://app.example.com:0000", ""},
		{"overflow port rejected", "https://app.example.com:99999", ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := normalizePublicBaseURL(tc.raw); got != tc.want {
				t.Fatalf("normalizePublicBaseURL(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestParseUserQuotaOverridesControlCharsR62(t *testing.T) {
	raw := "user1@example.com:10:5:25, user2@example.com\n:20:10:50, user3@example.com:3:4\r:12, user4@example.com:8:6:40"
	got := parseUserQuotaOverrides(raw, 15)
	if len(got) != 2 {
		t.Fatalf("len(got) = %d, want 2 (%#v)", len(got), got)
	}
	if _, ok := got["user1@example.com"]; !ok {
		t.Fatalf("expected user1@example.com parsed, got %#v", got)
	}
	if _, ok := got["user4@example.com"]; !ok {
		t.Fatalf("expected user4@example.com parsed, got %#v", got)
	}
	if _, ok := got["user2@example.com"]; ok {
		t.Fatalf("expected control-char entry user2 rejected, got %#v", got)
	}
	if _, ok := got["user3@example.com"]; ok {
		t.Fatalf("expected control-char entry user3 rejected, got %#v", got)
	}
}

func TestConfigR62ConcurrentRace(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("PUBLIC_BASE_URL", "https://app.example.com:008443/v1/")
	t.Setenv("USER_QUOTA_OVERRIDES", "acct-r62@example.com:4:2:10, bad\x7f@example.com:1:1:1")

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				cfg := Load()
				if cfg.PublicBaseURL != "https://app.example.com:8443/v1" {
					t.Errorf("PublicBaseURL = %q, want canonical port", cfg.PublicBaseURL)
				}
				if len(cfg.UserQuotaOverrides) != 1 {
					t.Errorf("len(UserQuotaOverrides) = %d, want 1", len(cfg.UserQuotaOverrides))
				}
			}
		}()
	}
	wg.Wait()
}

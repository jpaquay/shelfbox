package config

import (
	"sync"
	"testing"
)

func TestConfigRejectsUnicodeWhitespaceInPortIntURLAndOverridesR83(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("PORT", "\u00a08081")
	t.Setenv("MAX_UPLOAD_MB", "42\u00a0")
	t.Setenv("STARTER_SCAN_LIMIT", "\u200310")
	t.Setenv("PUBLIC_BASE_URL", "https://app.example.com/\u00a0")
	t.Setenv("USER_QUOTA_OVERRIDES", "good@example.com:4:2:10, nbsp1@example.com:\u00a04:2:10, nbsp2@example.com:4:2\u00a0:10, nbsp3@example.com:4:2:\u200310")

	cfg := Load()
	if cfg.Port != DefaultPort {
		t.Fatalf("Port = %q, want default %q", cfg.Port, DefaultPort)
	}
	if cfg.MaxUploadMB != DefaultMaxUploadMB {
		t.Fatalf("MaxUploadMB = %d, want default %d", cfg.MaxUploadMB, DefaultMaxUploadMB)
	}
	if cfg.StarterScanLimit != 5 {
		t.Fatalf("StarterScanLimit = %d, want default 5", cfg.StarterScanLimit)
	}
	if cfg.PublicBaseURL != "" {
		t.Fatalf("PublicBaseURL = %q, want empty", cfg.PublicBaseURL)
	}
	if len(cfg.UserQuotaOverrides) != 1 {
		t.Fatalf("expected only good@example.com in UserQuotaOverrides, got %#v", cfg.UserQuotaOverrides)
	}
	if ov, ok := cfg.UserQuotaOverrides["good@example.com"]; !ok || ov.Scans != 4 || ov.Voice != 2 || ov.QuickScans != 10 {
		t.Fatalf("unexpected override entry: %#v (ok=%v)", ov, ok)
	}

	// Leading/trailing ASCII spaces remain accepted; tab control chars stay rejected.
	if got := normalizePort(" 08089 "); got != "8089" {
		t.Fatalf("normalizePort ASCII padded = %q, want 8089", got)
	}
	if got := normalizePort("\t08089\t"); got != DefaultPort {
		t.Fatalf("normalizePort tab-padded = %q, want default %q", got, DefaultPort)
	}
	if got := normalizePublicBaseURL(" https://app.example.com/v1/ "); got != "https://app.example.com/v1" {
		t.Fatalf("normalizePublicBaseURL ASCII padded = %q", got)
	}
	if got := normalizePublicBaseURL("\thttps://app.example.com/v1/\t"); got != "" {
		t.Fatalf("normalizePublicBaseURL tab-padded = %q, want empty", got)
	}
	if got := normalizePublicBaseURL("\u00a0https://app.example.com"); got != "" {
		t.Fatalf("normalizePublicBaseURL leading nbsp = %q, want empty", got)
	}
}

func TestConfigR83ConcurrentRace(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("PORT", "8081\u00a0")
	t.Setenv("MAX_UPLOAD_MB", "\u200332")
	t.Setenv("PUBLIC_BASE_URL", "https://app.example.com\u00a0")
	t.Setenv("USER_QUOTA_OVERRIDES", "acct@example.com:3:1:9, bad@example.com:\u00a03:1:9")

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				cfg := Load()
				if cfg.Port != DefaultPort {
					t.Errorf("Port = %q, want default %q", cfg.Port, DefaultPort)
				}
				if cfg.MaxUploadMB != DefaultMaxUploadMB {
					t.Errorf("MaxUploadMB = %d, want default %d", cfg.MaxUploadMB, DefaultMaxUploadMB)
				}
				if cfg.PublicBaseURL != "" {
					t.Errorf("PublicBaseURL = %q, want empty", cfg.PublicBaseURL)
				}
				if len(cfg.UserQuotaOverrides) != 1 {
					t.Errorf("unexpected UserQuotaOverrides: %#v", cfg.UserQuotaOverrides)
				}
			}
		}()
	}
	wg.Wait()
}

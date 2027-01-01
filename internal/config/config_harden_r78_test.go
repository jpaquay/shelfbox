package config

import (
	"sync"
	"testing"
)

func TestAllowedOriginsRejectsInternalWhitespaceR78(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("ALLOWED_ORIGINS", "https://ok1.example.com, https://bad.example.com extra, https://bad\u00a0origin.example.com, https://ok2.example.com")

	cfg := Load()
	if len(cfg.AllowedOrigins) != 2 || cfg.AllowedOrigins[0] != "https://ok1.example.com" || cfg.AllowedOrigins[1] != "https://ok2.example.com" {
		t.Fatalf("unexpected AllowedOrigins: %#v", cfg.AllowedOrigins)
	}
}

func TestGetEnvIntAndQuotaOverridesRejectSignedValuesR78(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("STARTER_SCAN_LIMIT", "-0")
	t.Setenv("STARTER_VOICE_LIMIT", "+7")
	t.Setenv("STARTER_QUICK_SCAN_LIMIT", "-0")
	t.Setenv("MAX_UPLOAD_MB", "+12")
	t.Setenv("USER_QUOTA_OVERRIDES", "good@example.com:4:2:10, negzero@example.com:-0:2:10, plus@example.com:+4:2:10, badq@example.com:4:2:-0")

	cfg := Load()
	if cfg.StarterScanLimit != 5 {
		t.Fatalf("StarterScanLimit = %d, want default 5", cfg.StarterScanLimit)
	}
	if cfg.StarterVoiceLimit != 5 {
		t.Fatalf("StarterVoiceLimit = %d, want default 5", cfg.StarterVoiceLimit)
	}
	if cfg.StarterQuickScanLimit != DefaultStarterQuickScanLimit {
		t.Fatalf("StarterQuickScanLimit = %d, want default %d", cfg.StarterQuickScanLimit, DefaultStarterQuickScanLimit)
	}
	if cfg.MaxUploadMB != DefaultMaxUploadMB {
		t.Fatalf("MaxUploadMB = %d, want default %d", cfg.MaxUploadMB, DefaultMaxUploadMB)
	}
	if len(cfg.UserQuotaOverrides) != 1 {
		t.Fatalf("expected only good@example.com in UserQuotaOverrides, got %#v", cfg.UserQuotaOverrides)
	}
	if ov, ok := cfg.UserQuotaOverrides["good@example.com"]; !ok || ov.Scans != 4 || ov.Voice != 2 || ov.QuickScans != 10 {
		t.Fatalf("unexpected override entry: %#v (ok=%v)", ov, ok)
	}
}

func TestConfigR78ConcurrentRace(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("ALLOWED_ORIGINS", "https://good.example.com, https://bad\u00a0.example.com")
	t.Setenv("STARTER_SCAN_LIMIT", "-0")
	t.Setenv("USER_QUOTA_OVERRIDES", "acct@example.com:3:1:9, signed@example.com:+3:1:9")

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
				if cfg.StarterScanLimit != 5 {
					t.Errorf("StarterScanLimit = %d, want 5", cfg.StarterScanLimit)
				}
				if len(cfg.UserQuotaOverrides) != 1 {
					t.Errorf("unexpected UserQuotaOverrides: %#v", cfg.UserQuotaOverrides)
				}
			}
		}()
	}
	wg.Wait()
}

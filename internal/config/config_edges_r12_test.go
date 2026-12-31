package config

import (
	"os"
	"sync"
	"testing"
)

func TestConfigEdgesR12_QuotaOverridesAndNormalizationBounds(t *testing.T) {
	os.Setenv("USER_QUOTA_OVERRIDES", "user1@example.com:scans=invalid,voice=50,quick=200;user2@example.com:scans=10,voice=invalid;malformed_entry;bad:format:val")
	os.Setenv("MAX_UPLOAD_MB", "-5")
	os.Setenv("STORAGE_BACKEND", "unknown_backend")
	os.Setenv("AUTH_MODE", "unknown_auth")

	cfg := Load()
	if cfg.MaxUploadMB != DefaultMaxUploadMB {
		t.Errorf("expected default max upload mb %d, got %d", DefaultMaxUploadMB, cfg.MaxUploadMB)
	}
	if cfg.StorageBackend != "sqlite" {
		t.Errorf("expected sqlite fallback, got %q", cfg.StorageBackend)
	}
	if cfg.AuthMode != "none" {
		t.Errorf("expected none fallback, got %q", cfg.AuthMode)
	}

	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			_ = NormalizeMediaResolution("ultra_high", "low")
			_ = NormalizeMediaResolution("invalid_res", "medium")
			_ = NormalizeThinkingLevel("unknown_level")
			_ = NormalizeScanMode("invalid_mode")
			_ = IsAllowedSummaryModel("nonexistent")
		}(i)
	}
	wg.Wait()

	os.Unsetenv("USER_QUOTA_OVERRIDES")
	os.Unsetenv("MAX_UPLOAD_MB")
	os.Unsetenv("STORAGE_BACKEND")
	os.Unsetenv("AUTH_MODE")
}

func TestConfigEdgesR12_StringAndEnvHelpers(t *testing.T) {
	os.Setenv("TEST_ENV_INT", "abc")
	if v := getEnvInt("TEST_ENV_INT", 42, 1, 100); v != 42 {
		t.Errorf("expected default 42 for non-int env, got %d", v)
	}

	os.Setenv("TEST_ENV_INT", "500")
	if v := getEnvInt("TEST_ENV_INT", 42, 1, 100); v != 42 {
		t.Errorf("expected fallback 42 for out-of-bounds env, got %d", v)
	}

	os.Setenv("TEST_ENV_INT", "-10")
	if v := getEnvInt("TEST_ENV_INT", 42, 1, 100); v != 42 {
		t.Errorf("expected fallback 42 for out-of-bounds env, got %d", v)
	}

	os.Unsetenv("TEST_ENV_INT")
}

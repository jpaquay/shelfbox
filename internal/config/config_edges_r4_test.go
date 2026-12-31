package config

import (
	"sync"
	"testing"
)

func TestConfigEdgesR4PortAndURLExtremes(t *testing.T) {
	for _, raw := range []string{
		"1", "65535", "000065535", "-0", "+0", " 65535 ",
	} {
		if got := normalizePort(raw); got == "" {
			t.Errorf("expected valid port for %q, got empty", raw)
		}
	}
	for _, raw := range []string{
		"https://[::1]",
		"http://127.0.0.1:80",
		"https://example.com/path/to/app",
	} {
		if got := normalizePublicBaseURL(raw); got == "" {
			t.Errorf("expected valid URL for %q, got empty", raw)
		}
	}
}

func TestConfigEdgesR4QuotaAndEnv(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("USER_QUOTA_OVERRIDES", "test@example.com:100:50:500")
	t.Setenv("UNLIMITED_EMAILS", "Test@Example.COM, other@example.com")
	t.Setenv("ALLOWED_ORIGINS", "https://example.com")
	cfg := Load()
	if len(cfg.UnlimitedEmails) != 2 || cfg.UnlimitedEmails[0] != "test@example.com" {
		t.Fatalf("unexpected unlimited emails: %v", cfg.UnlimitedEmails)
	}
	ov := cfg.UserQuotaOverrides["test@example.com"]
	if ov.Scans != 100 || ov.Voice != 50 || ov.QuickScans != 500 {
		t.Fatalf("unexpected quota override: %+v", ov)
	}
}

func TestConfigEdgesR4ConcurrentRace(t *testing.T) {
	clearConfigEnv(t)
	const workers = 8
	const iters = 25
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				cfg := Load()
				_ = cfg.MaxUploadBytes()
				_ = cfg.EffectiveScanMaxDim(ScanModeSingleShelf)
				_ = NormalizeVisionModel(ModelGemini4Helium)
				_ = NormalizeSummaryModel(ModelGemini35FlashLite)
				_ = NormalizeLiveModel(ModelGeminiLive1)
				_ = NormalizeScanMode(ScanModeSingleShelf)
				_ = IsAllowedVisionModel(ModelGemini4Neon)
				_ = getEnvBool("NON_EXISTENT", true)
				_ = getEnvInt("NON_EXISTENT", 10, 1, 100)
			}
		}()
	}
	wg.Wait()
}

func BenchmarkConfigLoadR4(b *testing.B) {
	b.Setenv("PORT", "8080")
	b.ReportAllocs()
	b.ResetTimer()
	var cfg Config
	for i := 0; i < b.N; i++ {
		cfg = Load()
	}
	_ = cfg
}

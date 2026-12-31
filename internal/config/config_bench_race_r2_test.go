package config

import (
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestConfigErrorPathsAndEdgeBoundsR2(t *testing.T) {
	clearConfigEnv(t)

	// normalizePort edge cases: leading zeros, overflow, unicode digits, control chars, signs.
	portCases := []struct {
		raw  string
		want string
	}{
		{"", DefaultPort},
		{"   ", DefaultPort},
		{"0", DefaultPort},
		{"0080", "80"},
		{"00001", "1"},
		{"65535", "65535"},
		{"65536", DefaultPort},
		{"-1", DefaultPort},
		{"+8080", DefaultPort},
		{"8080\x00", DefaultPort},
		{"\x1f8080", DefaultPort},
		{"8080\x7f", DefaultPort},
		{"\t8080", DefaultPort},
		{"99999999999999999999999", DefaultPort},
		{"٨٠٨٠", DefaultPort},
		{"80 80", DefaultPort},
	}
	for _, tc := range portCases {
		if got := normalizePort(tc.raw); got != tc.want {
			t.Errorf("normalizePort(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	// normalizePublicBaseURL edge cases: IPv6, uppercase scheme, userinfo, control chars, trailing slashes.
	urlCases := []struct {
		raw  string
		want string
	}{
		{"", ""},
		{"   ", ""},
		{"https://example.com///", "https://example.com"},
		{"HTTPS://Example.COM:443/sub/", "HTTPS://Example.COM:443/sub"},
		{"http://[::1]:8080/", "http://[::1]:8080"},
		{"http://[::1]:70000", ""},
		{"http://[::1]:0", ""},
		{"https://user@example.com", ""},
		{"https://user:pass@example.com", ""},
		{"https://example.com?a=1", ""},
		{"https://example.com#section", ""},
		{"https://example.com/a\tb", ""},
		{"https://example.com/a b", ""},
		{"https://example.com\x00", ""},
		{"https://example.com\x1f", ""},
		{"https://example.com\x7f", ""},
		{"ws://example.com", ""},
		{"data:text/plain,hi", ""},
		{"//example.com", ""},
		{"https://:8080", ""},
	}
	for _, tc := range urlCases {
		if got := normalizePublicBaseURL(tc.raw); got != tc.want {
			t.Errorf("normalizePublicBaseURL(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	// parseUserQuotaOverrides: duplicate emails (last wins), whitespace around numbers, clamping, overflow, control chars.
	ov := parseUserQuotaOverrides(
		"dup@example.test:1:2:3, DUP@example.test:10:20:30; "+
			"ctrl@example.test\x00:1:2, "+
			"badq@example.test:1:2:notint, "+
			"hugeq@example.test:1:2:99999999999999999999999, "+
			"negq@example.test:1:2:-1, "+
			"cap@example.test:1200:5000, "+
			"zero@example.test:0:0, "+
			"extra@example.test:1:2:3:4",
		9999,
	)
	if len(ov) != 3 {
		t.Fatalf("expected 3 valid overrides, got %d (%#v)", len(ov), ov)
	}
	if got := ov["dup@example.test"]; got != (UserQuotaOverride{Scans: 10, Voice: 20, QuickScans: 30}) {
		t.Fatalf("expected duplicate email last-write-wins, got %+v", got)
	}
	if got := ov["cap@example.test"]; got != (UserQuotaOverride{Scans: 1200, Voice: 5000, QuickScans: 5000}) {
		t.Fatalf("expected scans*5 and defaultQuickScans clamped to 5000, got %+v", got)
	}
	if got := ov["zero@example.test"]; got != (UserQuotaOverride{Scans: 0, Voice: 0, QuickScans: 5000}) {
		t.Fatalf("expected defaultQuickScans clamped to 5000 for zero entry, got %+v", got)
	}

	// getEnvInt edge cases: overflow, float, whitespace-only, inverted bounds, negative valid range.
	t.Setenv("R2_INT", "   ")
	if got := getEnvInt("R2_INT", 42, 1, 100); got != 42 {
		t.Fatalf("whitespace-only int should return fallback 42, got %d", got)
	}
	t.Setenv("R2_INT", "99999999999999999999999")
	if got := getEnvInt("R2_INT", 42, 1, 100); got != 42 {
		t.Fatalf("overflow int should return fallback 42, got %d", got)
	}
	t.Setenv("R2_INT", "10.5")
	if got := getEnvInt("R2_INT", 42, 1, 100); got != 42 {
		t.Fatalf("float string should return fallback 42, got %d", got)
	}
	t.Setenv("R2_INT", "5")
	if got := getEnvInt("R2_INT", 42, 10, 1); got != 42 {
		t.Fatalf("inverted range should return fallback 42, got %d", got)
	}
	t.Setenv("R2_INT", "-5")
	if got := getEnvInt("R2_INT", 42, -10, -1); got != -5 {
		t.Fatalf("negative in-range int should return -5, got %d", got)
	}

	// getEnvNoControl rejects any ASCII control char including tab, CR, LF, SOH, US, DEL.
	for _, raw := range []string{"", "   ", "\tval", "val\r", "val\n", "a\x01b", "a\x1fb", "a\x7fb"} {
		t.Setenv("R2_STR", raw)
		if got := getEnvNoControl("R2_STR", "fallback"); got != "fallback" {
			t.Errorf("getEnvNoControl(%q) = %q, want fallback", raw, got)
		}
	}
	if !hasControlChar("a\x00b") {
		t.Fatal("expected hasControlChar to detect NUL byte")
	}
	t.Setenv("R2_STR", "  clean-value  ")
	if got := getEnvNoControl("R2_STR", "fallback"); got != "clean-value" {
		t.Fatalf("expected trimmed clean-value, got %q", got)
	}

	// Model and mode allowlists trim whitespace (including \n, \t) and reject non-whitespace control chars.
	if !IsAllowedVisionModel(ModelGemini4Helium + "\n") {
		t.Fatal("expected trailing newline trimmed and accepted for vision model")
	}
	if IsAllowedVisionModel(ModelGemini4Helium + "\x00") {
		t.Fatal("expected NUL-suffixed vision model rejected")
	}
	if IsAllowedSummaryModel(ModelGemini35FlashLite + "\x00") {
		t.Fatal("expected control-char summary model rejected")
	}
	if !IsAllowedLiveModel(ModelGeminiLive1 + "\t") {
		t.Fatal("expected tab-suffixed live model to be trimmed and accepted")
	}
	if IsValidScanMode("single_shelf\x00") {
		t.Fatal("expected NUL-suffixed scan mode rejected")
	}
	if got := NormalizeMediaResolution("  ULTRA_HIGH ", MediaResolutionLow); got != MediaResolutionUltraHigh {
		t.Fatalf("expected ultra_high, got %q", got)
	}
	if got := NormalizeMediaResolution("\x00low", " MEDIUM "); got != MediaResolutionMedium {
		t.Fatalf("expected medium fallback, got %q", got)
	}
	if got := NormalizeThinkingLevel("  MeDiUm\n"); got != "medium" {
		t.Fatalf("expected medium after trim/lower, got %q", got)
	}

	// Precedence: non-empty invalid GEMINI_SERVER_BACKEND keeps auto and blocks GOOGLE_GENAI_USE_VERTEXAI.
	clearConfigEnv(t)
	t.Setenv("GEMINI_SERVER_BACKEND", "unsupported-backend")
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "true")
	t.Setenv("FIRESTORE_PROJECT_ID", "proj-fs")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "proj-gcp")
	cfg := Load()
	if cfg.AIBackend != DefaultAIBackend {
		t.Fatalf("expected explicit non-empty GEMINI_SERVER_BACKEND to prevent vertex auto-enable, got %q", cfg.AIBackend)
	}
	if cfg.FirestoreProjectID != "proj-fs" || cfg.FirebaseProjectID != "proj-fs" || cfg.VertexProjectID != "proj-gcp" {
		t.Fatalf("unexpected project fallback chain: fs=%q fb=%q vertex=%q", cfg.FirestoreProjectID, cfg.FirebaseProjectID, cfg.VertexProjectID)
	}

	// Control-char GEMINI_SERVER_BACKEND falls back to AI_BACKEND.
	t.Setenv("GEMINI_SERVER_BACKEND", "vertex\x1f")
	t.Setenv("AI_BACKEND", "api_key")
	cfg2 := Load()
	if cfg2.AIBackend != "aistudio" {
		t.Fatalf("expected control-char GEMINI_SERVER_BACKEND to fall back to AI_BACKEND=api_key -> aistudio, got %q", cfg2.AIBackend)
	}

	// Whitespace-only UNLIMITED_EMAILS and ALLOWED_ORIGINS yield nil/empty slices.
	t.Setenv("UNLIMITED_EMAILS", " , ; \t ")
	t.Setenv("ALLOWED_ORIGINS", " , , ")
	cfg3 := Load()
	if len(cfg3.UnlimitedEmails) != 0 || len(cfg3.AllowedOrigins) != 0 {
		t.Fatalf("expected empty lists, got emails=%v origins=%v", cfg3.UnlimitedEmails, cfg3.AllowedOrigins)
	}

	// Mixed valid/invalid UNLIMITED_EMAILS preserves normalized order.
	t.Setenv("UNLIMITED_EMAILS", "First@Example.TEST; invalid, Second@Example.TEST")
	cfg4 := Load()
	wantEmails := []string{"first@example.test", "second@example.test"}
	if !slices.Equal(cfg4.UnlimitedEmails, wantEmails) {
		t.Fatalf("got UnlimitedEmails=%v, want %v", cfg4.UnlimitedEmails, wantEmails)
	}
}

func TestConfigConcurrentLoadAndHelpersRaceR2(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("PORT", "8088")
	t.Setenv("HOST", "127.0.0.1")
	t.Setenv("PUBLIC_BASE_URL", "https://shelfbox.example.test/")
	t.Setenv("ALLOWED_ORIGINS", "https://a.example.test, https://b.example.test, https://bad.example.test\n")
	t.Setenv("UNLIMITED_EMAILS", "one@example.test; two@example.test; bad")
	t.Setenv("USER_QUOTA_OVERRIDES", "one@example.test:20:10:150, two@example.test:5:3")
	t.Setenv("GEMINI_VISION_MODEL", ModelGemini4Neon)
	t.Setenv("GEMINI_SUMMARY_MODEL", ModelGemini38Flash)
	t.Setenv("SCAN_DEFAULT_MODE", ScanModeFullShelf)

	const workers = 16
	const iters = 40
	errCh := make(chan string, workers)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				cfg := Load()
				if cfg.Port != "8088" || cfg.PublicBaseURL != "https://shelfbox.example.test" {
					errCh <- "unexpected loaded port/url"
					return
				}
				if len(cfg.AllowedOrigins) != 2 || len(cfg.UnlimitedEmails) != 2 || len(cfg.UserQuotaOverrides) != 2 {
					errCh <- "unexpected loaded slice/map lengths"
					return
				}
				if cfg.EffectiveDefaultScanMode() != ScanModeFullShelf ||
					cfg.EffectiveScanMaxDim(ScanModeFullShelf) != DefaultScanMaxDimFullShelf ||
					cfg.EffectiveScanMaxDimQuickIdentify() != DefaultScanMaxDimQuickIdentify ||
					cfg.EffectiveScanMaxDimCover() != DefaultScanMaxDimCover ||
					cfg.EffectiveScanPollIntervalMs() != DefaultScanPollIntervalMs ||
					cfg.EffectiveScanStreamKeepaliveSec() != DefaultScanStreamKeepaliveSec ||
					cfg.EffectiveVisionResolution(ScanModeFullShelf) != DefaultVisionFullShelfResolution ||
					cfg.EffectiveVisionTileTimeoutSec() != DefaultVisionTileTimeoutSec ||
					cfg.EffectiveVisionTileRetryBaseMs() != DefaultVisionTileRetryBaseMs ||
					cfg.EffectiveVisionTileWorkers() != DefaultVisionTileWorkers ||
					cfg.EffectiveVisionBooksPerTile() != DefaultVisionBooksPerTile ||
					cfg.EffectiveVisionMaxTiles() != DefaultVisionMaxTiles ||
					cfg.EffectiveVisionTriageTimeoutSec() != DefaultVisionTriageTimeoutSec ||
					cfg.EffectiveVisionSingleTriageTimeoutSec() != DefaultVisionSingleTriageTimeoutSec ||
					cfg.EffectiveHTTPWriteTimeoutSec() != DefaultHTTPWriteTimeoutSec ||
					cfg.MaxUploadBytes() != int64(DefaultMaxUploadMB)*1024*1024 {
					errCh <- "unexpected Effective* helper result"
					return
				}
				_ = IsAllowedVisionModel(cfg.VisionModel)
				_ = IsAllowedSummaryModel(cfg.SummaryModel)
				_ = IsAllowedLiveModel(cfg.LiveModel)
				_ = NormalizeMediaResolution("high", MediaResolutionLow)
				_ = NormalizeThinkingLevel("LOW")
				_ = normalizePort("0080")
				_ = normalizePublicBaseURL("http://[::1]:8080/")
				_ = parseUserQuotaOverrides("a@example.test:1:2:3, b@example.test:4:5", 25)
				_ = hasControlChar("clean-string")
				_ = isValidEmailAddr("a@example.test")
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for msg := range errCh {
		t.Fatal(msg)
	}
}

func BenchmarkConfigLoadDefaultsR2(b *testing.B) {
	keys := []string{
		"PORT", "HOST", "DATA_DIR", "MAX_UPLOAD_MB",
		"STORAGE_BACKEND", "AUTH_MODE", "PUBLIC_BASE_URL",
		"ALLOWED_ORIGINS", "UNLIMITED_EMAILS", "USER_QUOTA_OVERRIDES",
		"GEMINI_VISION_MODEL", "GEMINI_SUMMARY_MODEL", "GEMINI_LIVE_MODEL",
	}
	for _, k := range keys {
		b.Setenv(k, "")
	}
	b.ReportAllocs()
	b.ResetTimer()
	var sink Config
	for i := 0; i < b.N; i++ {
		sink = Load()
	}
	_ = sink
}

func BenchmarkConfigLoadFullOverridesR2(b *testing.B) {
	b.Setenv("PORT", "9090")
	b.Setenv("HOST", "127.0.0.1")
	b.Setenv("DATA_DIR", "/tmp/shelfbox-bench")
	b.Setenv("MAX_UPLOAD_MB", "40")
	b.Setenv("STORAGE_BACKEND", "firestore")
	b.Setenv("AUTH_MODE", "firebase")
	b.Setenv("PUBLIC_BASE_URL", "https://shelfbox.example.test/")
	b.Setenv("ALLOWED_ORIGINS", "https://a.example.test,https://b.example.test,https://c.example.test")
	b.Setenv("UNLIMITED_EMAILS", "a@example.test,b@example.test,c@example.test")
	b.Setenv("USER_QUOTA_OVERRIDES", "a@example.test:10:5:50,b@example.test:20:10,c@example.test:5:5:25")
	b.Setenv("GEMINI_VISION_MODEL", ModelGemini4Neon)
	b.Setenv("GEMINI_SUMMARY_MODEL", ModelGemini38Flash)
	b.Setenv("GEMINI_LIVE_MODEL", ModelGeminiLive1)
	b.Setenv("SCAN_DEFAULT_MODE", ScanModeFullShelf)
	b.ReportAllocs()
	b.ResetTimer()
	var sink Config
	for i := 0; i < b.N; i++ {
		sink = Load()
	}
	_ = sink
}

func BenchmarkConfigParseUserQuotaOverridesR2(b *testing.B) {
	parts := make([]string, 32)
	for i := range parts {
		if i%4 == 0 {
			parts[i] = "invalid-token"
		} else {
			parts[i] = "user" + string(rune('a'+(i%26))) + "@example.test:15:8:120"
		}
	}
	raw := strings.Join(parts, ",")
	b.ReportAllocs()
	b.ResetTimer()
	var count int
	for i := 0; i < b.N; i++ {
		count += len(parseUserQuotaOverrides(raw, 25))
	}
	_ = count
}

func BenchmarkConfigNormalizePublicBaseURLR2(b *testing.B) {
	inputs := []string{
		"https://shelfbox.example.test/",
		"http://[::1]:8080/app/",
		"https://user:pass@example.test",
		"javascript:alert(1)",
		"https://example.test?q=1",
	}
	b.ReportAllocs()
	b.ResetTimer()
	var n int
	for i := 0; i < b.N; i++ {
		n += len(normalizePublicBaseURL(inputs[i%len(inputs)]))
	}
	_ = n
}

func BenchmarkConfigEffectiveHelpersR2(b *testing.B) {
	cfg := Config{
		MaxUploadMB:                  25,
		DefaultScanMode:              ScanModeFullShelf,
		ScanMaxDimSingleShelf:        2560,
		ScanMaxDimFullShelf:          3400,
		ScanMaxDimQuickIdentify:      1600,
		ScanMaxDimCover:              1200,
		ScanPollIntervalMs:           2000,
		ScanStreamKeepaliveSec:       10,
		VisionSingleShelfResolution:  MediaResolutionHigh,
		VisionFullShelfResolution:    MediaResolutionUltraHigh,
		VisionTileTimeoutSec:         75,
		VisionTileRetryBaseMs:        500,
		VisionTileWorkers:            4,
		VisionBooksPerTile:           20,
		VisionMaxTiles:               14,
		VisionTriageTimeoutSec:       12,
		VisionSingleTriageTimeoutSec: 8,
		HTTPWriteTimeoutSec:          60,
	}
	b.ReportAllocs()
	b.ResetTimer()
	var sum int64
	for i := 0; i < b.N; i++ {
		sum += cfg.MaxUploadBytes()
		sum += int64(cfg.EffectiveScanMaxDim(ScanModeFullShelf))
		sum += int64(cfg.EffectiveScanMaxDimQuickIdentify())
		sum += int64(cfg.EffectiveScanMaxDimCover())
		sum += int64(cfg.EffectiveScanPollIntervalMs())
		sum += int64(cfg.EffectiveScanStreamKeepaliveSec())
		sum += int64(cfg.EffectiveVisionTileTimeoutSec())
		sum += int64(cfg.EffectiveVisionTileRetryBaseMs())
		sum += int64(cfg.EffectiveVisionTileWorkers())
		sum += int64(cfg.EffectiveVisionBooksPerTile())
		sum += int64(cfg.EffectiveVisionMaxTiles())
		sum += int64(cfg.EffectiveVisionTriageTimeoutSec())
		sum += int64(cfg.EffectiveVisionSingleTriageTimeoutSec())
		sum += int64(cfg.EffectiveHTTPWriteTimeoutSec())
		sum += int64(len(cfg.EffectiveVisionResolution(ScanModeFullShelf)))
	}
	_ = sum
}

func BenchmarkConfigNormalizeModelsAndModesR2(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	var n int
	for i := 0; i < b.N; i++ {
		n += len(NormalizeVisionModel("  gemini-4-neon  "))
		n += len(NormalizeSummaryModel("gemini-3.5-flash-lite"))
		n += len(NormalizeLiveModel("unknown"))
		n += len(NormalizeThinkingLevel("HIGH"))
		n += len(NormalizeScanMode("FULL_SHELF"))
		n += len(NormalizeMediaResolution("bogus", "LOW"))
	}
	_ = n
}

package config

import (
	"slices"
	"sync"
	"testing"
)

func TestConfigNormalizationAndParsingR118Edges(t *testing.T) {
	// Model, scan mode, thinking level, and media resolution normalization.
	if !IsAllowedVisionModel(" " + ModelGemini4Helium + " ") {
		t.Fatal("expected trimmed ModelGemini4Helium to be allowed")
	}
	if got := NormalizeVisionModel("unknown-model-r118"); got != DefaultVisionModel {
		t.Fatalf("NormalizeVisionModel fallback = %q, want %q", got, DefaultVisionModel)
	}
	if !IsAllowedSummaryModel(ModelGemini35FlashLite) {
		t.Fatal("expected ModelGemini35FlashLite to be allowed")
	}
	if got := NormalizeSummaryModel("bad-summary"); got != DefaultSummaryModel {
		t.Fatalf("NormalizeSummaryModel fallback = %q, want %q", got, DefaultSummaryModel)
	}
	if !IsAllowedLiveModel(ModelGeminiLive1) {
		t.Fatal("expected ModelGeminiLive1 to be allowed")
	}
	if got := NormalizeLiveModel("bad-live"); got != DefaultLiveModel {
		t.Fatalf("NormalizeLiveModel fallback = %q, want %q", got, DefaultLiveModel)
	}
	if got := NormalizeThinkingLevel(" HIGH "); got != "high" {
		t.Fatalf("NormalizeThinkingLevel = %q, want high", got)
	}
	if got := NormalizeThinkingLevel("extreme"); got != DefaultGeminiSummaryThinkingLevel {
		t.Fatalf("NormalizeThinkingLevel fallback = %q, want %q", got, DefaultGeminiSummaryThinkingLevel)
	}
	if !IsValidScanMode(" FULL_SHELF ") {
		t.Fatal("expected FULL_SHELF to be valid")
	}
	if got := NormalizeScanMode("panorama"); got != DefaultScanMode {
		t.Fatalf("NormalizeScanMode fallback = %q, want %q", got, DefaultScanMode)
	}
	if got := NormalizeMediaResolution("invalid", "ultra_high"); got != MediaResolutionUltraHigh {
		t.Fatalf("NormalizeMediaResolution fallback = %q, want %q", got, MediaResolutionUltraHigh)
	}
	if got := NormalizeMediaResolution("invalid", "also_invalid"); got != MediaResolutionHigh {
		t.Fatalf("NormalizeMediaResolution default = %q, want %q", got, MediaResolutionHigh)
	}

	// Load() precedence and defensive parsing.
	clearConfigEnv(t)
	t.Setenv("GEMINI_SERVER_BACKEND", "vertex\x07")
	t.Setenv("AI_BACKEND", "aistudio")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "proj-cloud-r118")
	t.Setenv("GOOGLE_CLOUD_REGION", "europe-west1")
	t.Setenv("ALLOW_SERVER_GEMINI_KEY", "off")
	t.Setenv("ENABLE_GEMINI_SEARCH_GROUNDING", "yes")
	t.Setenv("STARTER_SCAN_LIMIT", "+10")
	t.Setenv("STARTER_VOICE_LIMIT", "-2")
	t.Setenv("MAX_UPLOAD_MB", "999")
	t.Setenv("SESSION_SECRET", " \t\n"+"dummy-session-secret-r118-0123456789"+"\r\n ")
	t.Setenv("KEY_ENCRYPTION_SECRET", "\u00a0dummy-vault-secret-r118-0123456789")
	t.Setenv("UNLIMITED_EMAILS", "Reader@Example.com, bad-email, a@b@c, x@y\x07.com, second@example.com")
	t.Setenv("USER_QUOTA_OVERRIDES", "alpha@example.com:10:4, beta@example.com:9000:9000:8000, bad:+1:2, neg:1:-2, three@example.com:1:2:3:4")
	t.Setenv("PUBLIC_BASE_URL", "https://[::1]:00443/")

	cfg := Load()
	if cfg.AIBackend != "aistudio" {
		t.Fatalf("AIBackend = %q, want aistudio (fallback when GEMINI_SERVER_BACKEND has control char)", cfg.AIBackend)
	}
	if cfg.FirestoreProjectID != "proj-cloud-r118" || cfg.FirebaseProjectID != "proj-cloud-r118" || cfg.VertexProjectID != "proj-cloud-r118" {
		t.Fatalf("unexpected project fallback chain: fs=%q fb=%q vx=%q", cfg.FirestoreProjectID, cfg.FirebaseProjectID, cfg.VertexProjectID)
	}
	if cfg.VertexLocation != "europe-west1" {
		t.Fatalf("VertexLocation = %q, want europe-west1", cfg.VertexLocation)
	}
	if cfg.AllowServerGeminiKey {
		t.Fatal("AllowServerGeminiKey should be false for 'off'")
	}
	if !cfg.EnableGeminiSearchGrounding {
		t.Fatal("EnableGeminiSearchGrounding should be true for 'yes'")
	}
	if cfg.StarterScanLimit != 5 || cfg.StarterVoiceLimit != 5 || cfg.MaxUploadMB != DefaultMaxUploadMB {
		t.Fatalf("unexpected int fallback values: scan=%d voice=%d upload=%d", cfg.StarterScanLimit, cfg.StarterVoiceLimit, cfg.MaxUploadMB)
	}
	if cfg.SessionSecret != "dummy-session-secret-r118-0123456789" {
		t.Fatalf("SessionSecret = %q, unexpected trim result", cfg.SessionSecret)
	}
	if cfg.KeyEncryptionSecret != "" {
		t.Fatalf("KeyEncryptionSecret with NBSP should be cleared, got %q", cfg.KeyEncryptionSecret)
	}
	wantEmails := []string{"reader@example.com", "second@example.com"}
	if !slices.Equal(cfg.UnlimitedEmails, wantEmails) {
		t.Fatalf("UnlimitedEmails = %#v, want %#v", cfg.UnlimitedEmails, wantEmails)
	}
	if got := cfg.UserQuotaOverrides["alpha@example.com"]; got != (UserQuotaOverride{Scans: 10, Voice: 4, QuickScans: 50}) {
		t.Fatalf("alpha quota override = %+v", got)
	}
	if got := cfg.UserQuotaOverrides["beta@example.com"]; got != (UserQuotaOverride{Scans: 5000, Voice: 5000, QuickScans: 5000}) {
		t.Fatalf("beta quota override = %+v, want capped 5000", got)
	}
	if len(cfg.UserQuotaOverrides) != 2 {
		t.Fatalf("expected 2 valid quota overrides, got %d: %#v", len(cfg.UserQuotaOverrides), cfg.UserQuotaOverrides)
	}
	if cfg.PublicBaseURL != "https://[::1]:443" {
		t.Fatalf("PublicBaseURL = %q, want %q", cfg.PublicBaseURL, "https://[::1]:443")
	}

	// normalizePublicBaseURL rejections.
	for _, badURL := range []string{
		"ftp://example.com",
		"https://user:pass@example.com",
		"https://example.com?a=1",
		"https://example.com#frag",
		"https://example.com\\path",
		"https://example.com:",
		"https://example.com:0",
		"https://example.com:65536",
		"https://example.com/a b",
		"https://example.com\x07",
		string([]byte{0xff, 0xfe}),
	} {
		if got := normalizePublicBaseURL(badURL); got != "" {
			t.Fatalf("normalizePublicBaseURL(%q) = %q, want empty", badURL, got)
		}
	}

	// GOOGLE_GENAI_USE_VERTEXAI fallback when backend unset.
	clearConfigEnv(t)
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "1")
	if got := Load().AIBackend; got != "vertex" {
		t.Fatalf("AIBackend with GOOGLE_GENAI_USE_VERTEXAI=1 = %q, want vertex", got)
	}

	// Effective* methods clamp out-of-range fields to safe defaults.
	zeroCfg := Config{
		MaxUploadMB:                  0,
		ScanMaxDimSingleShelf:        100,
		ScanMaxDimFullShelf:          99999,
		ScanMaxDimQuickIdentify:      -1,
		ScanMaxDimCover:              0,
		ScanPollIntervalMs:           1,
		ScanStreamKeepaliveSec:       999,
		VisionTileTimeoutSec:         1,
		VisionTileRetryBaseMs:        99999,
		VisionTileWorkers:            0,
		VisionBooksPerTile:           2,
		VisionMaxTiles:               100,
		VisionTriageTimeoutSec:       0,
		VisionSingleTriageTimeoutSec: 999,
		HTTPWriteTimeoutSec:          5,
	}
	if zeroCfg.MaxUploadBytes() != int64(DefaultMaxUploadMB)*1024*1024 {
		t.Fatalf("MaxUploadBytes = %d", zeroCfg.MaxUploadBytes())
	}
	if zeroCfg.EffectiveScanMaxDim(ScanModeSingleShelf) != DefaultScanMaxDimSingleShelf ||
		zeroCfg.EffectiveScanMaxDim(ScanModeFullShelf) != DefaultScanMaxDimFullShelf ||
		zeroCfg.EffectiveScanMaxDimQuickIdentify() != DefaultScanMaxDimQuickIdentify ||
		zeroCfg.EffectiveScanMaxDimCover() != DefaultScanMaxDimCover ||
		zeroCfg.EffectiveScanPollIntervalMs() != DefaultScanPollIntervalMs ||
		zeroCfg.EffectiveScanStreamKeepaliveSec() != DefaultScanStreamKeepaliveSec ||
		zeroCfg.EffectiveVisionTileTimeoutSec() != DefaultVisionTileTimeoutSec ||
		zeroCfg.EffectiveVisionTileRetryBaseMs() != DefaultVisionTileRetryBaseMs ||
		zeroCfg.EffectiveVisionTileWorkers() != DefaultVisionTileWorkers ||
		zeroCfg.EffectiveVisionBooksPerTile() != DefaultVisionBooksPerTile ||
		zeroCfg.EffectiveVisionMaxTiles() != DefaultVisionMaxTiles ||
		zeroCfg.EffectiveVisionTriageTimeoutSec() != DefaultVisionTriageTimeoutSec ||
		zeroCfg.EffectiveVisionSingleTriageTimeoutSec() != DefaultVisionSingleTriageTimeoutSec ||
		zeroCfg.EffectiveHTTPWriteTimeoutSec() != DefaultHTTPWriteTimeoutSec {
		t.Fatal("one or more Effective* methods failed to clamp out-of-range values to defaults")
	}
}

func TestConfigLoadR118ConcurrentRace(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("HOST", "127.0.0.1")
	t.Setenv("PORT", "08088")
	t.Setenv("STORAGE_BACKEND", "sqlite")
	t.Setenv("PUBLIC_BASE_URL", "https://example.com:00443/")
	t.Setenv("ALLOWED_ORIGINS", "https://one.example.com, https://two.example.com")
	t.Setenv("USER_QUOTA_OVERRIDES", "u1@example.com:3:4:20")

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				cfg := Load()
				if cfg.Port != "8088" || cfg.PublicBaseURL != "https://example.com:443" {
					t.Errorf("unexpected cfg: port=%q base=%q", cfg.Port, cfg.PublicBaseURL)
				}
				_ = cfg.EffectiveDefaultScanMode()
				_ = cfg.EffectiveVisionResolution(ScanModeFullShelf)
				_ = cfg.EffectiveHTTPWriteTimeoutSec()
				if len(cfg.AllowedOrigins) != 2 || cfg.UserQuotaOverrides["u1@example.com"].QuickScans != 20 {
					t.Errorf("unexpected slices/maps: origins=%v overrides=%v", cfg.AllowedOrigins, cfg.UserQuotaOverrides)
				}
			}
		}()
	}
	wg.Wait()
}

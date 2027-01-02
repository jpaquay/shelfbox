package config

import (
	"path/filepath"
	"slices"
	"sync"
	"testing"
)

func TestConfigHardenR133_LoadDerivationsAndFallbacks(t *testing.T) {
	clearConfigEnv(t)

	// Path derivations, backend/auth case folding, and project/location fallback chains.
	t.Setenv("DATA_DIR", "tmp-data-r133")
	t.Setenv("STORAGE_BACKEND", "FIRESTORE")
	t.Setenv("AUTH_MODE", "FIREBASE")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "gcp-proj-r133")
	t.Setenv("GOOGLE_CLOUD_REGION", "europe-west1")
	t.Setenv("GEMINI_SERVER_BACKEND", "not-a-backend")
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "true")
	t.Setenv("ALLOWED_ORIGINS", " , https://a.example.test , bad\x07origin , https://b.example.test , bad origin , https://c.example.test\u00a0 , "+string([]byte{0xff})+" ")
	t.Setenv("UNLIMITED_EMAILS", "Admin@Example.test;ops@example.test\tnoat,a@b@c,@empty,empty@,bad\u00a0@x.test,"+string([]byte{0xff})+"@x.test")
	t.Setenv("STARTER_QUICK_SCAN_LIMIT", "12")
	t.Setenv("USER_QUOTA_OVERRIDES", "Dup@Example.test:1:2,dup@example.test:4:6,bad:1,too:1:2:3:4,neg:-1:2,plus:+1:2,hi:9999:8888:7777,custom@example.test:2:3:0")

	cfg := Load()
	if cfg.CoversDir != filepath.Join("tmp-data-r133", "covers") ||
		cfg.ScansDir != filepath.Join("tmp-data-r133", "scans") ||
		cfg.DBPath != filepath.Join("tmp-data-r133", "shelfbox.db") {
		t.Fatalf("unexpected derived dirs: covers=%q scans=%q db=%q", cfg.CoversDir, cfg.ScansDir, cfg.DBPath)
	}
	if cfg.StorageBackend != "firestore" || cfg.AuthMode != "firebase" {
		t.Fatalf("unexpected backend/auth: %q / %q", cfg.StorageBackend, cfg.AuthMode)
	}
	if cfg.FirestoreProjectID != "gcp-proj-r133" || cfg.FirebaseProjectID != "gcp-proj-r133" || cfg.VertexProjectID != "gcp-proj-r133" {
		t.Fatalf("unexpected project fallback chain: fs=%q fb=%q v=%q", cfg.FirestoreProjectID, cfg.FirebaseProjectID, cfg.VertexProjectID)
	}
	if cfg.VertexLocation != "europe-west1" {
		t.Fatalf("VertexLocation = %q, want europe-west1", cfg.VertexLocation)
	}
	// Explicit invalid GEMINI_SERVER_BACKEND does not fall through to GOOGLE_GENAI_USE_VERTEXAI.
	if cfg.AIBackend != DefaultAIBackend {
		t.Fatalf("AIBackend = %q, want %q", cfg.AIBackend, DefaultAIBackend)
	}

	wantOrigins := []string{"https://a.example.test", "https://b.example.test"}
	if !slices.Equal(cfg.AllowedOrigins, wantOrigins) {
		t.Fatalf("AllowedOrigins = %v, want %v", cfg.AllowedOrigins, wantOrigins)
	}
	wantEmails := []string{"admin@example.test", "ops@example.test"}
	if !slices.Equal(cfg.UnlimitedEmails, wantEmails) {
		t.Fatalf("UnlimitedEmails = %v, want %v", cfg.UnlimitedEmails, wantEmails)
	}
	if got := cfg.UserQuotaOverrides["dup@example.test"]; got != (UserQuotaOverride{Scans: 4, Voice: 6, QuickScans: 20}) {
		t.Fatalf("dup override = %+v, want {4 6 20}", got)
	}
	if got := cfg.UserQuotaOverrides["hi@example.test"]; got.Scans != 0 || got.Voice != 0 || got.QuickScans != 0 {
		// "hi" has no '@', so it must be rejected.
		t.Fatalf("invalid email override should be skipped, got %+v", got)
	}
	if got := cfg.UserQuotaOverrides["custom@example.test"]; got != (UserQuotaOverride{Scans: 2, Voice: 3, QuickScans: 0}) {
		t.Fatalf("custom override = %+v, want {2 3 0}", got)
	}
	if _, exists := cfg.UserQuotaOverrides["bad"]; exists {
		t.Fatal("malformed 2-part override should be skipped")
	}

	// Verify parseUserQuotaOverrides clamps defaultQuickScans and 5000 upper cap.
	ov := parseUserQuotaOverrides("cap@example.test:9999:8888:7777,dflt@example.test:0:1", -5)
	if got := ov["cap@example.test"]; got != (UserQuotaOverride{Scans: 5000, Voice: 5000, QuickScans: 5000}) {
		t.Fatalf("cap override = %+v, want {5000 5000 5000}", got)
	}
	if got := ov["dflt@example.test"]; got != (UserQuotaOverride{Scans: 0, Voice: 1, QuickScans: 0}) {
		t.Fatalf("dflt negative default override = %+v, want {0 1 0}", got)
	}
	ovHigh := parseUserQuotaOverrides("hi@example.test:1:1", 9999)
	if got := ovHigh["hi@example.test"]; got != (UserQuotaOverride{Scans: 1, Voice: 1, QuickScans: 5000}) {
		t.Fatalf("high default override = %+v, want {1 1 5000}", got)
	}
	if parseUserQuotaOverrides("  \t ", 10) != nil {
		t.Fatal("expected nil map for blank overrides")
	}

	// Verify higher-priority fallback vars win cleanly; clearing GEMINI_SERVER_BACKEND enables AI_BACKEND fallback.
	t.Setenv("VERTEX_AI_PROJECT", "vertex-ai-proj-r133")
	t.Setenv("VERTEX_AI_LOCATION", "us-east4")
	t.Setenv("STORAGE_BACKEND", "unknown")
	t.Setenv("AUTH_MODE", "unknown")
	t.Setenv("AI_BACKEND", "gemini")
	cfg = Load()
	if cfg.AIBackend != DefaultAIBackend {
		t.Fatalf("expected invalid GEMINI_SERVER_BACKEND to take precedence over AI_BACKEND, got %q", cfg.AIBackend)
	}
	t.Setenv("GEMINI_SERVER_BACKEND", "")
	cfg = Load()
	if cfg.VertexProjectID != "vertex-ai-proj-r133" || cfg.VertexLocation != "us-east4" {
		t.Fatalf("unexpected vertex ai fallback: %q / %q", cfg.VertexProjectID, cfg.VertexLocation)
	}
	if cfg.StorageBackend != "sqlite" || cfg.AuthMode != "none" || cfg.AIBackend != "aistudio" {
		t.Fatalf("unexpected normalized backends: storage=%q auth=%q ai=%q", cfg.StorageBackend, cfg.AuthMode, cfg.AIBackend)
	}
}

func TestConfigHardenR133_EffectiveBoundsAndModelValidators(t *testing.T) {
	// Zero-value Config{} falls back to every documented default.
	var zero Config
	if zero.MaxUploadBytes() != DefaultMaxUploadMB*1024*1024 {
		t.Fatalf("zero MaxUploadBytes = %d", zero.MaxUploadBytes())
	}
	if zero.EffectiveDefaultScanMode() != DefaultScanMode {
		t.Fatalf("zero EffectiveDefaultScanMode = %q", zero.EffectiveDefaultScanMode())
	}
	if zero.EffectiveScanMaxDim(ScanModeSingleShelf) != DefaultScanMaxDimSingleShelf ||
		zero.EffectiveScanMaxDim(ScanModeFullShelf) != DefaultScanMaxDimFullShelf ||
		zero.EffectiveScanMaxDimQuickIdentify() != DefaultScanMaxDimQuickIdentify ||
		zero.EffectiveScanMaxDimCover() != DefaultScanMaxDimCover {
		t.Fatal("unexpected zero scan max dim fallback")
	}
	if zero.EffectiveScanPollIntervalMs() != DefaultScanPollIntervalMs ||
		zero.EffectiveScanStreamKeepaliveSec() != DefaultScanStreamKeepaliveSec {
		t.Fatal("unexpected zero scan polling/keepalive fallback")
	}
	if zero.EffectiveVisionResolution(ScanModeSingleShelf) != DefaultVisionSingleShelfResolution ||
		zero.EffectiveVisionResolution(ScanModeFullShelf) != DefaultVisionFullShelfResolution {
		t.Fatal("unexpected zero vision resolution fallback")
	}
	if zero.EffectiveVisionTileTimeoutSec() != DefaultVisionTileTimeoutSec ||
		zero.EffectiveVisionTileRetryBaseMs() != DefaultVisionTileRetryBaseMs ||
		zero.EffectiveVisionTileWorkers() != DefaultVisionTileWorkers ||
		zero.EffectiveVisionBooksPerTile() != DefaultVisionBooksPerTile ||
		zero.EffectiveVisionMaxTiles() != DefaultVisionMaxTiles ||
		zero.EffectiveVisionTriageTimeoutSec() != DefaultVisionTriageTimeoutSec ||
		zero.EffectiveVisionSingleTriageTimeoutSec() != DefaultVisionSingleTriageTimeoutSec ||
		zero.EffectiveHTTPWriteTimeoutSec() != DefaultHTTPWriteTimeoutSec {
		t.Fatal("unexpected zero vision/http timeout fallback")
	}

	// Out-of-range high values also fall back to defaults.
	high := Config{
		MaxUploadMB:                  101,
		ScanMaxDimSingleShelf:        10001,
		ScanMaxDimFullShelf:          10001,
		ScanMaxDimQuickIdentify:      10001,
		ScanMaxDimCover:              10001,
		ScanPollIntervalMs:           30001,
		ScanStreamKeepaliveSec:       61,
		VisionTileTimeoutSec:         301,
		VisionTileRetryBaseMs:        10001,
		VisionTileWorkers:            13,
		VisionBooksPerTile:           61,
		VisionMaxTiles:               25,
		VisionTriageTimeoutSec:       61,
		VisionSingleTriageTimeoutSec: 61,
		HTTPWriteTimeoutSec:          1801,
	}
	if high.MaxUploadBytes() != DefaultMaxUploadMB*1024*1024 ||
		high.EffectiveScanPollIntervalMs() != DefaultScanPollIntervalMs ||
		high.EffectiveScanStreamKeepaliveSec() != DefaultScanStreamKeepaliveSec ||
		high.EffectiveVisionTileTimeoutSec() != DefaultVisionTileTimeoutSec ||
		high.EffectiveVisionTileRetryBaseMs() != DefaultVisionTileRetryBaseMs ||
		high.EffectiveVisionTileWorkers() != DefaultVisionTileWorkers ||
		high.EffectiveVisionBooksPerTile() != DefaultVisionBooksPerTile ||
		high.EffectiveVisionMaxTiles() != DefaultVisionMaxTiles ||
		high.EffectiveVisionTriageTimeoutSec() != DefaultVisionTriageTimeoutSec ||
		high.EffectiveVisionSingleTriageTimeoutSec() != DefaultVisionSingleTriageTimeoutSec ||
		high.EffectiveHTTPWriteTimeoutSec() != DefaultHTTPWriteTimeoutSec {
		t.Fatal("out-of-range high Config did not fall back to defaults")
	}

	// Exact lower boundaries are preserved.
	low := Config{
		MaxUploadMB:                  1,
		ScanMaxDimSingleShelf:        512,
		ScanMaxDimFullShelf:          512,
		ScanMaxDimQuickIdentify:      512,
		ScanMaxDimCover:              512,
		ScanPollIntervalMs:           500,
		ScanStreamKeepaliveSec:       2,
		VisionTileTimeoutSec:         10,
		VisionTileRetryBaseMs:        100,
		VisionTileWorkers:            1,
		VisionBooksPerTile:           8,
		VisionMaxTiles:               1,
		VisionTriageTimeoutSec:       3,
		VisionSingleTriageTimeoutSec: 3,
		HTTPWriteTimeoutSec:          30,
	}
	if low.MaxUploadBytes() != 1024*1024 ||
		low.EffectiveScanMaxDim(ScanModeSingleShelf) != 512 ||
		low.EffectiveScanPollIntervalMs() != 500 ||
		low.EffectiveScanStreamKeepaliveSec() != 2 ||
		low.EffectiveVisionTileWorkers() != 1 ||
		low.EffectiveVisionBooksPerTile() != 8 ||
		low.EffectiveVisionMaxTiles() != 1 ||
		low.EffectiveHTTPWriteTimeoutSec() != 30 {
		t.Fatal("exact lower boundary Config values were not preserved")
	}

	// Model, thinking level, scan mode, and media resolution validators.
	if !IsAllowedVisionModel(" "+ModelGemini4Neon+" ") || IsAllowedVisionModel("unknown-model") {
		t.Fatal("unexpected IsAllowedVisionModel result")
	}
	if NormalizeVisionModel("unknown-model") != DefaultVisionModel {
		t.Fatal("unexpected NormalizeVisionModel fallback")
	}
	if !IsAllowedSummaryModel(ModelGemini35FlashLite) || NormalizeSummaryModel("nope") != DefaultSummaryModel {
		t.Fatal("unexpected summary model validation")
	}
	if !IsAllowedLiveModel(ModelGeminiLive1) || NormalizeLiveModel("nope") != DefaultLiveModel {
		t.Fatal("unexpected live model validation")
	}
	if NormalizeThinkingLevel(" HIGH ") != "high" || NormalizeThinkingLevel("extreme") != DefaultGeminiSummaryThinkingLevel {
		t.Fatal("unexpected thinking level normalization")
	}
	if !IsValidScanMode(" FULL_SHELF ") || IsValidScanMode("invalid") || NormalizeScanMode("invalid") != DefaultScanMode {
		t.Fatal("unexpected scan mode validation")
	}
	if NormalizeMediaResolution("ULTRA_HIGH", "low") != MediaResolutionUltraHigh ||
		NormalizeMediaResolution("bad", " MEDIUM ") != MediaResolutionMedium ||
		NormalizeMediaResolution("bad", "also-bad") != MediaResolutionHigh {
		t.Fatal("unexpected media resolution fallback chain")
	}

	// getEnvBool and getEnvInt edge cases.
	const bKey = "SHELFBOX_R133_BOOL"
	for _, truthy := range []string{"true", "1", " YES ", "On"} {
		t.Setenv(bKey, truthy)
		if !getEnvBool(bKey, false) {
			t.Fatalf("getEnvBool(%q) = false, want true", truthy)
		}
	}
	for _, falsy := range []string{"false", "0", " NO ", "Off"} {
		t.Setenv(bKey, falsy)
		if getEnvBool(bKey, true) {
			t.Fatalf("getEnvBool(%q) = true, want false", falsy)
		}
	}
	for _, bad := range []string{"maybe", "true\n", "\t1"} {
		t.Setenv(bKey, bad)
		if !getEnvBool(bKey, true) {
			t.Fatalf("getEnvBool(%q) should fall back to true", bad)
		}
	}

	const iKey = "SHELFBOX_R133_INT"
	t.Setenv(iKey, "+5")
	if got := getEnvInt(iKey, 9, 0, 10); got != 9 {
		t.Fatalf("getEnvInt(+5, min=0) = %d, want 9", got)
	}
	t.Setenv(iKey, "-5")
	if got := getEnvInt(iKey, 9, -10, 10); got != -5 {
		t.Fatalf("getEnvInt(-5, min=-10) = %d, want -5", got)
	}
	t.Setenv(iKey, "5\x07")
	if got := getEnvInt(iKey, 9, 0, 10); got != 9 {
		t.Fatalf("getEnvInt(control) = %d, want 9", got)
	}
}

func TestConfigHardenR133_ConcurrentValidationAndEffectiveRace(t *testing.T) {
	t.Parallel()

	cfg := Config{
		MaxUploadMB:                  15,
		DefaultScanMode:              ScanModeFullShelf,
		ScanMaxDimSingleShelf:        2048,
		ScanMaxDimFullShelf:          3200,
		VisionSingleShelfResolution:  MediaResolutionHigh,
		VisionFullShelfResolution:    MediaResolutionUltraHigh,
		VisionTileTimeoutSec:         60,
		VisionTileWorkers:            4,
		HTTPWriteTimeoutSec:          90,
		VisionTileRetryBaseMs:        400,
		VisionBooksPerTile:           16,
		VisionMaxTiles:               10,
		VisionTriageTimeoutSec:       10,
		VisionSingleTriageTimeoutSec: 6,
		ScanPollIntervalMs:           1500,
		ScanStreamKeepaliveSec:       8,
	}

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				_ = cfg.MaxUploadBytes()
				_ = cfg.EffectiveDefaultScanMode()
				_ = cfg.EffectiveScanMaxDim(ScanModeFullShelf)
				_ = cfg.EffectiveVisionResolution(ScanModeSingleShelf)
				_ = cfg.EffectiveVisionTileWorkers()
				_ = NormalizeVisionModel(ModelGemini4Helium)
				_ = NormalizeSummaryModel(ModelGemini35FlashLite)
				_ = NormalizeLiveModel(ModelGeminiLive1)
				_ = NormalizeThinkingLevel("low")
				_ = normalizePort("00443")
				_ = normalizePublicBaseURL("https://example.test:00443/app/")
				_ = isValidEmailAddr("user@example.test")
				if (id+i)%5 == 0 {
					_ = parseUserQuotaOverrides("u@example.test:3:4:15", 20)
				}
			}
		}(g)
	}
	wg.Wait()
}

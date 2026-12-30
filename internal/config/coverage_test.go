package config

import "testing"

func TestConfigEffectiveFallbacksAndHelpers(t *testing.T) {
	// IsValidScanMode
	if !IsValidScanMode("single_shelf") || !IsValidScanMode(" FULL_SHELF ") {
		t.Fatal("expected valid scan modes to return true")
	}
	if IsValidScanMode("") || IsValidScanMode("panorama") {
		t.Fatal("expected invalid scan modes to return false")
	}

	// NormalizeMediaResolution fallback branches
	if got := NormalizeMediaResolution("bogus", "LOW"); got != MediaResolutionLow {
		t.Fatalf("expected fallback low, got %q", got)
	}
	if got := NormalizeMediaResolution("bogus", "still-bogus"); got != MediaResolutionHigh {
		t.Fatalf("expected final fallback high, got %q", got)
	}

	// Zero-value Config exercises all default branches of Effective* helpers and MaxUploadBytes.
	var zero Config
	if zero.MaxUploadBytes() != int64(DefaultMaxUploadMB)*1024*1024 {
		t.Fatalf("unexpected zero MaxUploadBytes: %d", zero.MaxUploadBytes())
	}
	if zero.EffectiveScanMaxDim(ScanModeSingleShelf) != DefaultScanMaxDimSingleShelf {
		t.Fatalf("unexpected single shelf max dim: %d", zero.EffectiveScanMaxDim(ScanModeSingleShelf))
	}
	if zero.EffectiveScanMaxDim(ScanModeFullShelf) != DefaultScanMaxDimFullShelf {
		t.Fatalf("unexpected full shelf max dim: %d", zero.EffectiveScanMaxDim(ScanModeFullShelf))
	}
	if zero.EffectiveScanMaxDimQuickIdentify() != DefaultScanMaxDimQuickIdentify {
		t.Fatalf("unexpected quick identify max dim")
	}
	if zero.EffectiveScanMaxDimCover() != DefaultScanMaxDimCover {
		t.Fatalf("unexpected cover max dim")
	}
	if zero.EffectiveScanPollIntervalMs() != DefaultScanPollIntervalMs {
		t.Fatalf("unexpected poll interval")
	}
	if zero.EffectiveScanStreamKeepaliveSec() != DefaultScanStreamKeepaliveSec {
		t.Fatalf("unexpected stream keepalive")
	}
	if zero.EffectiveVisionTileTimeoutSec() != DefaultVisionTileTimeoutSec {
		t.Fatalf("unexpected tile timeout")
	}
	if zero.EffectiveVisionTileRetryBaseMs() != DefaultVisionTileRetryBaseMs {
		t.Fatalf("unexpected tile retry base")
	}
	if zero.EffectiveVisionTileWorkers() != DefaultVisionTileWorkers {
		t.Fatalf("unexpected tile workers")
	}
	if zero.EffectiveVisionBooksPerTile() != DefaultVisionBooksPerTile {
		t.Fatalf("unexpected books per tile")
	}
	if zero.EffectiveVisionMaxTiles() != DefaultVisionMaxTiles {
		t.Fatalf("unexpected max tiles")
	}
	if zero.EffectiveVisionTriageTimeoutSec() != DefaultVisionTriageTimeoutSec {
		t.Fatalf("unexpected triage timeout")
	}
	if zero.EffectiveVisionSingleTriageTimeoutSec() != DefaultVisionSingleTriageTimeoutSec {
		t.Fatalf("unexpected single triage timeout")
	}
	if zero.EffectiveHTTPWriteTimeoutSec() != DefaultHTTPWriteTimeoutSec {
		t.Fatalf("unexpected http write timeout")
	}

	// parseUserQuotaOverrides clamping & invalid-only branches
	if got := parseUserQuotaOverrides("", 25); got != nil {
		t.Fatalf("expected nil for empty input, got %#v", got)
	}
	if got := parseUserQuotaOverrides("only:two, a:1:2:3:4, bad@example.com:1:2:-5", 25); got != nil {
		t.Fatalf("expected nil for invalid-only input, got %#v", got)
	}
	clamped := parseUserQuotaOverrides("cap@example.com:9999:8888:7777", 25)
	ov := clamped["cap@example.com"]
	if ov.Scans != 5000 || ov.Voice != 5000 || ov.QuickScans != 5000 {
		t.Fatalf("expected values clamped to 5000, got %+v", ov)
	}

	// Invalid integer and negative values with valid emails are skipped; zero values are allowed.
	mixed := parseUserQuotaOverrides(
		"badscan@example.com:abc:5; badvoice@example.com:5:xyz\tnegscan@example.com:-1:5, negvoice@example.com:5:-1, zero@example.com:0:0:0, small@example.com:2:1",
		25,
	)
	if len(mixed) != 2 {
		t.Fatalf("expected 2 valid entries, got %d (%#v)", len(mixed), mixed)
	}
	if z := mixed["zero@example.com"]; z.Scans != 0 || z.Voice != 0 || z.QuickScans != 0 {
		t.Fatalf("expected zero override preserved, got %+v", z)
	}
	if sm := mixed["small@example.com"]; sm.Scans != 2 || sm.Voice != 1 || sm.QuickScans != 25 {
		t.Fatalf("expected defaultQuickScans=25 when > scans*5, got %+v", sm)
	}
}

func TestConfigEnvHelpersAndPrecedenceEdgeCases(t *testing.T) {
	clearConfigEnv(t)

	// getEnvBool truthy/falsy/fallback
	for _, v := range []string{"true", "1", "YES", " on "} {
		t.Setenv("TEST_BOOL", v)
		if !getEnvBool("TEST_BOOL", false) {
			t.Fatalf("expected %q to parse true", v)
		}
	}
	for _, v := range []string{"false", "0", "NO", " off "} {
		t.Setenv("TEST_BOOL", v)
		if getEnvBool("TEST_BOOL", true) {
			t.Fatalf("expected %q to parse false", v)
		}
	}
	t.Setenv("TEST_BOOL", "maybe")
	if !getEnvBool("TEST_BOOL", true) || getEnvBool("TEST_BOOL", false) {
		t.Fatal("expected invalid bool to return fallback")
	}

	// getEnvInt exact boundary values and out-of-bounds
	t.Setenv("TEST_INT", " 10 ")
	if got := getEnvInt("TEST_INT", 50, 10, 100); got != 10 {
		t.Fatalf("expected min boundary 10, got %d", got)
	}
	t.Setenv("TEST_INT", "100")
	if got := getEnvInt("TEST_INT", 50, 10, 100); got != 100 {
		t.Fatalf("expected max boundary 100, got %d", got)
	}
	t.Setenv("TEST_INT", "9")
	if got := getEnvInt("TEST_INT", 50, 10, 100); got != 50 {
		t.Fatalf("expected fallback 50 for min-1, got %d", got)
	}
	t.Setenv("TEST_INT", "101")
	if got := getEnvInt("TEST_INT", 50, 10, 100); got != 50 {
		t.Fatalf("expected fallback 50 for max+1, got %d", got)
	}

	// normalizeAIBackend aliases
	for input, want := range map[string]string{
		"VERTEX":    "vertex",
		" vertexai": "vertex",
		"aistudio":  "aistudio",
		"GEMINI":    "aistudio",
		"api_key":   "aistudio",
		"":          DefaultAIBackend,
		"unknown":   DefaultAIBackend,
	} {
		if got := normalizeAIBackend(input); got != want {
			t.Fatalf("normalizeAIBackend(%q) = %q, want %q", input, got, want)
		}
	}

	// Effective* helpers with invalid scan mode fall back to single_shelf defaults
	var zero Config
	if got := zero.EffectiveScanMaxDim("unknown"); got != DefaultScanMaxDimSingleShelf {
		t.Fatalf("expected single shelf dim fallback, got %d", got)
	}
	if got := zero.EffectiveVisionResolution("unknown"); got != DefaultVisionSingleShelfResolution {
		t.Fatalf("expected single shelf resolution fallback, got %q", got)
	}
	if got := zero.EffectiveVisionResolution(ScanModeFullShelf); got != DefaultVisionFullShelfResolution {
		t.Fatalf("expected full shelf resolution fallback, got %q", got)
	}

	// Normalize helpers trim whitespace and reject invalid values
	if NormalizeVisionModel("  "+ModelGemini4Carbon+"  ") != ModelGemini4Carbon || NormalizeVisionModel("") != DefaultVisionModel {
		t.Fatal("unexpected NormalizeVisionModel result")
	}
	if NormalizeSummaryModel("  "+ModelGemini38Flash+"  ") != ModelGemini38Flash || NormalizeSummaryModel("x") != DefaultSummaryModel {
		t.Fatal("unexpected NormalizeSummaryModel result")
	}
	if NormalizeLiveModel("  "+ModelGeminiLive1+"  ") != ModelGeminiLive1 || NormalizeLiveModel("x") != DefaultLiveModel {
		t.Fatal("unexpected NormalizeLiveModel result")
	}
	if NormalizeScanMode("  FULL_SHELF ") != ScanModeFullShelf || NormalizeScanMode("x") != DefaultScanMode {
		t.Fatal("unexpected NormalizeScanMode result")
	}

	// Project/location precedence & empty list separators
	t.Setenv("GOOGLE_CLOUD_PROJECT", "gcp-fallback")
	t.Setenv("FIRESTORE_PROJECT_ID", "fs-explicit")
	t.Setenv("FIREBASE_PROJECT_ID", "fb-explicit")
	t.Setenv("GOOGLE_CLOUD_LOCATION", "us-east1")
	t.Setenv("ALLOWED_ORIGINS", " , , ")
	t.Setenv("UNLIMITED_EMAILS", " ; \t ")
	cfg := Load()
	if cfg.FirestoreProjectID != "fs-explicit" || cfg.FirebaseProjectID != "fb-explicit" || cfg.VertexProjectID != "gcp-fallback" {
		t.Fatalf("unexpected project precedence: fs=%q fb=%q vertex=%q", cfg.FirestoreProjectID, cfg.FirebaseProjectID, cfg.VertexProjectID)
	}
	if cfg.VertexLocation != "us-east1" {
		t.Fatalf("expected GOOGLE_CLOUD_LOCATION=us-east1, got %q", cfg.VertexLocation)
	}
	if len(cfg.AllowedOrigins) != 0 || len(cfg.UnlimitedEmails) != 0 {
		t.Fatalf("expected empty lists for delimiter-only env vars, got origins=%#v emails=%#v", cfg.AllowedOrigins, cfg.UnlimitedEmails)
	}
}

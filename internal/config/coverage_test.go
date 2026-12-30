package config

import (
	"sync"
	"testing"
)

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

func TestConfigHardeningBoundsAndInvalidEnvValues(t *testing.T) {
	clearConfigEnv(t)

	// Invalid PORT falls back to DefaultPort; valid boundary ports accepted.
	for _, badPort := range []string{"0", "-1", "+8080", "80_80", "65536", "99999999999999999999", "not-a-port", "8080\n"} {
		t.Setenv("PORT", badPort)
		if got := Load().Port; got != DefaultPort {
			t.Fatalf("expected PORT=%q to fall back to %q, got %q", badPort, DefaultPort, got)
		}
	}
	for _, okPort := range []string{"1", "65535", " 8443 "} {
		t.Setenv("PORT", okPort)
		want := okPort
		if okPort == " 8443 " {
			want = "8443"
		}
		if got := Load().Port; got != want {
			t.Fatalf("expected PORT=%q -> %q, got %q", okPort, want, got)
		}
	}

	// PUBLIC_BASE_URL rejects non-HTTP(S) schemes, missing host, userinfo, query/fragment, spaces, bad port, and control chars.
	for _, badURL := range []string{
		"javascript:alert(1)",
		"ftp://example.com",
		"https://example.com\r\n",
		"example.com",
		"https://",
		"http://   ",
		"http://:8080",
		"https://user:pass@example.com",
		"https://example.com?foo=bar",
		"https://example.com#frag",
		"https://evil example.com",
		"https://example.com:99999",
		"https://example.com:0",
	} {
		t.Setenv("PUBLIC_BASE_URL", badURL)
		if got := Load().PublicBaseURL; got != "" {
			t.Fatalf("expected PUBLIC_BASE_URL=%q to be cleared, got %q", badURL, got)
		}
	}
	t.Setenv("PUBLIC_BASE_URL", "http://localhost:8080/")
	if got := Load().PublicBaseURL; got != "http://localhost:8080" {
		t.Fatalf("expected trimmed http URL, got %q", got)
	}
	t.Setenv("PUBLIC_BASE_URL", "https://example.com/shelfbox/")
	if got := Load().PublicBaseURL; got != "https://example.com/shelfbox" {
		t.Fatalf("expected trimmed https subpath URL, got %q", got)
	}

	// Control characters rejected in HOST, DATA_DIR, GCS_BUCKET, FIRESTORE_DATABASE_ID, GEMINI_LIVE_VOICE, ALLOWED_ORIGINS, UNLIMITED_EMAILS.
	if !hasControlChar("Puck\x00") {
		t.Fatal("expected hasControlChar to detect NUL byte")
	}
	if isValidEmailAddr("") || isValidEmailAddr("bad@example.com\n") {
		t.Fatal("expected isValidEmailAddr to reject empty and control-char emails")
	}
	t.Setenv("HOST", "0.0.0.0\r\n")
	t.Setenv("DATA_DIR", "/tmp/bad\r\ndir")
	t.Setenv("GCS_BUCKET", "bad\nbucket")
	t.Setenv("FIRESTORE_DATABASE_ID", "bad\tdb")
	t.Setenv("GEMINI_LIVE_VOICE", "Puck\x7f")
	t.Setenv("ALLOWED_ORIGINS", "https://ok.example.com, https://bad.example.com\n, https://good2.example.com")
	t.Setenv("UNLIMITED_EMAILS", "ok@example.com, @bad, bad@, a@b@c, ctrl@example.com\x7f, good2@example.com")
	cfg := Load()
	if cfg.Host != DefaultHost {
		t.Fatalf("expected HOST fallback %q, got %q", DefaultHost, cfg.Host)
	}
	if cfg.DataDir != DefaultDataDir {
		t.Fatalf("expected DATA_DIR fallback %q, got %q", DefaultDataDir, cfg.DataDir)
	}
	if cfg.GCSBucket != "" {
		t.Fatalf("expected GCS_BUCKET with control char cleared, got %q", cfg.GCSBucket)
	}
	if cfg.FirestoreDatabaseID != "(default)" {
		t.Fatalf("expected FIRESTORE_DATABASE_ID fallback (default), got %q", cfg.FirestoreDatabaseID)
	}
	if cfg.LiveVoice != DefaultLiveVoice {
		t.Fatalf("expected LiveVoice fallback %q, got %q", DefaultLiveVoice, cfg.LiveVoice)
	}
	if len(cfg.AllowedOrigins) != 2 || cfg.AllowedOrigins[0] != "https://ok.example.com" || cfg.AllowedOrigins[1] != "https://good2.example.com" {
		t.Fatalf("unexpected filtered AllowedOrigins: %#v", cfg.AllowedOrigins)
	}
	if len(cfg.UnlimitedEmails) != 2 || cfg.UnlimitedEmails[0] != "ok@example.com" || cfg.UnlimitedEmails[1] != "good2@example.com" {
		t.Fatalf("unexpected filtered UnlimitedEmails: %#v", cfg.UnlimitedEmails)
	}

	// parseUserQuotaOverrides rejects malformed emails and clamps derived quick scans to 5000.
	ov := parseUserQuotaOverrides("@bad:1:2, bad@:1:2, a@b@c:1:2, high@example.com:5000:10, zero@example.com:0:0", -50)
	if len(ov) != 2 {
		t.Fatalf("expected 2 valid overrides, got %d (%#v)", len(ov), ov)
	}
	if high := ov["high@example.com"]; high.Scans != 5000 || high.QuickScans != 5000 {
		t.Fatalf("expected high override quick scans clamped to 5000, got %+v", high)
	}
	if zero := ov["zero@example.com"]; zero.QuickScans != 0 {
		t.Fatalf("expected negative defaultQuickScans clamped to 0, got %+v", zero)
	}

	// Direct Config structs with out-of-range fields fall back safely in MaxUploadBytes and Effective*.
	oob := Config{
		MaxUploadMB:                  9999,
		ScanMaxDimSingleShelf:        100,
		ScanMaxDimFullShelf:          99999,
		ScanMaxDimQuickIdentify:      -5,
		ScanMaxDimCover:              50000,
		ScanPollIntervalMs:           10,
		ScanStreamKeepaliveSec:       999,
		VisionTileTimeoutSec:         1,
		VisionTileRetryBaseMs:        999999,
		VisionTileWorkers:            99,
		VisionBooksPerTile:           2,
		VisionMaxTiles:               100,
		VisionTriageTimeoutSec:       0,
		VisionSingleTriageTimeoutSec: 999,
		HTTPWriteTimeoutSec:          5,
	}
	if oob.MaxUploadBytes() != int64(DefaultMaxUploadMB)*1024*1024 ||
		oob.EffectiveScanMaxDim(ScanModeSingleShelf) != DefaultScanMaxDimSingleShelf ||
		oob.EffectiveScanMaxDim(ScanModeFullShelf) != DefaultScanMaxDimFullShelf ||
		oob.EffectiveScanMaxDimQuickIdentify() != DefaultScanMaxDimQuickIdentify ||
		oob.EffectiveScanMaxDimCover() != DefaultScanMaxDimCover ||
		oob.EffectiveScanPollIntervalMs() != DefaultScanPollIntervalMs ||
		oob.EffectiveScanStreamKeepaliveSec() != DefaultScanStreamKeepaliveSec ||
		oob.EffectiveVisionTileTimeoutSec() != DefaultVisionTileTimeoutSec ||
		oob.EffectiveVisionTileRetryBaseMs() != DefaultVisionTileRetryBaseMs ||
		oob.EffectiveVisionTileWorkers() != DefaultVisionTileWorkers ||
		oob.EffectiveVisionBooksPerTile() != DefaultVisionBooksPerTile ||
		oob.EffectiveVisionMaxTiles() != DefaultVisionMaxTiles ||
		oob.EffectiveVisionTriageTimeoutSec() != DefaultVisionTriageTimeoutSec ||
		oob.EffectiveVisionSingleTriageTimeoutSec() != DefaultVisionSingleTriageTimeoutSec ||
		oob.EffectiveHTTPWriteTimeoutSec() != DefaultHTTPWriteTimeoutSec {
		t.Fatalf("expected all out-of-range Config fields to fall back to defaults: %+v", oob)
	}

	// Concurrent reads of Config Load() and Effective* helpers are race-free.
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				c := Load()
				_ = c.MaxUploadBytes()
				_ = c.EffectiveScanMaxDim(ScanModeFullShelf)
				_ = c.EffectiveVisionResolution(ScanModeSingleShelf)
				_ = c.EffectiveHTTPWriteTimeoutSec()
			}
		}()
	}
	wg.Wait()
}

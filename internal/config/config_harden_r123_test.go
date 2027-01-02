package config

import (
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestConfigBackendAndFallbackChainsR123(t *testing.T) {
	// GEMINI_SERVER_BACKEND aliases and precedence over AI_BACKEND and GOOGLE_GENAI_USE_VERTEXAI.
	cases := []struct {
		name      string
		geminiSrv string
		aiBackend string
		useVertex string
		want      string
	}{
		{"vertexai alias", "vertexai", "", "", "vertex"},
		{"gemini alias", "gemini", "", "", "aistudio"},
		{"api_key alias", "api_key", "", "", "aistudio"},
		{"spaces fallback to AI_BACKEND", "   ", "vertex", "", "vertex"},
		{"both blank use vertex flag", "   ", "  ", "true", "vertex"},
		{"explicit aistudio beats vertex flag", "aistudio", "", "true", "aistudio"},
		{"explicit unknown stays auto despite flag", "custom-r123", "", "true", DefaultAIBackend},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearConfigEnv(t)
			t.Setenv("GEMINI_SERVER_BACKEND", tc.geminiSrv)
			t.Setenv("AI_BACKEND", tc.aiBackend)
			t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", tc.useVertex)
			if got := Load().AIBackend; got != tc.want {
				t.Fatalf("AIBackend = %q, want %q", got, tc.want)
			}
		})
	}

	// Vertex project fallback chain: VERTEX_PROJECT_ID > VERTEX_AI_PROJECT > GOOGLE_CLOUD_PROJECT > FIRESTORE_PROJECT_ID.
	clearConfigEnv(t)
	t.Setenv("FIRESTORE_PROJECT_ID", "proj-fs-r123")
	if got := Load().VertexProjectID; got != "proj-fs-r123" {
		t.Fatalf("fallback to FIRESTORE_PROJECT_ID = %q", got)
	}
	t.Setenv("GOOGLE_CLOUD_PROJECT", "proj-gcp-r123")
	if got := Load().VertexProjectID; got != "proj-gcp-r123" {
		t.Fatalf("fallback to GOOGLE_CLOUD_PROJECT = %q", got)
	}
	t.Setenv("VERTEX_AI_PROJECT", "proj-vai-r123")
	if got := Load().VertexProjectID; got != "proj-vai-r123" {
		t.Fatalf("fallback to VERTEX_AI_PROJECT = %q", got)
	}
	t.Setenv("VERTEX_PROJECT_ID", "proj-vp-r123")
	if got := Load().VertexProjectID; got != "proj-vp-r123" {
		t.Fatalf("VERTEX_PROJECT_ID = %q", got)
	}

	// Vertex location fallback chain.
	clearConfigEnv(t)
	if got := Load().VertexLocation; got != DefaultVertexLocation {
		t.Fatalf("default VertexLocation = %q, want %q", got, DefaultVertexLocation)
	}
	t.Setenv("GOOGLE_CLOUD_REGION", "reg-r123")
	if got := Load().VertexLocation; got != "reg-r123" {
		t.Fatalf("GOOGLE_CLOUD_REGION = %q", got)
	}
	t.Setenv("GOOGLE_CLOUD_LOCATION", "loc-r123")
	if got := Load().VertexLocation; got != "loc-r123" {
		t.Fatalf("GOOGLE_CLOUD_LOCATION = %q", got)
	}
	t.Setenv("VERTEX_AI_LOCATION", "vai-loc-r123")
	if got := Load().VertexLocation; got != "vai-loc-r123" {
		t.Fatalf("VERTEX_AI_LOCATION = %q", got)
	}
	t.Setenv("VERTEX_LOCATION", "vp-loc-r123")
	if got := Load().VertexLocation; got != "vp-loc-r123" {
		t.Fatalf("VERTEX_LOCATION = %q", got)
	}

	// Storage backend and auth mode normalize unknown values safely.
	clearConfigEnv(t)
	t.Setenv("STORAGE_BACKEND", "FIRESTORE")
	t.Setenv("AUTH_MODE", "FIREBASE")
	cfg := Load()
	if cfg.StorageBackend != "firestore" || cfg.AuthMode != "firebase" {
		t.Fatalf("case-insensitive mode load failed: storage=%q auth=%q", cfg.StorageBackend, cfg.AuthMode)
	}
	t.Setenv("STORAGE_BACKEND", "unknown")
	t.Setenv("AUTH_MODE", "basic")
	cfg = Load()
	if cfg.StorageBackend != "sqlite" || cfg.AuthMode != "none" {
		t.Fatalf("unknown mode fallback failed: storage=%q auth=%q", cfg.StorageBackend, cfg.AuthMode)
	}
}

func TestConfigPortURLSecretAndOverridesEdgesR123(t *testing.T) {
	// normalizePort boundaries including leading zeros, overflow, and non-ASCII digits.
	portCases := []struct {
		in   string
		want string
	}{
		{"1", "1"},
		{"65535", "65535"},
		{"00001", "1"},
		{"065535", "65535"},
		{"0", DefaultPort},
		{"65536", DefaultPort},
		{"-1", DefaultPort},
		{"+8080", DefaultPort},
		{"99999999999999999999999", DefaultPort},
		{"８０８０", DefaultPort},
		{"\t8080", DefaultPort},
		{"8080\x00", DefaultPort},
		{"\u00a08080", DefaultPort},
	}
	for _, tc := range portCases {
		if got := normalizePort(tc.in); got != tc.want {
			t.Fatalf("normalizePort(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// normalizePublicBaseURL canonicalization and rejection boundaries.
	urlCases := []struct {
		in   string
		want string
	}{
		{"https://example.com:443/sub///", "https://example.com:443/sub"},
		{"https://example.com:00443/sub/", "https://example.com:443/sub"},
		{"HTTPS://example.com/sub", "HTTPS://example.com/sub"},
		{"https://example.com.", "https://example.com."},
		{"https:///path", ""},
		{"https://[bad", ""},
		{"https://example.com:00000", ""},
		{"https://example.com?", ""},
		{"https://example.com#", ""},
		{"https://user@example.com", ""},
		{"https://example.com/a b", ""},
		{"https://example.com\\a", ""},
		{"https://example.com\x07", ""},
		{"https://example.com/" + string([]byte{0xff}), ""},
	}
	for _, tc := range urlCases {
		if got := normalizePublicBaseURL(tc.in); got != tc.want {
			t.Fatalf("normalizePublicBaseURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// Secret vs non-secret env var whitespace/control handling.
	clearConfigEnv(t)
	t.Setenv("SESSION_SECRET", "\t dummy-sess-r123-0123456789 \r\n")
	t.Setenv("KEY_ENCRYPTION_SECRET", "dummy\nvault-r123")
	t.Setenv("GEMINI_API_KEY", "\u2003dummy-api-r123")
	t.Setenv("FIREBASE_API_KEY", "dummy-fb-r123\n")
	t.Setenv("ALLOWED_ORIGINS", "https://ok.example.com, \thttps://tab.example.com, https://bad\x07.example.com, https://sp ace.example.com, https://two.example.com")
	t.Setenv("STARTER_QUICK_SCAN_LIMIT", "10")
	cfg := Load()
	if cfg.SessionSecret != "dummy-sess-r123-0123456789" {
		t.Fatalf("SessionSecret = %q", cfg.SessionSecret)
	}
	if cfg.KeyEncryptionSecret != "" || cfg.GeminiAPIKey != "" || cfg.FirebaseAPIKey != "" {
		t.Fatalf("expected invalid secrets cleared: vault=%q gemini=%q fb=%q", cfg.KeyEncryptionSecret, cfg.GeminiAPIKey, cfg.FirebaseAPIKey)
	}
	wantOrigins := []string{"https://ok.example.com", "https://two.example.com"}
	if !slices.Equal(cfg.AllowedOrigins, wantOrigins) {
		t.Fatalf("AllowedOrigins = %#v, want %#v", cfg.AllowedOrigins, wantOrigins)
	}

	// parseUserQuotaOverrides clamping, duplicate last-wins, explicit lower quick limit, and control rejection.
	ov := parseUserQuotaOverrides("a@example.com:1:2:3; a@example.com:2:4:5\tb@example.com:3:1 c@example.com:1000:1,d@example.com:1:2\ne@example.com:3:4", -9)
	if len(ov) != 3 {
		t.Fatalf("expected 3 overrides, got %d: %#v", len(ov), ov)
	}
	if ov["a@example.com"] != (UserQuotaOverride{Scans: 2, Voice: 4, QuickScans: 5}) {
		t.Fatalf("duplicate last-wins mismatch: %+v", ov["a@example.com"])
	}
	if ov["b@example.com"] != (UserQuotaOverride{Scans: 3, Voice: 1, QuickScans: 15}) {
		t.Fatalf("b override mismatch: %+v", ov["b@example.com"])
	}
	if ov["c@example.com"] != (UserQuotaOverride{Scans: 1000, Voice: 1, QuickScans: 5000}) {
		t.Fatalf("c override mismatch: %+v", ov["c@example.com"])
	}
	if got := parseUserQuotaOverrides("x@example.com:2:3", 9999); got["x@example.com"].QuickScans != 5000 {
		t.Fatalf("defaultQuickScans > 5000 not clamped: %+v", got["x@example.com"])
	}
	if got := parseUserQuotaOverrides("x@example.com:2:3:1", 25); got["x@example.com"].QuickScans != 1 {
		t.Fatalf("explicit lower QuickScans should be preserved: %+v", got["x@example.com"])
	}

	// Exact min/max boundary preservation for Effective* methods.
	minCfg := Config{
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
	if minCfg.MaxUploadBytes() != 1024*1024 ||
		minCfg.EffectiveScanMaxDim(ScanModeSingleShelf) != 512 ||
		minCfg.EffectiveScanMaxDim(ScanModeFullShelf) != 512 ||
		minCfg.EffectiveScanMaxDimQuickIdentify() != 512 ||
		minCfg.EffectiveScanMaxDimCover() != 512 ||
		minCfg.EffectiveScanPollIntervalMs() != 500 ||
		minCfg.EffectiveScanStreamKeepaliveSec() != 2 ||
		minCfg.EffectiveVisionTileTimeoutSec() != 10 ||
		minCfg.EffectiveVisionTileRetryBaseMs() != 100 ||
		minCfg.EffectiveVisionTileWorkers() != 1 ||
		minCfg.EffectiveVisionBooksPerTile() != 8 ||
		minCfg.EffectiveVisionMaxTiles() != 1 ||
		minCfg.EffectiveVisionTriageTimeoutSec() != 3 ||
		minCfg.EffectiveVisionSingleTriageTimeoutSec() != 3 ||
		minCfg.EffectiveHTTPWriteTimeoutSec() != 30 {
		t.Fatal("Effective* methods failed to preserve exact minimum bounds")
	}

	maxCfg := Config{
		MaxUploadMB:                  100,
		ScanMaxDimSingleShelf:        10000,
		ScanMaxDimFullShelf:          10000,
		ScanMaxDimQuickIdentify:      10000,
		ScanMaxDimCover:              10000,
		ScanPollIntervalMs:           30000,
		ScanStreamKeepaliveSec:       60,
		VisionTileTimeoutSec:         300,
		VisionTileRetryBaseMs:        10000,
		VisionTileWorkers:            12,
		VisionBooksPerTile:           60,
		VisionMaxTiles:               24,
		VisionTriageTimeoutSec:       60,
		VisionSingleTriageTimeoutSec: 60,
		HTTPWriteTimeoutSec:          1800,
	}
	if maxCfg.MaxUploadBytes() != 100*1024*1024 ||
		maxCfg.EffectiveScanMaxDim(ScanModeSingleShelf) != 10000 ||
		maxCfg.EffectiveScanMaxDim(ScanModeFullShelf) != 10000 ||
		maxCfg.EffectiveScanMaxDimQuickIdentify() != 10000 ||
		maxCfg.EffectiveScanMaxDimCover() != 10000 ||
		maxCfg.EffectiveScanPollIntervalMs() != 30000 ||
		maxCfg.EffectiveScanStreamKeepaliveSec() != 60 ||
		maxCfg.EffectiveVisionTileTimeoutSec() != 300 ||
		maxCfg.EffectiveVisionTileRetryBaseMs() != 10000 ||
		maxCfg.EffectiveVisionTileWorkers() != 12 ||
		maxCfg.EffectiveVisionBooksPerTile() != 60 ||
		maxCfg.EffectiveVisionMaxTiles() != 24 ||
		maxCfg.EffectiveVisionTriageTimeoutSec() != 60 ||
		maxCfg.EffectiveVisionSingleTriageTimeoutSec() != 60 ||
		maxCfg.EffectiveHTTPWriteTimeoutSec() != 1800 {
		t.Fatal("Effective* methods failed to preserve exact maximum bounds")
	}
}

func TestConfigR123ConcurrentRace(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("PORT", "08080")
	t.Setenv("GEMINI_SERVER_BACKEND", "   ")
	t.Setenv("AI_BACKEND", "vertexai")
	t.Setenv("PUBLIC_BASE_URL", "https://example.com:00443/app///")
	t.Setenv("UNLIMITED_EMAILS", "one@example.com, two@example.com")
	t.Setenv("USER_QUOTA_OVERRIDES", "u@example.com:4:2:12")

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				cfg := Load()
				if cfg.Port != "8080" || cfg.AIBackend != "vertex" || cfg.PublicBaseURL != "https://example.com:443/app" {
					t.Errorf("unexpected cfg: port=%q backend=%q url=%q", cfg.Port, cfg.AIBackend, cfg.PublicBaseURL)
				}
				_ = normalizePort("00080")
				_ = normalizePublicBaseURL("https://[::1]:00443/")
				_ = parseUserQuotaOverrides("r@example.com:1:2:3", 10)
				_ = isValidEmailAddr("reader@example.com")
				_ = cfg.EffectiveScanMaxDim(ScanModeSingleShelf)
				_ = cfg.EffectiveVisionResolution(ScanModeFullShelf)
				_ = NormalizeVisionModel(strings.ToUpper(ModelGemini4Helium))
				_ = NormalizeSummaryModel(ModelGemini35FlashLite)
				_ = NormalizeLiveModel(ModelGeminiLive1)
				_ = NormalizeThinkingLevel("medium")
			}
		}()
	}
	wg.Wait()
}

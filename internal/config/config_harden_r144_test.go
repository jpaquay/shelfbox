package config

import (
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestConfigR144_VertexAndAIBackendFallbackPrecedence(t *testing.T) {
	t.Run("vertex_project_chain", func(t *testing.T) {
		t.Setenv("VERTEX_PROJECT_ID", "proj\x07bad")
		t.Setenv("VERTEX_AI_PROJECT", "proj\u00a0")
		t.Setenv("GOOGLE_CLOUD_PROJECT", "   ")
		t.Setenv("FIRESTORE_PROJECT_ID", "proj-firestore")
		if cfg := Load(); cfg.VertexProjectID != "proj-firestore" {
			t.Fatalf("VertexProjectID = %q, want proj-firestore", cfg.VertexProjectID)
		}

		t.Setenv("GOOGLE_CLOUD_PROJECT", "proj-gcloud")
		if cfg := Load(); cfg.VertexProjectID != "proj-gcloud" {
			t.Fatalf("VertexProjectID = %q, want proj-gcloud", cfg.VertexProjectID)
		}

		t.Setenv("VERTEX_AI_PROJECT", "proj-vertex-ai")
		if cfg := Load(); cfg.VertexProjectID != "proj-vertex-ai" {
			t.Fatalf("VertexProjectID = %q, want proj-vertex-ai", cfg.VertexProjectID)
		}

		t.Setenv("VERTEX_PROJECT_ID", "  proj-vertex  ")
		if cfg := Load(); cfg.VertexProjectID != "proj-vertex" {
			t.Fatalf("VertexProjectID = %q, want proj-vertex", cfg.VertexProjectID)
		}
	})

	t.Run("vertex_location_chain", func(t *testing.T) {
		t.Setenv("VERTEX_LOCATION", "loc\nbad")
		t.Setenv("VERTEX_AI_LOCATION", "\u00a0loc")
		t.Setenv("GOOGLE_CLOUD_LOCATION", "")
		t.Setenv("GOOGLE_CLOUD_REGION", "   ")
		if cfg := Load(); cfg.VertexLocation != DefaultVertexLocation {
			t.Fatalf("VertexLocation = %q, want %q", cfg.VertexLocation, DefaultVertexLocation)
		}

		t.Setenv("GOOGLE_CLOUD_REGION", "europe-west1")
		if cfg := Load(); cfg.VertexLocation != "europe-west1" {
			t.Fatalf("VertexLocation = %q, want europe-west1", cfg.VertexLocation)
		}

		t.Setenv("GOOGLE_CLOUD_LOCATION", "us-east4")
		if cfg := Load(); cfg.VertexLocation != "us-east4" {
			t.Fatalf("VertexLocation = %q, want us-east4", cfg.VertexLocation)
		}

		t.Setenv("VERTEX_AI_LOCATION", "asia-east1")
		if cfg := Load(); cfg.VertexLocation != "asia-east1" {
			t.Fatalf("VertexLocation = %q, want asia-east1", cfg.VertexLocation)
		}

		t.Setenv("VERTEX_LOCATION", "us-west1")
		if cfg := Load(); cfg.VertexLocation != "us-west1" {
			t.Fatalf("VertexLocation = %q, want us-west1", cfg.VertexLocation)
		}
	})

	t.Run("ai_backend_and_bool_truth_table", func(t *testing.T) {
		for _, tc := range []struct {
			geminiBackend string
			aiBackend     string
			useVertex     string
			want          string
		}{
			{"", "", "true", "vertex"},
			{"   ", "", "1", "vertex"},
			{"vertex\r", "api_key", "true", "aistudio"},
			{"auto", "", "true", "auto"},
			{"unknown", "", "true", "auto"},
			{"", "VertexAI", "false", "vertex"},
			{"", "GEMINI", "true", "aistudio"},
			{"", "", "yes", "vertex"},
			{"", "", "on", "vertex"},
			{"", "", "off", "auto"},
			{"", "", "true\t", "auto"},
			{"", "", "maybe", "auto"},
		} {
			t.Setenv("GEMINI_SERVER_BACKEND", tc.geminiBackend)
			t.Setenv("AI_BACKEND", tc.aiBackend)
			t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", tc.useVertex)
			if got := Load().AIBackend; got != tc.want {
				t.Fatalf("AIBackend(gemini=%q ai=%q useV=%q) = %q, want %q", tc.geminiBackend, tc.aiBackend, tc.useVertex, got, tc.want)
			}
		}

		for _, tc := range []struct {
			raw      string
			fallback bool
			want     bool
		}{
			{" true ", false, true},
			{"1", false, true},
			{"YES", false, true},
			{"On", false, true},
			{"FALSE", true, false},
			{"0", true, false},
			{"No", true, false},
			{"oFf", true, false},
			{"", true, true},
			{"invalid", false, false},
			{"true\x07", false, false},
			{"false\n", true, true},
		} {
			t.Setenv("TEST_BOOL_R144", tc.raw)
			if got := getEnvBool("TEST_BOOL_R144", tc.fallback); got != tc.want {
				t.Fatalf("getEnvBool(%q, %v) = %v, want %v", tc.raw, tc.fallback, got, tc.want)
			}
		}
	})
}

func TestConfigR144_EffectiveMethodBoundaryMatrix(t *testing.T) {
	t.Parallel()

	// Exact min-1, min, max, max+1 boundaries for every Effective* helper.
	assertBound := func(name string, got, want int) {
		t.Helper()
		if got != want {
			t.Fatalf("%s = %d, want %d", name, got, want)
		}
	}

	assertBound("MaxUploadMB(0)", int((Config{MaxUploadMB: 0}).MaxUploadBytes()/(1024*1024)), DefaultMaxUploadMB)
	assertBound("MaxUploadMB(1)", int((Config{MaxUploadMB: 1}).MaxUploadBytes()/(1024*1024)), 1)
	assertBound("MaxUploadMB(100)", int((Config{MaxUploadMB: 100}).MaxUploadBytes()/(1024*1024)), 100)
	assertBound("MaxUploadMB(101)", int((Config{MaxUploadMB: 101}).MaxUploadBytes()/(1024*1024)), DefaultMaxUploadMB)

	assertBound("SingleDim(511)", (Config{ScanMaxDimSingleShelf: 511}).EffectiveScanMaxDim("invalid"), DefaultScanMaxDimSingleShelf)
	assertBound("SingleDim(512)", (Config{ScanMaxDimSingleShelf: 512}).EffectiveScanMaxDim(ScanModeSingleShelf), 512)
	assertBound("SingleDim(10000)", (Config{ScanMaxDimSingleShelf: 10000}).EffectiveScanMaxDim(ScanModeSingleShelf), 10000)
	assertBound("SingleDim(10001)", (Config{ScanMaxDimSingleShelf: 10001}).EffectiveScanMaxDim(ScanModeSingleShelf), DefaultScanMaxDimSingleShelf)

	assertBound("FullDim(511)", (Config{ScanMaxDimFullShelf: 511}).EffectiveScanMaxDim(ScanModeFullShelf), DefaultScanMaxDimFullShelf)
	assertBound("FullDim(512)", (Config{ScanMaxDimFullShelf: 512}).EffectiveScanMaxDim(" FULL_SHELF "), 512)
	assertBound("FullDim(10000)", (Config{ScanMaxDimFullShelf: 10000}).EffectiveScanMaxDim(ScanModeFullShelf), 10000)
	assertBound("FullDim(10001)", (Config{ScanMaxDimFullShelf: 10001}).EffectiveScanMaxDim(ScanModeFullShelf), DefaultScanMaxDimFullShelf)

	assertBound("QuickDim(511)", (Config{ScanMaxDimQuickIdentify: 511}).EffectiveScanMaxDimQuickIdentify(), DefaultScanMaxDimQuickIdentify)
	assertBound("QuickDim(512)", (Config{ScanMaxDimQuickIdentify: 512}).EffectiveScanMaxDimQuickIdentify(), 512)
	assertBound("QuickDim(10001)", (Config{ScanMaxDimQuickIdentify: 10001}).EffectiveScanMaxDimQuickIdentify(), DefaultScanMaxDimQuickIdentify)

	assertBound("CoverDim(511)", (Config{ScanMaxDimCover: 511}).EffectiveScanMaxDimCover(), DefaultScanMaxDimCover)
	assertBound("CoverDim(10000)", (Config{ScanMaxDimCover: 10000}).EffectiveScanMaxDimCover(), 10000)

	assertBound("Poll(499)", (Config{ScanPollIntervalMs: 499}).EffectiveScanPollIntervalMs(), DefaultScanPollIntervalMs)
	assertBound("Poll(500)", (Config{ScanPollIntervalMs: 500}).EffectiveScanPollIntervalMs(), 500)
	assertBound("Poll(30000)", (Config{ScanPollIntervalMs: 30000}).EffectiveScanPollIntervalMs(), 30000)
	assertBound("Poll(30001)", (Config{ScanPollIntervalMs: 30001}).EffectiveScanPollIntervalMs(), DefaultScanPollIntervalMs)

	assertBound("Keepalive(1)", (Config{ScanStreamKeepaliveSec: 1}).EffectiveScanStreamKeepaliveSec(), DefaultScanStreamKeepaliveSec)
	assertBound("Keepalive(2)", (Config{ScanStreamKeepaliveSec: 2}).EffectiveScanStreamKeepaliveSec(), 2)
	assertBound("Keepalive(60)", (Config{ScanStreamKeepaliveSec: 60}).EffectiveScanStreamKeepaliveSec(), 60)
	assertBound("Keepalive(61)", (Config{ScanStreamKeepaliveSec: 61}).EffectiveScanStreamKeepaliveSec(), DefaultScanStreamKeepaliveSec)

	assertBound("TileTimeout(9)", (Config{VisionTileTimeoutSec: 9}).EffectiveVisionTileTimeoutSec(), DefaultVisionTileTimeoutSec)
	assertBound("TileTimeout(10)", (Config{VisionTileTimeoutSec: 10}).EffectiveVisionTileTimeoutSec(), 10)
	assertBound("TileTimeout(300)", (Config{VisionTileTimeoutSec: 300}).EffectiveVisionTileTimeoutSec(), 300)
	assertBound("TileTimeout(301)", (Config{VisionTileTimeoutSec: 301}).EffectiveVisionTileTimeoutSec(), DefaultVisionTileTimeoutSec)

	assertBound("RetryBase(99)", (Config{VisionTileRetryBaseMs: 99}).EffectiveVisionTileRetryBaseMs(), DefaultVisionTileRetryBaseMs)
	assertBound("RetryBase(100)", (Config{VisionTileRetryBaseMs: 100}).EffectiveVisionTileRetryBaseMs(), 100)
	assertBound("RetryBase(10000)", (Config{VisionTileRetryBaseMs: 10000}).EffectiveVisionTileRetryBaseMs(), 10000)
	assertBound("RetryBase(10001)", (Config{VisionTileRetryBaseMs: 10001}).EffectiveVisionTileRetryBaseMs(), DefaultVisionTileRetryBaseMs)

	assertBound("Workers(0)", (Config{VisionTileWorkers: 0}).EffectiveVisionTileWorkers(), DefaultVisionTileWorkers)
	assertBound("Workers(1)", (Config{VisionTileWorkers: 1}).EffectiveVisionTileWorkers(), 1)
	assertBound("Workers(12)", (Config{VisionTileWorkers: 12}).EffectiveVisionTileWorkers(), 12)
	assertBound("Workers(13)", (Config{VisionTileWorkers: 13}).EffectiveVisionTileWorkers(), DefaultVisionTileWorkers)

	assertBound("BooksPerTile(7)", (Config{VisionBooksPerTile: 7}).EffectiveVisionBooksPerTile(), DefaultVisionBooksPerTile)
	assertBound("BooksPerTile(8)", (Config{VisionBooksPerTile: 8}).EffectiveVisionBooksPerTile(), 8)
	assertBound("BooksPerTile(60)", (Config{VisionBooksPerTile: 60}).EffectiveVisionBooksPerTile(), 60)
	assertBound("BooksPerTile(61)", (Config{VisionBooksPerTile: 61}).EffectiveVisionBooksPerTile(), DefaultVisionBooksPerTile)

	assertBound("MaxTiles(0)", (Config{VisionMaxTiles: 0}).EffectiveVisionMaxTiles(), DefaultVisionMaxTiles)
	assertBound("MaxTiles(1)", (Config{VisionMaxTiles: 1}).EffectiveVisionMaxTiles(), 1)
	assertBound("MaxTiles(24)", (Config{VisionMaxTiles: 24}).EffectiveVisionMaxTiles(), 24)
	assertBound("MaxTiles(25)", (Config{VisionMaxTiles: 25}).EffectiveVisionMaxTiles(), DefaultVisionMaxTiles)

	assertBound("Triage(2)", (Config{VisionTriageTimeoutSec: 2}).EffectiveVisionTriageTimeoutSec(), DefaultVisionTriageTimeoutSec)
	assertBound("Triage(3)", (Config{VisionTriageTimeoutSec: 3}).EffectiveVisionTriageTimeoutSec(), 3)
	assertBound("Triage(60)", (Config{VisionTriageTimeoutSec: 60}).EffectiveVisionTriageTimeoutSec(), 60)
	assertBound("Triage(61)", (Config{VisionTriageTimeoutSec: 61}).EffectiveVisionTriageTimeoutSec(), DefaultVisionTriageTimeoutSec)

	assertBound("SingleTriage(2)", (Config{VisionSingleTriageTimeoutSec: 2}).EffectiveVisionSingleTriageTimeoutSec(), DefaultVisionSingleTriageTimeoutSec)
	assertBound("SingleTriage(3)", (Config{VisionSingleTriageTimeoutSec: 3}).EffectiveVisionSingleTriageTimeoutSec(), 3)
	assertBound("SingleTriage(60)", (Config{VisionSingleTriageTimeoutSec: 60}).EffectiveVisionSingleTriageTimeoutSec(), 60)
	assertBound("SingleTriage(61)", (Config{VisionSingleTriageTimeoutSec: 61}).EffectiveVisionSingleTriageTimeoutSec(), DefaultVisionSingleTriageTimeoutSec)

	assertBound("WriteTimeout(29)", (Config{HTTPWriteTimeoutSec: 29}).EffectiveHTTPWriteTimeoutSec(), DefaultHTTPWriteTimeoutSec)
	assertBound("WriteTimeout(30)", (Config{HTTPWriteTimeoutSec: 30}).EffectiveHTTPWriteTimeoutSec(), 30)
	assertBound("WriteTimeout(1800)", (Config{HTTPWriteTimeoutSec: 1800}).EffectiveHTTPWriteTimeoutSec(), 1800)
	assertBound("WriteTimeout(1801)", (Config{HTTPWriteTimeoutSec: 1801}).EffectiveHTTPWriteTimeoutSec(), DefaultHTTPWriteTimeoutSec)

	// Model, scan mode, thinking level, and media resolution validators.
	if NormalizeMediaResolution("bogus", " LOW ") != MediaResolutionLow {
		t.Fatal("NormalizeMediaResolution fallback failed")
	}
	if NormalizeMediaResolution("bogus", "also-bogus") != MediaResolutionHigh {
		t.Fatal("NormalizeMediaResolution ultimate default failed")
	}
	if !IsValidScanMode(" SINGLE_SHELF ") || IsValidScanMode("panorama") {
		t.Fatal("IsValidScanMode mismatch")
	}
	if NormalizeVisionModel(" "+ModelGemini4Neon+" ") != ModelGemini4Neon || NormalizeVisionModel("unknown") != DefaultVisionModel {
		t.Fatal("NormalizeVisionModel mismatch")
	}
	if NormalizeSummaryModel(" "+ModelGemini38Flash+" ") != ModelGemini38Flash || NormalizeSummaryModel("unknown") != DefaultSummaryModel {
		t.Fatal("NormalizeSummaryModel mismatch")
	}
	if NormalizeLiveModel(" "+ModelGeminiLive1+" ") != ModelGeminiLive1 || NormalizeLiveModel("unknown") != DefaultLiveModel {
		t.Fatal("NormalizeLiveModel mismatch")
	}
	if NormalizeThinkingLevel(" MEDIUM ") != "medium" || NormalizeThinkingLevel("extreme") != DefaultGeminiSummaryThinkingLevel {
		t.Fatal("NormalizeThinkingLevel mismatch")
	}
}

func TestConfigR144_QuotaOverridesURLAndDerivedPaths(t *testing.T) {
	t.Run("quota_override_clamping_and_duplicates", func(t *testing.T) {
		raw := "\tUser@Example.test:1:2:3;\tuser@example.test:10:20:30, user@example.test:bad:20:30, Empty4@Example.test:1:2:, Scale@Example.test:1200:5, Low@Example.test:0:0\t"
		got := parseUserQuotaOverrides(raw, -5)
		if len(got) != 3 {
			t.Fatalf("got %d entries: %+v", len(got), got)
		}
		if u := got["user@example.test"]; u.Scans != 10 || u.Voice != 20 || u.QuickScans != 30 {
			t.Fatalf("duplicate override mismatch: %+v", u)
		}
		if s := got["scale@example.test"]; s.Scans != 1200 || s.Voice != 5 || s.QuickScans != 5000 {
			t.Fatalf("scaled quick clamp mismatch: %+v", s)
		}
		if l := got["low@example.test"]; l.Scans != 0 || l.Voice != 0 || l.QuickScans != 0 {
			t.Fatalf("negative defaultQuickScans clamp mismatch: %+v", l)
		}

		hi := parseUserQuotaOverrides("zero@example.test:0:0", 99999)
		if hi["zero@example.test"].QuickScans != 5000 {
			t.Fatalf("high defaultQuickScans clamp mismatch: %+v", hi["zero@example.test"])
		}
	})

	t.Run("public_base_url_edges", func(t *testing.T) {
		for _, tc := range []struct {
			raw  string
			want string
		}{
			{"https://[::1]:00443/app///", "https://[::1]:443/app"},
			{"https://example.test:00000080/", "https://example.test:80"},
			{"https://example.test:99999999999999999999/", ""},
			{"https://[::1]:", ""},
			{"//example.test", ""},
			{"https:///path", ""},
			{"HTTPS://example.test/api/", "HTTPS://example.test/api"},
			{"https://example.test/a%2Fb/", "https://example.test/a%2Fb"},
			{"\thttps://example.test\t", ""},
			{"https://example.test/\u00a0", ""},
		} {
			if got := normalizePublicBaseURL(tc.raw); got != tc.want {
				t.Fatalf("normalizePublicBaseURL(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		}
	})

	t.Run("derived_paths_env_int_and_lists", func(t *testing.T) {
		t.Setenv("DATA_DIR", "/tmp/shelfbox-r144")
		t.Setenv("ALLOWED_ORIGINS", "https://one.example.test, , , \u00a0https://two.example.test, \thttps://three.example.test, https://four.example.test")
		t.Setenv("UNLIMITED_EMAILS", "\tOne@Example.test, , Two@Example.test; three@example.test  four\u00a0@example.test")
		t.Setenv("SCAN_MAX_DIM_SINGLE_SHELF", "002048")
		t.Setenv("STARTER_SCAN_LIMIT", "-0")
		t.Setenv("STARTER_VOICE_LIMIT", "+0")
		t.Setenv("SERVER_DAILY_SCAN_CAP", "1e2")
		t.Setenv("SERVER_DAILY_VOICE_CAP", "42.0")

		cfg := Load()
		if cfg.CoversDir != filepath.Join("/tmp/shelfbox-r144", "covers") ||
			cfg.ScansDir != filepath.Join("/tmp/shelfbox-r144", "scans") ||
			cfg.DBPath != filepath.Join("/tmp/shelfbox-r144", "shelfbox.db") {
			t.Fatalf("derived paths mismatch: covers=%q scans=%q db=%q", cfg.CoversDir, cfg.ScansDir, cfg.DBPath)
		}
		if !slices.Equal(cfg.AllowedOrigins, []string{"https://one.example.test", "https://four.example.test"}) {
			t.Fatalf("AllowedOrigins = %v", cfg.AllowedOrigins)
		}
		if !slices.Equal(cfg.UnlimitedEmails, []string{"one@example.test", "two@example.test", "three@example.test"}) {
			t.Fatalf("UnlimitedEmails = %v", cfg.UnlimitedEmails)
		}
		if cfg.ScanMaxDimSingleShelf != 2048 || cfg.StarterScanLimit != 5 || cfg.StarterVoiceLimit != 5 ||
			cfg.ServerDailyScanCap != 25 || cfg.ServerDailyVoiceCap != 25 {
			t.Fatalf("env int parsing mismatch: %+v", cfg)
		}
	})
}

func TestConfigR144_ConcurrentValidatorsAndLoadRace(t *testing.T) {
	t.Parallel()
	cfg := Config{
		MaxUploadMB:                  10,
		DefaultScanMode:              ScanModeFullShelf,
		ScanMaxDimSingleShelf:        1024,
		ScanMaxDimFullShelf:          4096,
		ScanMaxDimQuickIdentify:      1200,
		ScanMaxDimCover:              900,
		ScanPollIntervalMs:           1500,
		ScanStreamKeepaliveSec:       15,
		VisionSingleShelfResolution:  MediaResolutionMedium,
		VisionFullShelfResolution:    MediaResolutionHigh,
		VisionTileTimeoutSec:         45,
		VisionTileRetryBaseMs:        300,
		VisionTileWorkers:            6,
		VisionBooksPerTile:           25,
		VisionMaxTiles:               12,
		VisionTriageTimeoutSec:       10,
		VisionSingleTriageTimeoutSec: 5,
		HTTPWriteTimeoutSec:          120,
	}

	var wg sync.WaitGroup
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 60 {
				if cfg.MaxUploadBytes() != 10*1024*1024 {
					t.Error("unexpected MaxUploadBytes")
					return
				}
				if normalizeAIBackend("vertexai") != "vertex" {
					t.Error("unexpected normalizeAIBackend")
					return
				}
				_ = normalizePublicBaseURL("https://[::1]:00443/app///")
				_ = normalizePort("00080")
				_ = parseUserQuotaOverrides("reader@example.test:2:3:4", 10)
				_ = IsAllowedVisionModel(ModelGemini4Helium)
				_ = IsAllowedSummaryModel(ModelGemini35FlashLite)
				_ = IsAllowedLiveModel(ModelGeminiLive1)
				_ = IsValidScanMode(ScanModeSingleShelf)
				_ = cfg.EffectiveScanMaxDim(ScanModeFullShelf)
				_ = cfg.EffectiveScanMaxDimQuickIdentify()
				_ = cfg.EffectiveScanMaxDimCover()
				_ = cfg.EffectiveScanPollIntervalMs()
				_ = cfg.EffectiveScanStreamKeepaliveSec()
				_ = cfg.EffectiveVisionResolution(ScanModeSingleShelf)
				_ = cfg.EffectiveVisionTileTimeoutSec()
				_ = cfg.EffectiveVisionTileRetryBaseMs()
				_ = cfg.EffectiveVisionTileWorkers()
				_ = cfg.EffectiveVisionBooksPerTile()
				_ = cfg.EffectiveVisionMaxTiles()
				_ = cfg.EffectiveVisionTriageTimeoutSec()
				_ = cfg.EffectiveVisionSingleTriageTimeoutSec()
				_ = cfg.EffectiveHTTPWriteTimeoutSec()
				_ = strings.Join([]string{cfg.EffectiveDefaultScanMode()}, "")
			}
		}()
	}
	wg.Wait()
}

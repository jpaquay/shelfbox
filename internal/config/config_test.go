package config

import (
	"path/filepath"
	"slices"
	"testing"
)

func clearConfigEnv(t *testing.T) {
	t.Helper()
	keys := []string{
		"PORT", "HOST", "DATA_DIR", "MAX_UPLOAD_MB",
		"STORAGE_BACKEND", "FIRESTORE_PROJECT_ID", "FIRESTORE_DATABASE_ID", "GOOGLE_CLOUD_PROJECT",
		"GCS_BUCKET", "AUTH_MODE", "FIREBASE_PROJECT_ID", "FIREBASE_API_KEY", "FIREBASE_AUTH_DOMAIN", "FIREBASE_APP_ID",
		"SESSION_SECRET", "KEY_ENCRYPTION_SECRET", "PUBLIC_BASE_URL", "ALLOWED_ORIGINS",
		"AI_BACKEND", "GEMINI_SERVER_BACKEND", "GOOGLE_GENAI_USE_VERTEXAI",
		"VERTEX_AI_PROJECT", "VERTEX_PROJECT_ID", "VERTEX_AI_LOCATION", "VERTEX_LOCATION",
		"GOOGLE_CLOUD_LOCATION", "GOOGLE_CLOUD_REGION",
		"GEMINI_API_KEY", "ALLOW_SERVER_GEMINI_KEY",
		"STARTER_SCAN_LIMIT", "STARTER_VOICE_LIMIT", "STARTER_QUICK_SCAN_LIMIT",
		"SERVER_DAILY_SCAN_CAP", "SERVER_DAILY_VOICE_CAP", "SERVER_DAILY_QUICK_SCAN_CAP",
		"SERVER_DAILY_ENRICH_CAP", "SERVER_DAILY_GROUNDING_CAP",
		"ENRICH_MISSING_BATCH_LIMIT",
		"ENABLE_GEMINI_SEARCH_GROUNDING", "GEMINI_SUMMARY_THINKING_LEVEL", "GEMINI_SUMMARY_MAX_OUTPUT_TOKENS",
		"UNLIMITED_EMAILS", "USER_QUOTA_OVERRIDES",
		"GEMINI_VISION_MODEL", "GEMINI_SUMMARY_MODEL", "GEMINI_LIVE_MODEL", "GEMINI_LIVE_VOICE",
		"SCAN_DEFAULT_MODE", "SCAN_MAX_DIM_SINGLE_SHELF", "SCAN_MAX_DIM_FULL_SHELF",
		"SCAN_MAX_DIM_QUICK_IDENTIFY", "SCAN_MAX_DIM_COVER", "SCAN_POLL_INTERVAL_MS",
		"SCAN_STREAM_KEEPALIVE_SEC", "VISION_SINGLE_SHELF_RESOLUTION", "VISION_FULL_SHELF_RESOLUTION",
		"VISION_TILE_TIMEOUT_SEC", "VISION_TILE_MAX_RETRIES", "VISION_TILE_RETRY_BASE_MS",
		"VISION_TILE_WORKERS", "VISION_BOOKS_PER_TILE", "VISION_MAX_TILES",
		"VISION_TRIAGE_TIMEOUT_SEC", "VISION_SINGLE_TRIAGE_TIMEOUT_SEC", "HTTP_WRITE_TIMEOUT_SEC",
	}
	for _, k := range keys {
		t.Setenv(k, "")
	}
}

func TestLoadDefaultsAndCostGuardrails(t *testing.T) {
	clearConfigEnv(t)

	cfg := Load()

	if cfg.Port != DefaultPort || cfg.Host != DefaultHost || cfg.DataDir != DefaultDataDir {
		t.Fatalf("unexpected base defaults: port=%q host=%q dataDir=%q", cfg.Port, cfg.Host, cfg.DataDir)
	}
	if cfg.CoversDir != filepath.Join(DefaultDataDir, "covers") ||
		cfg.ScansDir != filepath.Join(DefaultDataDir, "scans") ||
		cfg.DBPath != filepath.Join(DefaultDataDir, "shelfbox.db") {
		t.Fatalf("unexpected derived data paths: %+v", cfg)
	}
	if cfg.StorageBackend != "sqlite" || cfg.AuthMode != "none" || cfg.AIBackend != DefaultAIBackend {
		t.Fatalf("unexpected backend/auth defaults: storage=%q auth=%q ai=%q", cfg.StorageBackend, cfg.AuthMode, cfg.AIBackend)
	}
	if !cfg.AllowServerGeminiKey {
		t.Fatal("expected AllowServerGeminiKey=true by default")
	}
	if cfg.MaxUploadMB != DefaultMaxUploadMB || cfg.MaxUploadBytes() != int64(DefaultMaxUploadMB)*1024*1024 {
		t.Fatalf("unexpected upload limit: mb=%d bytes=%d", cfg.MaxUploadMB, cfg.MaxUploadBytes())
	}

	// Single source-of-truth model defaults
	if cfg.VisionModel != DefaultVisionModel || cfg.SummaryModel != DefaultSummaryModel || cfg.LiveModel != DefaultLiveModel || cfg.LiveVoice != DefaultLiveVoice {
		t.Fatalf("unexpected model defaults: vision=%q summary=%q live=%q voice=%q", cfg.VisionModel, cfg.SummaryModel, cfg.LiveModel, cfg.LiveVoice)
	}

	// Cost-guardrail defaults
	if cfg.EnableGeminiSearchGrounding != false {
		t.Fatalf("expected EnableGeminiSearchGrounding=false, got %v", cfg.EnableGeminiSearchGrounding)
	}
	if cfg.GeminiSummaryThinkingLevel != "minimal" {
		t.Fatalf("expected GeminiSummaryThinkingLevel=minimal, got %q", cfg.GeminiSummaryThinkingLevel)
	}
	if cfg.GeminiSummaryMaxOutputTokens != 256 {
		t.Fatalf("expected GeminiSummaryMaxOutputTokens=256, got %d", cfg.GeminiSummaryMaxOutputTokens)
	}
	if cfg.ServerDailyEnrichCap != 100 {
		t.Fatalf("expected ServerDailyEnrichCap=100, got %d", cfg.ServerDailyEnrichCap)
	}
	if cfg.ServerDailyGroundingCap != 50 {
		t.Fatalf("expected ServerDailyGroundingCap=50, got %d", cfg.ServerDailyGroundingCap)
	}
	if cfg.EnrichMissingBatchLimit != 200 {
		t.Fatalf("expected EnrichMissingBatchLimit=200, got %d", cfg.EnrichMissingBatchLimit)
	}
	if cfg.VertexLocation != DefaultVertexLocation {
		t.Fatalf("expected VertexLocation=%q, got %q", DefaultVertexLocation, cfg.VertexLocation)
	}
	if cfg.EffectiveDefaultScanMode() != ScanModeSingleShelf {
		t.Fatalf("expected default scan mode %q, got %q", ScanModeSingleShelf, cfg.EffectiveDefaultScanMode())
	}
	if cfg.EffectiveScanMaxDim(ScanModeSingleShelf) != DefaultScanMaxDimSingleShelf ||
		cfg.EffectiveScanMaxDim(ScanModeFullShelf) != DefaultScanMaxDimFullShelf ||
		cfg.EffectiveScanMaxDimQuickIdentify() != DefaultScanMaxDimQuickIdentify ||
		cfg.EffectiveScanMaxDimCover() != DefaultScanMaxDimCover ||
		cfg.EffectiveScanPollIntervalMs() != DefaultScanPollIntervalMs ||
		cfg.EffectiveScanStreamKeepaliveSec() != DefaultScanStreamKeepaliveSec {
		t.Fatalf("unexpected scan dimension/polling defaults: %+v", cfg)
	}
	if cfg.EffectiveVisionResolution(ScanModeSingleShelf) != DefaultVisionSingleShelfResolution ||
		cfg.EffectiveVisionResolution(ScanModeFullShelf) != DefaultVisionFullShelfResolution ||
		cfg.EffectiveVisionTileTimeoutSec() != DefaultVisionTileTimeoutSec ||
		cfg.VisionTileMaxRetries != DefaultVisionTileMaxRetries ||
		cfg.EffectiveVisionTileRetryBaseMs() != DefaultVisionTileRetryBaseMs ||
		cfg.EffectiveVisionTileWorkers() != DefaultVisionTileWorkers ||
		cfg.EffectiveVisionBooksPerTile() != DefaultVisionBooksPerTile ||
		cfg.EffectiveVisionMaxTiles() != DefaultVisionMaxTiles ||
		cfg.EffectiveVisionTriageTimeoutSec() != DefaultVisionTriageTimeoutSec ||
		cfg.EffectiveVisionSingleTriageTimeoutSec() != DefaultVisionSingleTriageTimeoutSec ||
		cfg.EffectiveHTTPWriteTimeoutSec() != DefaultHTTPWriteTimeoutSec {
		t.Fatalf("unexpected vision/timeout defaults: %+v", cfg)
	}
}

func TestLoadCustomEnvOverrides(t *testing.T) {
	clearConfigEnv(t)

	t.Setenv("PORT", "9090")
	t.Setenv("HOST", "127.0.0.1")
	t.Setenv("DATA_DIR", "/var/lib/shelfbox")
	t.Setenv("MAX_UPLOAD_MB", "45")
	t.Setenv("STORAGE_BACKEND", "Firestore")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "gcp-proj-1")
	t.Setenv("FIRESTORE_DATABASE_ID", "shelfbox-db")
	t.Setenv("GCS_BUCKET", "shelfbox-media")
	t.Setenv("AUTH_MODE", "Firebase")
	t.Setenv("PUBLIC_BASE_URL", "https://shelfbox.example.com/")
	t.Setenv("ALLOWED_ORIGINS", "https://a.example.com, https://b.example.com , ")
	t.Setenv("UNLIMITED_EMAILS", "Admin@Example.com; owner@example.com, tester@example.com")
	t.Setenv("ALLOW_SERVER_GEMINI_KEY", "false")
	t.Setenv("AI_BACKEND", "vertexai")
	t.Setenv("VERTEX_AI_PROJECT", "vertex-proj-9")
	t.Setenv("VERTEX_AI_LOCATION", "europe-west4")
	t.Setenv("ENABLE_GEMINI_SEARCH_GROUNDING", "true")
	t.Setenv("GEMINI_SUMMARY_THINKING_LEVEL", "LOW")
	t.Setenv("GEMINI_SUMMARY_MAX_OUTPUT_TOKENS", "512")
	t.Setenv("SERVER_DAILY_ENRICH_CAP", "250")
	t.Setenv("SERVER_DAILY_GROUNDING_CAP", "75")
	t.Setenv("ENRICH_MISSING_BATCH_LIMIT", "500")
	t.Setenv("GEMINI_VISION_MODEL", ModelGemini4Neon)
	t.Setenv("GEMINI_SUMMARY_MODEL", ModelGemini4Hydrogen)
	t.Setenv("GEMINI_LIVE_MODEL", ModelGeminiLive1)
	t.Setenv("GEMINI_LIVE_VOICE", "Aoede")
	t.Setenv("SCAN_DEFAULT_MODE", "FULL_SHELF")
	t.Setenv("SCAN_MAX_DIM_SINGLE_SHELF", "2200")
	t.Setenv("SCAN_MAX_DIM_FULL_SHELF", "3800")
	t.Setenv("SCAN_MAX_DIM_QUICK_IDENTIFY", "1800")
	t.Setenv("SCAN_MAX_DIM_COVER", "1024")
	t.Setenv("SCAN_POLL_INTERVAL_MS", "1500")
	t.Setenv("SCAN_STREAM_KEEPALIVE_SEC", "15")
	t.Setenv("VISION_SINGLE_SHELF_RESOLUTION", "medium")
	t.Setenv("VISION_FULL_SHELF_RESOLUTION", "high")
	t.Setenv("VISION_TILE_TIMEOUT_SEC", "90")
	t.Setenv("VISION_TILE_MAX_RETRIES", "3")
	t.Setenv("VISION_TILE_RETRY_BASE_MS", "800")
	t.Setenv("VISION_TILE_WORKERS", "6")
	t.Setenv("VISION_BOOKS_PER_TILE", "24")
	t.Setenv("VISION_MAX_TILES", "18")
	t.Setenv("VISION_TRIAGE_TIMEOUT_SEC", "20")
	t.Setenv("VISION_SINGLE_TRIAGE_TIMEOUT_SEC", "12")
	t.Setenv("HTTP_WRITE_TIMEOUT_SEC", "360")

	cfg := Load()

	if cfg.Port != "9090" || cfg.Host != "127.0.0.1" || cfg.MaxUploadMB != 45 {
		t.Fatalf("unexpected network/upload overrides: %+v", cfg)
	}
	if cfg.StorageBackend != "firestore" || cfg.AuthMode != "firebase" {
		t.Fatalf("expected firestore/firebase, got %q/%q", cfg.StorageBackend, cfg.AuthMode)
	}
	if cfg.FirestoreProjectID != "gcp-proj-1" || cfg.FirebaseProjectID != "gcp-proj-1" || cfg.FirestoreDatabaseID != "shelfbox-db" {
		t.Fatalf("unexpected project/db overrides: %+v", cfg)
	}
	if cfg.VertexProjectID != "vertex-proj-9" || cfg.VertexLocation != "europe-west4" || cfg.AIBackend != "vertex" {
		t.Fatalf("unexpected vertex overrides: proj=%q loc=%q backend=%q", cfg.VertexProjectID, cfg.VertexLocation, cfg.AIBackend)
	}
	if cfg.PublicBaseURL != "https://shelfbox.example.com" {
		t.Fatalf("expected trailing slash trimmed, got %q", cfg.PublicBaseURL)
	}
	if !slices.Equal(cfg.AllowedOrigins, []string{"https://a.example.com", "https://b.example.com"}) {
		t.Fatalf("unexpected AllowedOrigins: %#v", cfg.AllowedOrigins)
	}
	if !slices.Equal(cfg.UnlimitedEmails, []string{"admin@example.com", "owner@example.com", "tester@example.com"}) {
		t.Fatalf("unexpected UnlimitedEmails: %#v", cfg.UnlimitedEmails)
	}
	if cfg.AllowServerGeminiKey {
		t.Fatal("expected AllowServerGeminiKey=false")
	}
	if !cfg.EnableGeminiSearchGrounding || cfg.GeminiSummaryThinkingLevel != "low" || cfg.GeminiSummaryMaxOutputTokens != 512 {
		t.Fatalf("unexpected guardrail overrides: grounding=%v thinking=%q tokens=%d", cfg.EnableGeminiSearchGrounding, cfg.GeminiSummaryThinkingLevel, cfg.GeminiSummaryMaxOutputTokens)
	}
	if cfg.ServerDailyEnrichCap != 250 || cfg.ServerDailyGroundingCap != 75 || cfg.EnrichMissingBatchLimit != 500 {
		t.Fatalf("unexpected cap overrides: enrich=%d grounding=%d batch=%d", cfg.ServerDailyEnrichCap, cfg.ServerDailyGroundingCap, cfg.EnrichMissingBatchLimit)
	}
	if cfg.VisionModel != ModelGemini4Neon || cfg.SummaryModel != ModelGemini4Hydrogen || cfg.LiveModel != ModelGeminiLive1 || cfg.LiveVoice != "Aoede" {
		t.Fatalf("unexpected model overrides: vision=%q summary=%q live=%q voice=%q", cfg.VisionModel, cfg.SummaryModel, cfg.LiveModel, cfg.LiveVoice)
	}
	if cfg.DefaultScanMode != ScanModeFullShelf ||
		cfg.ScanMaxDimSingleShelf != 2200 ||
		cfg.ScanMaxDimFullShelf != 3800 ||
		cfg.ScanMaxDimQuickIdentify != 1800 ||
		cfg.ScanMaxDimCover != 1024 ||
		cfg.ScanPollIntervalMs != 1500 ||
		cfg.ScanStreamKeepaliveSec != 15 ||
		cfg.VisionSingleShelfResolution != MediaResolutionMedium ||
		cfg.VisionFullShelfResolution != MediaResolutionHigh ||
		cfg.VisionTileTimeoutSec != 90 ||
		cfg.VisionTileMaxRetries != 3 ||
		cfg.VisionTileRetryBaseMs != 800 ||
		cfg.VisionTileWorkers != 6 ||
		cfg.VisionBooksPerTile != 24 ||
		cfg.VisionMaxTiles != 18 ||
		cfg.VisionTriageTimeoutSec != 20 ||
		cfg.VisionSingleTriageTimeoutSec != 12 ||
		cfg.HTTPWriteTimeoutSec != 360 {
		t.Fatalf("unexpected scan/vision overrides: %+v", cfg)
	}
}

func TestLoadValidationAndFallbacks(t *testing.T) {
	clearConfigEnv(t)

	// Out-of-range integers and invalid enums must fall back cleanly to safe defaults.
	t.Setenv("MAX_UPLOAD_MB", "999")
	t.Setenv("STORAGE_BACKEND", "postgres")
	t.Setenv("AUTH_MODE", "oauth")
	t.Setenv("GEMINI_SUMMARY_MAX_OUTPUT_TOKENS", "5")
	t.Setenv("SERVER_DAILY_ENRICH_CAP", "-10")
	t.Setenv("ENRICH_MISSING_BATCH_LIMIT", "not-a-number")
	t.Setenv("GEMINI_SUMMARY_THINKING_LEVEL", "ultra-max")
	t.Setenv("GEMINI_VISION_MODEL", "unknown-vision-model")
	t.Setenv("GEMINI_SUMMARY_MODEL", "unknown-summary-model")
	t.Setenv("GEMINI_LIVE_MODEL", "unknown-live-model")
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "true")
	t.Setenv("GOOGLE_CLOUD_REGION", "asia-northeast1")
	t.Setenv("SCAN_DEFAULT_MODE", "invalid_mode")
	t.Setenv("VISION_SINGLE_SHELF_RESOLUTION", "super_hd")
	t.Setenv("VISION_TILE_TIMEOUT_SEC", "2")
	t.Setenv("SCAN_POLL_INTERVAL_MS", "50")

	cfg := Load()

	if cfg.MaxUploadMB != DefaultMaxUploadMB {
		t.Fatalf("expected fallback MaxUploadMB=%d, got %d", DefaultMaxUploadMB, cfg.MaxUploadMB)
	}
	if cfg.StorageBackend != "sqlite" || cfg.AuthMode != "none" {
		t.Fatalf("expected fallback sqlite/none, got %q/%q", cfg.StorageBackend, cfg.AuthMode)
	}
	if cfg.GeminiSummaryMaxOutputTokens != DefaultGeminiSummaryMaxOutputTokens {
		t.Fatalf("expected fallback max tokens=%d, got %d", DefaultGeminiSummaryMaxOutputTokens, cfg.GeminiSummaryMaxOutputTokens)
	}
	if cfg.ServerDailyEnrichCap != DefaultServerDailyEnrichCap {
		t.Fatalf("expected fallback enrich cap=%d, got %d", DefaultServerDailyEnrichCap, cfg.ServerDailyEnrichCap)
	}
	if cfg.EnrichMissingBatchLimit != DefaultEnrichMissingBatchLimit {
		t.Fatalf("expected fallback batch limit=%d, got %d", DefaultEnrichMissingBatchLimit, cfg.EnrichMissingBatchLimit)
	}
	if cfg.GeminiSummaryThinkingLevel != DefaultGeminiSummaryThinkingLevel {
		t.Fatalf("expected fallback thinking level=%q, got %q", DefaultGeminiSummaryThinkingLevel, cfg.GeminiSummaryThinkingLevel)
	}
	if cfg.VisionModel != DefaultVisionModel || cfg.SummaryModel != DefaultSummaryModel || cfg.LiveModel != DefaultLiveModel {
		t.Fatalf("expected fallback models, got vision=%q summary=%q live=%q", cfg.VisionModel, cfg.SummaryModel, cfg.LiveModel)
	}
	if cfg.AIBackend != "vertex" {
		t.Fatalf("expected GOOGLE_GENAI_USE_VERTEXAI=true to select vertex backend, got %q", cfg.AIBackend)
	}
	if cfg.VertexLocation != "asia-northeast1" {
		t.Fatalf("expected GOOGLE_CLOUD_REGION fallback, got %q", cfg.VertexLocation)
	}
	if cfg.DefaultScanMode != DefaultScanMode ||
		cfg.VisionSingleShelfResolution != DefaultVisionSingleShelfResolution ||
		cfg.VisionTileTimeoutSec != DefaultVisionTileTimeoutSec ||
		cfg.ScanPollIntervalMs != DefaultScanPollIntervalMs {
		t.Fatalf("expected scan/vision validation fallbacks, got %+v", cfg)
	}

	// Explicit AI_BACKEND=aistudio overrides GOOGLE_GENAI_USE_VERTEXAI=true.
	t.Setenv("AI_BACKEND", "aistudio")
	cfg2 := Load()
	if cfg2.AIBackend != "aistudio" {
		t.Fatalf("expected explicit AI_BACKEND=aistudio to win, got %q", cfg2.AIBackend)
	}
}

func TestModelAllowlistHelpers(t *testing.T) {
	if !IsAllowedVisionModel(ModelGemini4Helium) || !IsAllowedVisionModel(ModelGemini4Neon) || !IsAllowedVisionModel(ModelGemini4Hydrogen) {
		t.Fatal("expected core vision models to be allowed")
	}
	if IsAllowedVisionModel("gpt-4o") {
		t.Fatal("unexpected allowed vision model")
	}
	if !IsAllowedSummaryModel(ModelGemini35FlashLite) || IsAllowedSummaryModel("invalid") {
		t.Fatal("unexpected summary model allowlist behavior")
	}
	if !IsAllowedLiveModel(ModelGeminiLive1) || IsAllowedLiveModel("gemini-live-legacy") {
		t.Fatal("unexpected live model allowlist behavior")
	}
	if NormalizeThinkingLevel("HIGH") != "high" || NormalizeThinkingLevel("bogus") != DefaultGeminiSummaryThinkingLevel {
		t.Fatal("unexpected NormalizeThinkingLevel behavior")
	}
}

func TestProdVertexEnvAliasesAndPrecedence(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("AI_BACKEND", "aistudio")
	t.Setenv("VERTEX_AI_PROJECT", "legacy-proj")
	t.Setenv("VERTEX_AI_LOCATION", "us-central1")
	t.Setenv("GEMINI_SERVER_BACKEND", "vertex")
	t.Setenv("VERTEX_PROJECT_ID", "netdev-edge")
	t.Setenv("VERTEX_LOCATION", "global")

	cfg := Load()
	if cfg.AIBackend != "vertex" {
		t.Fatalf("expected GEMINI_SERVER_BACKEND=vertex to override AI_BACKEND, got %q", cfg.AIBackend)
	}
	if cfg.VertexProjectID != "netdev-edge" {
		t.Fatalf("expected VERTEX_PROJECT_ID=netdev-edge to override VERTEX_AI_PROJECT, got %q", cfg.VertexProjectID)
	}
	if cfg.VertexLocation != "global" {
		t.Fatalf("expected VERTEX_LOCATION=global to override VERTEX_AI_LOCATION, got %q", cfg.VertexLocation)
	}
}

func TestUserQuotaOverridesParsing(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("STARTER_QUICK_SCAN_LIMIT", "30")
	t.Setenv("SERVER_DAILY_QUICK_SCAN_CAP", "300")
	t.Setenv("USER_QUOTA_OVERRIDES", "Gift@Example.com:80:30:500; second@example.com:20:10, badtoken, nope:1:2, neg:-1:5, nonemail:10:10")

	cfg := Load()
	if cfg.StarterQuickScanLimit != 30 || cfg.ServerDailyQuickScanCap != 300 {
		t.Fatalf("unexpected quick scan defaults: limit=%d cap=%d", cfg.StarterQuickScanLimit, cfg.ServerDailyQuickScanCap)
	}
	if len(cfg.UserQuotaOverrides) != 2 {
		t.Fatalf("expected 2 valid overrides, got %d (%#v)", len(cfg.UserQuotaOverrides), cfg.UserQuotaOverrides)
	}
	ov1 := cfg.UserQuotaOverrides["gift@example.com"]
	if ov1.Scans != 80 || ov1.Voice != 30 || ov1.QuickScans != 500 {
		t.Fatalf("unexpected gift override: %+v", ov1)
	}
	ov2 := cfg.UserQuotaOverrides["second@example.com"]
	if ov2.Scans != 20 || ov2.Voice != 10 || ov2.QuickScans != 100 {
		t.Fatalf("expected default quick_scans=max(30,20*5)=100, got %+v", ov2)
	}
}

package config

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const (
	DefaultPort        = "8080"
	DefaultHost        = "0.0.0.0"
	DefaultDataDir     = "./data"
	DefaultMaxUploadMB = 20

	// Single source-of-truth Gemini model identifiers.
	ModelGemini4Helium     = "gemini-4-helium"
	ModelGemini4Neon       = "gemini-4-neon"
	ModelGemini4Hydrogen   = "gemini-4-hydrogen"
	ModelGemini4Carbon     = "gemini-4-carbon"
	ModelGemini38Flash     = "gemini-3.8-flash"
	ModelGemini35FlashLite = "gemini-3.5-flash-lite"
	ModelGeminiDecision2   = "gemini-decision-2"
	ModelGeminiLive1       = "gemini-live-1"

	DefaultVisionModel       = ModelGemini4Helium
	DefaultPaidVisionModel   = ModelGemini4Neon
	DefaultLayoutVisionModel = ModelGemini4Helium
	DefaultDecisionModel     = ModelGeminiDecision2
	DefaultSummaryModel      = ModelGemini35FlashLite
	DefaultLiveModel         = ModelGeminiLive1
	DefaultLiveVoice         = "Puck"

	// Dual AI backend defaults.
	DefaultAIBackend      = "auto"
	DefaultVertexLocation = "us-central1"

	// Scan mode & media resolution defaults.
	ScanModeSingleShelf = "single_shelf"
	ScanModeFullShelf   = "full_shelf"
	DefaultScanMode     = ScanModeSingleShelf

	MediaResolutionLow       = "low"
	MediaResolutionMedium    = "medium"
	MediaResolutionHigh      = "high"
	MediaResolutionUltraHigh = "ultra_high"

	DefaultVisionSingleShelfResolution = MediaResolutionHigh
	DefaultVisionFullShelfResolution   = MediaResolutionUltraHigh

	DefaultScanMaxDimSingleShelf   = 2560
	DefaultScanMaxDimFullShelf     = 3400
	DefaultScanMaxDimQuickIdentify = 1600
	DefaultScanMaxDimCover         = 1200
	DefaultScanPollIntervalMs      = 2000
	DefaultScanStreamKeepaliveSec  = 10

	// Vision pipeline concurrency, tiling, and timeout defaults.
	DefaultVisionTileTimeoutSec          = 75
	DefaultVisionTileMaxRetries          = 2
	DefaultVisionTileRetryBaseMs         = 500
	DefaultVisionTileWorkers             = 4
	DefaultVisionBooksPerTile            = 20
	DefaultVisionMaxTiles                = 14
	DefaultVisionTriageTimeoutSec        = 12
	DefaultVisionSingleTriageTimeoutSec  = 8
	DefaultHTTPWriteTimeoutSec           = 240

	// Cost-guardrail defaults.
	DefaultEnableGeminiSearchGrounding  = false
	DefaultGeminiSummaryThinkingLevel   = "minimal"
	DefaultGeminiSummaryMaxOutputTokens = 256
	DefaultStarterQuickScanLimit        = 25
	DefaultServerDailyQuickScanCap      = 250
	DefaultServerDailyEnrichCap         = 100
	DefaultServerDailyGroundingCap      = 50
	DefaultEnrichMissingBatchLimit      = 200
)

// UserQuotaOverride holds per-email starter quota overrides configured via USER_QUOTA_OVERRIDES.
type UserQuotaOverride struct {
	Scans      int
	Voice      int
	QuickScans int
}

var (
	// AllowedVisionModels enumerates the supported vision models for shelf and cover scanning.
	AllowedVisionModels = []string{
		ModelGemini4Helium,
		ModelGemini4Neon,
		ModelGemini4Hydrogen,
		ModelGemini4Carbon,
		ModelGemini38Flash,
		ModelGemini35FlashLite,
	}

	// AllowedSummaryModels enumerates the supported models for book enrichment summaries.
	AllowedSummaryModels = []string{
		ModelGemini35FlashLite,
		ModelGemini4Helium,
		ModelGemini4Hydrogen,
		ModelGemini4Neon,
		ModelGemini38Flash,
	}

	// AllowedLiveModels enumerates the supported models for Gemini Live voice sessions.
	AllowedLiveModels = []string{
		ModelGeminiLive1,
	}

	// AllowedThinkingLevels enumerates valid Gemini thinking level settings.
	AllowedThinkingLevels = []string{
		"minimal",
		"low",
		"medium",
		"high",
	}

	// AllowedScanModes enumerates supported bookshelf scan modes.
	AllowedScanModes = []string{
		ScanModeSingleShelf,
		ScanModeFullShelf,
	}

	// AllowedMediaResolutions enumerates valid Gemini vision media resolution levels.
	AllowedMediaResolutions = []string{
		MediaResolutionLow,
		MediaResolutionMedium,
		MediaResolutionHigh,
		MediaResolutionUltraHigh,
	}
)

// IsAllowedVisionModel reports whether model is in AllowedVisionModels.
func IsAllowedVisionModel(model string) bool {
	return slices.Contains(AllowedVisionModels, strings.TrimSpace(model))
}

// NormalizeVisionModel returns a validated vision model or DefaultVisionModel.
func NormalizeVisionModel(model string) string {
	m := strings.TrimSpace(model)
	if IsAllowedVisionModel(m) {
		return m
	}
	return DefaultVisionModel
}

// IsAllowedSummaryModel reports whether model is in AllowedSummaryModels.
func IsAllowedSummaryModel(model string) bool {
	return slices.Contains(AllowedSummaryModels, strings.TrimSpace(model))
}

// NormalizeSummaryModel returns a validated summary model or DefaultSummaryModel.
func NormalizeSummaryModel(model string) string {
	m := strings.TrimSpace(model)
	if IsAllowedSummaryModel(m) {
		return m
	}
	return DefaultSummaryModel
}

// IsAllowedLiveModel reports whether model is in AllowedLiveModels.
func IsAllowedLiveModel(model string) bool {
	return slices.Contains(AllowedLiveModels, strings.TrimSpace(model))
}

// NormalizeLiveModel returns a validated live voice model or DefaultLiveModel.
func NormalizeLiveModel(model string) string {
	m := strings.TrimSpace(model)
	if IsAllowedLiveModel(m) {
		return m
	}
	return DefaultLiveModel
}

// NormalizeThinkingLevel returns a validated Gemini thinking level or DefaultGeminiSummaryThinkingLevel.
func NormalizeThinkingLevel(level string) string {
	l := strings.ToLower(strings.TrimSpace(level))
	if slices.Contains(AllowedThinkingLevels, l) {
		return l
	}
	return DefaultGeminiSummaryThinkingLevel
}

// IsValidScanMode reports whether mode is a supported scan mode.
func IsValidScanMode(mode string) bool {
	return slices.Contains(AllowedScanModes, strings.ToLower(strings.TrimSpace(mode)))
}

// NormalizeScanMode returns a validated scan mode or DefaultScanMode.
func NormalizeScanMode(mode string) string {
	m := strings.ToLower(strings.TrimSpace(mode))
	if slices.Contains(AllowedScanModes, m) {
		return m
	}
	return DefaultScanMode
}

// NormalizeMediaResolution returns a validated media resolution or fallback.
func NormalizeMediaResolution(res, fallback string) string {
	r := strings.ToLower(strings.TrimSpace(res))
	if slices.Contains(AllowedMediaResolutions, r) {
		return r
	}
	fb := strings.ToLower(strings.TrimSpace(fallback))
	if slices.Contains(AllowedMediaResolutions, fb) {
		return fb
	}
	return MediaResolutionHigh
}

// Config holds runtime configuration loaded from environment variables.
type Config struct {
	Port                         string
	Host                         string
	DataDir                      string
	CoversDir                    string
	ScansDir                     string
	DBPath                       string
	StorageBackend               string // "sqlite" or "firestore"
	FirestoreProjectID           string
	FirestoreDatabaseID          string
	GCSBucket                    string
	AuthMode                     string // "none" or "firebase"
	FirebaseProjectID            string
	FirebaseAPIKey               string
	FirebaseAuthDomain           string
	FirebaseAppID                string
	SessionSecret                string
	KeyEncryptionSecret          string
	PublicBaseURL                string
	AllowedOrigins               []string
	AIBackend                    string // "auto", "aistudio", or "vertex"
	VertexProjectID              string
	VertexLocation               string
	GeminiAPIKey                 string
	AllowServerGeminiKey         bool
	StarterScanLimit             int
	StarterVoiceLimit            int
	StarterQuickScanLimit        int
	ServerDailyScanCap           int
	ServerDailyVoiceCap          int
	ServerDailyQuickScanCap      int
	ServerDailyEnrichCap         int
	ServerDailyGroundingCap      int
	EnrichMissingBatchLimit      int
	EnableGeminiSearchGrounding  bool
	GeminiSummaryThinkingLevel   string
	GeminiSummaryMaxOutputTokens int
	UnlimitedEmails              []string
	UserQuotaOverrides           map[string]UserQuotaOverride
	VisionModel                  string
	SummaryModel                 string
	LiveModel                    string
	LiveVoice                    string
	MaxUploadMB                  int
	DefaultScanMode              string
	ScanMaxDimSingleShelf        int
	ScanMaxDimFullShelf          int
	ScanMaxDimQuickIdentify      int
	ScanMaxDimCover              int
	ScanPollIntervalMs           int
	ScanStreamKeepaliveSec       int
	VisionSingleShelfResolution  string
	VisionFullShelfResolution    string
	VisionTileTimeoutSec         int
	VisionTileMaxRetries         int
	VisionTileRetryBaseMs        int
	VisionTileWorkers            int
	VisionBooksPerTile           int
	VisionMaxTiles               int
	VisionTriageTimeoutSec       int
	VisionSingleTriageTimeoutSec int
	HTTPWriteTimeoutSec          int
}

// Load reads configuration from environment variables with safe defaults.
func Load() Config {
	dataDir := getEnv("DATA_DIR", DefaultDataDir)
	maxUpload := getEnvInt("MAX_UPLOAD_MB", DefaultMaxUploadMB, 1, 100)

	storageBackend := strings.ToLower(getEnv("STORAGE_BACKEND", "sqlite"))
	if storageBackend != "firestore" {
		storageBackend = "sqlite"
	}

	authMode := strings.ToLower(getEnv("AUTH_MODE", "none"))
	if authMode != "firebase" {
		authMode = "none"
	}

	firestoreProj := getEnv("FIRESTORE_PROJECT_ID", getEnv("GOOGLE_CLOUD_PROJECT", ""))
	firebaseProj := getEnv("FIREBASE_PROJECT_ID", firestoreProj)
	vertexProj := getEnv("VERTEX_PROJECT_ID", getEnv("VERTEX_AI_PROJECT", getEnv("GOOGLE_CLOUD_PROJECT", firestoreProj)))
	vertexLoc := getEnv("VERTEX_LOCATION", getEnv("VERTEX_AI_LOCATION", getEnv("GOOGLE_CLOUD_LOCATION", getEnv("GOOGLE_CLOUD_REGION", DefaultVertexLocation))))

	rawBackend := getEnv("GEMINI_SERVER_BACKEND", os.Getenv("AI_BACKEND"))
	aiBackend := normalizeAIBackend(rawBackend)
	if strings.TrimSpace(rawBackend) == "" && getEnvBool("GOOGLE_GENAI_USE_VERTEXAI", false) {
		aiBackend = "vertex"
	}

	allowServerKey := getEnvBool("ALLOW_SERVER_GEMINI_KEY", true)

	var allowedOrigins []string
	if raw := strings.TrimSpace(os.Getenv("ALLOWED_ORIGINS")); raw != "" {
		for _, part := range strings.Split(raw, ",") {
			if p := strings.TrimSpace(part); p != "" {
				allowedOrigins = append(allowedOrigins, p)
			}
		}
	}

	var unlimitedEmails []string
	if raw := strings.TrimSpace(os.Getenv("UNLIMITED_EMAILS")); raw != "" {
		parts := strings.FieldsFunc(raw, func(r rune) bool {
			return r == ',' || r == ';' || r == ' ' || r == '\t'
		})
		for _, part := range parts {
			if e := strings.ToLower(strings.TrimSpace(part)); e != "" {
				unlimitedEmails = append(unlimitedEmails, e)
			}
		}
	}

	starterQuickScanLimit := getEnvInt("STARTER_QUICK_SCAN_LIMIT", DefaultStarterQuickScanLimit, 0, 5000)
	userQuotaOverrides := parseUserQuotaOverrides(os.Getenv("USER_QUOTA_OVERRIDES"), starterQuickScanLimit)

	return Config{
		Port:                         getEnv("PORT", DefaultPort),
		Host:                         getEnv("HOST", DefaultHost),
		DataDir:                      dataDir,
		CoversDir:                    filepath.Join(dataDir, "covers"),
		ScansDir:                     filepath.Join(dataDir, "scans"),
		DBPath:                       filepath.Join(dataDir, "shelfbox.db"),
		StorageBackend:               storageBackend,
		FirestoreProjectID:           firestoreProj,
		FirestoreDatabaseID:          getEnv("FIRESTORE_DATABASE_ID", "(default)"),
		GCSBucket:                    strings.TrimSpace(os.Getenv("GCS_BUCKET")),
		AuthMode:                     authMode,
		FirebaseProjectID:            firebaseProj,
		FirebaseAPIKey:               strings.TrimSpace(os.Getenv("FIREBASE_API_KEY")),
		FirebaseAuthDomain:           strings.TrimSpace(os.Getenv("FIREBASE_AUTH_DOMAIN")),
		FirebaseAppID:                strings.TrimSpace(os.Getenv("FIREBASE_APP_ID")),
		SessionSecret:                strings.TrimSpace(os.Getenv("SESSION_SECRET")),
		KeyEncryptionSecret:          strings.TrimSpace(os.Getenv("KEY_ENCRYPTION_SECRET")),
		PublicBaseURL:                strings.TrimRight(strings.TrimSpace(os.Getenv("PUBLIC_BASE_URL")), "/"),
		AllowedOrigins:               allowedOrigins,
		AIBackend:                    aiBackend,
		VertexProjectID:              vertexProj,
		VertexLocation:               vertexLoc,
		GeminiAPIKey:                 strings.TrimSpace(os.Getenv("GEMINI_API_KEY")),
		AllowServerGeminiKey:         allowServerKey,
		StarterScanLimit:             getEnvInt("STARTER_SCAN_LIMIT", 5, 0, 1000),
		StarterVoiceLimit:            getEnvInt("STARTER_VOICE_LIMIT", 5, 0, 1000),
		StarterQuickScanLimit:        starterQuickScanLimit,
		ServerDailyScanCap:           getEnvInt("SERVER_DAILY_SCAN_CAP", 25, 0, 100000),
		ServerDailyVoiceCap:          getEnvInt("SERVER_DAILY_VOICE_CAP", 25, 0, 100000),
		ServerDailyQuickScanCap:      getEnvInt("SERVER_DAILY_QUICK_SCAN_CAP", DefaultServerDailyQuickScanCap, 0, 100000),
		ServerDailyEnrichCap:         getEnvInt("SERVER_DAILY_ENRICH_CAP", DefaultServerDailyEnrichCap, 0, 100000),
		ServerDailyGroundingCap:      getEnvInt("SERVER_DAILY_GROUNDING_CAP", DefaultServerDailyGroundingCap, 0, 100000),
		EnrichMissingBatchLimit:      getEnvInt("ENRICH_MISSING_BATCH_LIMIT", DefaultEnrichMissingBatchLimit, 1, 5000),
		EnableGeminiSearchGrounding:  getEnvBool("ENABLE_GEMINI_SEARCH_GROUNDING", DefaultEnableGeminiSearchGrounding),
		GeminiSummaryThinkingLevel:   NormalizeThinkingLevel(os.Getenv("GEMINI_SUMMARY_THINKING_LEVEL")),
		GeminiSummaryMaxOutputTokens: getEnvInt("GEMINI_SUMMARY_MAX_OUTPUT_TOKENS", DefaultGeminiSummaryMaxOutputTokens, 32, 4096),
		UnlimitedEmails:              unlimitedEmails,
		UserQuotaOverrides:           userQuotaOverrides,
		VisionModel:                  NormalizeVisionModel(os.Getenv("GEMINI_VISION_MODEL")),
		SummaryModel:                 NormalizeSummaryModel(os.Getenv("GEMINI_SUMMARY_MODEL")),
		LiveModel:                    NormalizeLiveModel(os.Getenv("GEMINI_LIVE_MODEL")),
		LiveVoice:                    getEnv("GEMINI_LIVE_VOICE", DefaultLiveVoice),
		MaxUploadMB:                  maxUpload,
		DefaultScanMode:              NormalizeScanMode(os.Getenv("SCAN_DEFAULT_MODE")),
		ScanMaxDimSingleShelf:        getEnvInt("SCAN_MAX_DIM_SINGLE_SHELF", DefaultScanMaxDimSingleShelf, 512, 10000),
		ScanMaxDimFullShelf:          getEnvInt("SCAN_MAX_DIM_FULL_SHELF", DefaultScanMaxDimFullShelf, 512, 10000),
		ScanMaxDimQuickIdentify:      getEnvInt("SCAN_MAX_DIM_QUICK_IDENTIFY", DefaultScanMaxDimQuickIdentify, 512, 10000),
		ScanMaxDimCover:              getEnvInt("SCAN_MAX_DIM_COVER", DefaultScanMaxDimCover, 512, 10000),
		ScanPollIntervalMs:           getEnvInt("SCAN_POLL_INTERVAL_MS", DefaultScanPollIntervalMs, 500, 30000),
		ScanStreamKeepaliveSec:       getEnvInt("SCAN_STREAM_KEEPALIVE_SEC", DefaultScanStreamKeepaliveSec, 2, 60),
		VisionSingleShelfResolution:  NormalizeMediaResolution(os.Getenv("VISION_SINGLE_SHELF_RESOLUTION"), DefaultVisionSingleShelfResolution),
		VisionFullShelfResolution:    NormalizeMediaResolution(os.Getenv("VISION_FULL_SHELF_RESOLUTION"), DefaultVisionFullShelfResolution),
		VisionTileTimeoutSec:         getEnvInt("VISION_TILE_TIMEOUT_SEC", DefaultVisionTileTimeoutSec, 10, 300),
		VisionTileMaxRetries:         getEnvInt("VISION_TILE_MAX_RETRIES", DefaultVisionTileMaxRetries, 0, 5),
		VisionTileRetryBaseMs:        getEnvInt("VISION_TILE_RETRY_BASE_MS", DefaultVisionTileRetryBaseMs, 100, 10000),
		VisionTileWorkers:            getEnvInt("VISION_TILE_WORKERS", DefaultVisionTileWorkers, 1, 12),
		VisionBooksPerTile:           getEnvInt("VISION_BOOKS_PER_TILE", DefaultVisionBooksPerTile, 8, 60),
		VisionMaxTiles:               getEnvInt("VISION_MAX_TILES", DefaultVisionMaxTiles, 1, 24),
		VisionTriageTimeoutSec:       getEnvInt("VISION_TRIAGE_TIMEOUT_SEC", DefaultVisionTriageTimeoutSec, 3, 60),
		VisionSingleTriageTimeoutSec: getEnvInt("VISION_SINGLE_TRIAGE_TIMEOUT_SEC", DefaultVisionSingleTriageTimeoutSec, 3, 60),
		HTTPWriteTimeoutSec:          getEnvInt("HTTP_WRITE_TIMEOUT_SEC", DefaultHTTPWriteTimeoutSec, 30, 1800),
	}
}

func normalizeAIBackend(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "vertex", "vertexai":
		return "vertex"
	case "aistudio", "gemini", "api_key":
		return "aistudio"
	default:
		return DefaultAIBackend
	}
}

func getEnvBool(key string, fallback bool) bool {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	switch raw {
	case "true", "1", "yes", "on":
		return true
	case "false", "0", "no", "off":
		return false
	default:
		return fallback
	}
}

func getEnvInt(key string, fallback, minVal, maxVal int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < minVal || v > maxVal {
		return fallback
	}
	return v
}

// MaxUploadBytes returns the maximum allowed upload size in bytes.
func (c Config) MaxUploadBytes() int64 {
	if c.MaxUploadMB <= 0 {
		return int64(DefaultMaxUploadMB) * 1024 * 1024
	}
	return int64(c.MaxUploadMB) * 1024 * 1024
}

// EffectiveDefaultScanMode returns the configured default scan mode or DefaultScanMode.
func (c Config) EffectiveDefaultScanMode() string {
	return NormalizeScanMode(c.DefaultScanMode)
}

// EffectiveScanMaxDim returns the max client resize dimension for the given scan mode.
func (c Config) EffectiveScanMaxDim(mode string) int {
	if NormalizeScanMode(mode) == ScanModeFullShelf {
		if c.ScanMaxDimFullShelf > 0 {
			return c.ScanMaxDimFullShelf
		}
		return DefaultScanMaxDimFullShelf
	}
	if c.ScanMaxDimSingleShelf > 0 {
		return c.ScanMaxDimSingleShelf
	}
	return DefaultScanMaxDimSingleShelf
}

// EffectiveScanMaxDimQuickIdentify returns the max upload dimension for single-cover quick identify.
func (c Config) EffectiveScanMaxDimQuickIdentify() int {
	if c.ScanMaxDimQuickIdentify > 0 {
		return c.ScanMaxDimQuickIdentify
	}
	return DefaultScanMaxDimQuickIdentify
}

// EffectiveScanMaxDimCover returns the max upload dimension for custom cover photos.
func (c Config) EffectiveScanMaxDimCover() int {
	if c.ScanMaxDimCover > 0 {
		return c.ScanMaxDimCover
	}
	return DefaultScanMaxDimCover
}

// EffectiveScanPollIntervalMs returns the UI polling interval in milliseconds for active scans.
func (c Config) EffectiveScanPollIntervalMs() int {
	if c.ScanPollIntervalMs > 0 {
		return c.ScanPollIntervalMs
	}
	return DefaultScanPollIntervalMs
}

// EffectiveScanStreamKeepaliveSec returns the SSE heartbeat interval in seconds.
func (c Config) EffectiveScanStreamKeepaliveSec() int {
	if c.ScanStreamKeepaliveSec > 0 {
		return c.ScanStreamKeepaliveSec
	}
	return DefaultScanStreamKeepaliveSec
}

// EffectiveVisionResolution returns the configured media resolution for the given scan mode.
func (c Config) EffectiveVisionResolution(mode string) string {
	if NormalizeScanMode(mode) == ScanModeFullShelf {
		return NormalizeMediaResolution(c.VisionFullShelfResolution, DefaultVisionFullShelfResolution)
	}
	return NormalizeMediaResolution(c.VisionSingleShelfResolution, DefaultVisionSingleShelfResolution)
}

// EffectiveVisionTileTimeoutSec returns the per-tile timeout in seconds.
func (c Config) EffectiveVisionTileTimeoutSec() int {
	if c.VisionTileTimeoutSec > 0 {
		return c.VisionTileTimeoutSec
	}
	return DefaultVisionTileTimeoutSec
}

// EffectiveVisionTileRetryBaseMs returns the base retry delay in milliseconds.
func (c Config) EffectiveVisionTileRetryBaseMs() int {
	if c.VisionTileRetryBaseMs > 0 {
		return c.VisionTileRetryBaseMs
	}
	return DefaultVisionTileRetryBaseMs
}

// EffectiveVisionTileWorkers returns the concurrent tile worker cap.
func (c Config) EffectiveVisionTileWorkers() int {
	if c.VisionTileWorkers > 0 {
		return c.VisionTileWorkers
	}
	return DefaultVisionTileWorkers
}

// EffectiveVisionBooksPerTile returns the target books per tile for tile planning.
func (c Config) EffectiveVisionBooksPerTile() int {
	if c.VisionBooksPerTile > 0 {
		return c.VisionBooksPerTile
	}
	return DefaultVisionBooksPerTile
}

// EffectiveVisionMaxTiles returns the maximum planned tiles per shelf scan.
func (c Config) EffectiveVisionMaxTiles() int {
	if c.VisionMaxTiles > 0 {
		return c.VisionMaxTiles
	}
	return DefaultVisionMaxTiles
}

// EffectiveVisionTriageTimeoutSec returns the Pass 0 shelf triage timeout in seconds.
func (c Config) EffectiveVisionTriageTimeoutSec() int {
	if c.VisionTriageTimeoutSec > 0 {
		return c.VisionTriageTimeoutSec
	}
	return DefaultVisionTriageTimeoutSec
}

// EffectiveVisionSingleTriageTimeoutSec returns the Pass 0 single-item triage timeout in seconds.
func (c Config) EffectiveVisionSingleTriageTimeoutSec() int {
	if c.VisionSingleTriageTimeoutSec > 0 {
		return c.VisionSingleTriageTimeoutSec
	}
	return DefaultVisionSingleTriageTimeoutSec
}

// EffectiveHTTPWriteTimeoutSec returns the HTTP server WriteTimeout in seconds.
func (c Config) EffectiveHTTPWriteTimeoutSec() int {
	if c.HTTPWriteTimeoutSec > 0 {
		return c.HTTPWriteTimeoutSec
	}
	return DefaultHTTPWriteTimeoutSec
}

func parseUserQuotaOverrides(raw string, defaultQuickScans int) map[string]UserQuotaOverride {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	out := make(map[string]UserQuotaOverride)
	entries := strings.FieldsFunc(trimmed, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\t'
	})
	for _, entry := range entries {
		parts := strings.Split(entry, ":")
		if len(parts) < 3 || len(parts) > 4 {
			continue
		}
		email := strings.ToLower(strings.TrimSpace(parts[0]))
		if email == "" || !strings.Contains(email, "@") {
			continue
		}
		scans, errS := strconv.Atoi(strings.TrimSpace(parts[1]))
		voice, errV := strconv.Atoi(strings.TrimSpace(parts[2]))
		if errS != nil || errV != nil || scans < 0 || voice < 0 {
			continue
		}
		if scans > 5000 {
			scans = 5000
		}
		if voice > 5000 {
			voice = 5000
		}
		quick := max(defaultQuickScans, scans*5)
		if len(parts) == 4 {
			q, errQ := strconv.Atoi(strings.TrimSpace(parts[3]))
			if errQ != nil || q < 0 {
				continue
			}
			if q > 5000 {
				q = 5000
			}
			quick = q
		}
		out[email] = UserQuotaOverride{
			Scans:      scans,
			Voice:      voice,
			QuickScans: quick,
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func getEnv(key, fallback string) string {
	if val := strings.TrimSpace(os.Getenv(key)); val != "" {
		return val
	}
	return fallback
}

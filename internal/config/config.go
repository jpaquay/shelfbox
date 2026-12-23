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
	return int64(c.MaxUploadMB) * 1024 * 1024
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

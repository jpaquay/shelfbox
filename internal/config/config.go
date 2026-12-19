package config

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	DefaultPort         = "8080"
	DefaultHost         = "0.0.0.0"
	DefaultDataDir      = "./data"
	DefaultVisionModel  = "gemini-4-helium"
	DefaultSummaryModel = "gemini-3.5-flash-lite"
	DefaultLiveModel    = "gemini-live-1"
	DefaultLiveVoice    = "Puck"
	DefaultMaxUploadMB  = 20
)

// Config holds runtime configuration loaded from environment variables.
type Config struct {
	Port                 string
	Host                 string
	DataDir              string
	CoversDir            string
	ScansDir             string
	DBPath               string
	StorageBackend       string // "sqlite" or "firestore"
	FirestoreProjectID   string
	FirestoreDatabaseID  string
	GCSBucket            string
	AuthMode             string // "none" or "firebase"
	FirebaseProjectID    string
	FirebaseAPIKey       string
	FirebaseAuthDomain   string
	FirebaseAppID        string
	SessionSecret        string
	KeyEncryptionSecret  string
	PublicBaseURL        string
	AllowedOrigins       []string
	GeminiAPIKey         string
	AllowServerGeminiKey bool
	StarterScanLimit     int
	StarterVoiceLimit    int
	ServerDailyScanCap   int
	ServerDailyVoiceCap  int
	UnlimitedEmails      []string
	VisionModel          string
	SummaryModel         string
	LiveModel            string
	LiveVoice            string
	MaxUploadMB          int
}

// Load reads configuration from environment variables with safe defaults.
func Load() Config {
	dataDir := getEnv("DATA_DIR", DefaultDataDir)
	maxUpload := DefaultMaxUploadMB
	if raw := strings.TrimSpace(os.Getenv("MAX_UPLOAD_MB")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 && v <= 100 {
			maxUpload = v
		}
	}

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

	allowServerKey := true
	if raw := strings.ToLower(strings.TrimSpace(os.Getenv("ALLOW_SERVER_GEMINI_KEY"))); raw == "false" || raw == "0" || raw == "no" {
		allowServerKey = false
	}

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

	return Config{
		Port:                 getEnv("PORT", DefaultPort),
		Host:                 getEnv("HOST", DefaultHost),
		DataDir:              dataDir,
		CoversDir:            filepath.Join(dataDir, "covers"),
		ScansDir:             filepath.Join(dataDir, "scans"),
		DBPath:               filepath.Join(dataDir, "shelfbox.db"),
		StorageBackend:       storageBackend,
		FirestoreProjectID:   firestoreProj,
		FirestoreDatabaseID:  getEnv("FIRESTORE_DATABASE_ID", "(default)"),
		GCSBucket:            strings.TrimSpace(os.Getenv("GCS_BUCKET")),
		AuthMode:             authMode,
		FirebaseProjectID:    firebaseProj,
		FirebaseAPIKey:       strings.TrimSpace(os.Getenv("FIREBASE_API_KEY")),
		FirebaseAuthDomain:   strings.TrimSpace(os.Getenv("FIREBASE_AUTH_DOMAIN")),
		FirebaseAppID:        strings.TrimSpace(os.Getenv("FIREBASE_APP_ID")),
		SessionSecret:        strings.TrimSpace(os.Getenv("SESSION_SECRET")),
		KeyEncryptionSecret:  strings.TrimSpace(os.Getenv("KEY_ENCRYPTION_SECRET")),
		PublicBaseURL:        strings.TrimRight(strings.TrimSpace(os.Getenv("PUBLIC_BASE_URL")), "/"),
		AllowedOrigins:       allowedOrigins,
		GeminiAPIKey:         strings.TrimSpace(os.Getenv("GEMINI_API_KEY")),
		AllowServerGeminiKey: allowServerKey,
		StarterScanLimit:     getEnvInt("STARTER_SCAN_LIMIT", 5, 0, 1000),
		StarterVoiceLimit:    getEnvInt("STARTER_VOICE_LIMIT", 5, 0, 1000),
		ServerDailyScanCap:   getEnvInt("SERVER_DAILY_SCAN_CAP", 25, 0, 100000),
		ServerDailyVoiceCap:  getEnvInt("SERVER_DAILY_VOICE_CAP", 25, 0, 100000),
		UnlimitedEmails:      unlimitedEmails,
		VisionModel:          getEnv("GEMINI_VISION_MODEL", DefaultVisionModel),
		SummaryModel:         getEnv("GEMINI_SUMMARY_MODEL", DefaultSummaryModel),
		LiveModel:            getEnv("GEMINI_LIVE_MODEL", DefaultLiveModel),
		LiveVoice:            getEnv("GEMINI_LIVE_VOICE", DefaultLiveVoice),
		MaxUploadMB:          maxUpload,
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

func getEnv(key, fallback string) string {
	if val := strings.TrimSpace(os.Getenv(key)); val != "" {
		return val
	}
	return fallback
}

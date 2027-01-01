package api

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"log"
	"math"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jpaquay/shelfbox/internal/aiclient"
	"github.com/jpaquay/shelfbox/internal/auth"
	"github.com/jpaquay/shelfbox/internal/blob"
	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/crypto"
	"github.com/jpaquay/shelfbox/internal/db"
	"github.com/jpaquay/shelfbox/internal/enrich"
	"github.com/jpaquay/shelfbox/internal/vision"
	"github.com/jpaquay/shelfbox/internal/voice"
)

type recentScanEntry struct {
	SessionID string
	ExpiresAt time.Time
}

type revocationCacheEntry struct {
	revokedAfter int64
	expiresAt    time.Time
}

type staticAssetEntry struct {
	raw         []byte
	gzipData    []byte
	etag        string
	contentType string
}

// Server holds dependencies for the HTTP API and embedded static UI.
type Server struct {
	Cfg                   config.Config
	Store                 db.Store
	Blobs                 blob.Store
	Vault                 *crypto.KeyVault
	VaultErr              error
	ServerTarget          aiclient.Target
	Vision                vision.Analyzer
	Enrich                *enrich.Service
	Auth                  *auth.SessionManager
	Voice                 *voice.Service
	ScanLimiter           *userRateLimiter
	VoiceLimiter          *userRateLimiter
	KeyTestLimiter        *userRateLimiter
	SummaryLimiter        *userRateLimiter
	EnrichLimiter         *userRateLimiter
	BackupLimiter         *userRateLimiter
	ImportLimiter         *userRateLimiter
	LookupLimiter         *userRateLimiter
	ExportLimiter         *userRateLimiter
	CoverFetchLimiter     *userRateLimiter
	DailyScanLimiter      *userRateLimiter
	DailyVoiceLimiter     *userRateLimiter
	DailyQuickScanLimiter *userRateLimiter
	DailySummaryLimiter   *userRateLimiter
	DailyGroundingLimiter *userRateLimiter
	IPBurstLimiter        *userRateLimiter
	QuickIPBurstLimiter   *userRateLimiter
	AuthLimiter           *userRateLimiter
	ProbeBaseURL          string
	WebFS                 fs.FS
	assetHashes           map[string]string
	staticAssets          map[string]staticAssetEntry
	mux                   *http.ServeMux

	userQuotaStripes [256]sync.Mutex
	quotaMu          sync.Mutex
	inFlightStarter  map[string]int
	inFlightDaily    map[string]int

	backupSem            chan struct{}
	importSem            chan struct{}
	importSemWaitTimeout time.Duration

	revocationStripes [64]sync.Mutex
	revocationCacheMu sync.RWMutex
	revocationEpoch   uint64
	revocationCache   map[string]revocationCacheEntry

	recentScanMu sync.Mutex
	recentScans  map[string]recentScanEntry

	scanTracker   scanConcurrencyTracker
	importTracker importConcurrencyTracker
}

// NewServer registers all REST API routes and the embedded SPA handler.
func NewServer(cfg config.Config, store db.Store, analyzer vision.Analyzer, enricher *enrich.Service, webFS fs.FS, blobs ...blob.Store) *Server {
	srv, _ := NewServerWithError(cfg, store, analyzer, enricher, webFS, blobs...)
	return srv
}

// NewServerWithError constructs a Server and returns any KeyVault initialization error.
func NewServerWithError(cfg config.Config, store db.Store, analyzer vision.Analyzer, enricher *enrich.Service, webFS fs.FS, blobs ...blob.Store) (*Server, error) {
	var blobStore blob.Store
	if len(blobs) > 0 && blobs[0] != nil {
		blobStore = blobs[0]
	} else if enricher != nil && enricher.Blobs != nil {
		blobStore = enricher.Blobs
	} else if cfg.DataDir != "" {
		blobStore = blob.NewLocalStore(cfg.DataDir)
	}
	var verifier *auth.FirebaseVerifier
	if isFirebaseAuthMode(cfg.AuthMode) && cfg.FirebaseProjectID != "" {
		verifier = auth.NewFirebaseVerifier(cfg.FirebaseProjectID)
	}
	authMgr := auth.NewSessionManager(cfg.AuthMode, cfg.SessionSecret, verifier)
	if isHTTPSURL(cfg.PublicBaseURL) {
		authMgr.ForceSecureCookie = true
	}

	vaultReq := isFirebaseAuthMode(cfg.AuthMode) || strings.EqualFold(strings.TrimSpace(cfg.StorageBackend), "firestore")
	vault, vaultErr := crypto.NewKeyVault(cfg.KeyEncryptionSecret, vaultReq)
	if cfg.StarterScanLimit == 0 {
		if _, set := os.LookupEnv("STARTER_SCAN_LIMIT"); !set {
			cfg.StarterScanLimit = 5
		}
	}
	if cfg.StarterVoiceLimit == 0 {
		if _, set := os.LookupEnv("STARTER_VOICE_LIMIT"); !set {
			cfg.StarterVoiceLimit = 5
		}
	}
	if cfg.ServerDailyScanCap == 0 {
		if _, set := os.LookupEnv("SERVER_DAILY_SCAN_CAP"); !set {
			cfg.ServerDailyScanCap = 25
		}
	}
	if cfg.ServerDailyVoiceCap == 0 {
		if _, set := os.LookupEnv("SERVER_DAILY_VOICE_CAP"); !set {
			cfg.ServerDailyVoiceCap = 25
		}
	}
	if cfg.StarterQuickScanLimit == 0 {
		if _, set := os.LookupEnv("STARTER_QUICK_SCAN_LIMIT"); !set {
			cfg.StarterQuickScanLimit = config.DefaultStarterQuickScanLimit
		}
	}
	if cfg.ServerDailyQuickScanCap == 0 {
		if _, set := os.LookupEnv("SERVER_DAILY_QUICK_SCAN_CAP"); !set {
			cfg.ServerDailyQuickScanCap = config.DefaultServerDailyQuickScanCap
		}
	}

	if cfg.ServerDailyEnrichCap == 0 {
		if _, set := os.LookupEnv("SERVER_DAILY_ENRICH_CAP"); !set {
			cfg.ServerDailyEnrichCap = config.DefaultServerDailyEnrichCap
		}
	}
	if cfg.ServerDailyGroundingCap == 0 {
		if _, set := os.LookupEnv("SERVER_DAILY_GROUNDING_CAP"); !set {
			cfg.ServerDailyGroundingCap = config.DefaultServerDailyGroundingCap
		}
	}
	dailySummaryCap := cfg.ServerDailyEnrichCap
	dailyGroundingCap := cfg.ServerDailyGroundingCap
	var serverTarget aiclient.Target
	if cfg.AllowServerGeminiKey || strings.EqualFold(strings.TrimSpace(cfg.AIBackend), "vertex") || strings.EqualFold(strings.TrimSpace(cfg.AIBackend), "vertexai") || strings.TrimSpace(cfg.VertexProjectID) != "" {
		if resolved, tErr := aiclient.ResolveServer(cfg.AIBackend, cfg.GeminiAPIKey, cfg.VertexProjectID, cfg.VertexLocation); tErr == nil {
			serverTarget = resolved
		}
	}

	hashes, staticCache := buildStaticAssets(webFS)

	s := &Server{
		Cfg:                   cfg,
		Store:                 store,
		Blobs:                 blobStore,
		Vault:                 vault,
		VaultErr:              vaultErr,
		ServerTarget:          serverTarget,
		Vision:                analyzer,
		Enrich:                enricher,
		Auth:                  authMgr,
		ScanLimiter:           newUserRateLimiter(20, time.Hour),
		VoiceLimiter:          newUserRateLimiter(30, time.Hour),
		KeyTestLimiter:        newUserRateLimiter(15, time.Hour),
		SummaryLimiter:        newUserRateLimiter(20, time.Hour),
		EnrichLimiter:         newUserRateLimiter(6, time.Hour),
		BackupLimiter:         newUserRateLimiter(6, time.Hour),
		ImportLimiter:         newUserRateLimiter(30, time.Hour),
		LookupLimiter:         newUserRateLimiter(60, time.Minute),
		ExportLimiter:         newUserRateLimiter(10, time.Hour),
		CoverFetchLimiter:     newUserRateLimiter(30, time.Hour),
		DailyScanLimiter:      newUserRateLimiter(cfg.ServerDailyScanCap, 24*time.Hour),
		DailyVoiceLimiter:     newUserRateLimiter(cfg.ServerDailyVoiceCap, 24*time.Hour),
		DailyQuickScanLimiter: newUserRateLimiter(cfg.ServerDailyQuickScanCap, 24*time.Hour),
		DailySummaryLimiter:   newUserRateLimiter(dailySummaryCap, 24*time.Hour),
		DailyGroundingLimiter: newUserRateLimiter(dailyGroundingCap, 24*time.Hour),
		IPBurstLimiter:        newUserRateLimiter(20, time.Hour),
		QuickIPBurstLimiter:   newUserRateLimiter(120, time.Hour),
		AuthLimiter:           newUserRateLimiter(30, time.Hour),
		WebFS:                 webFS,
		assetHashes:           hashes,
		staticAssets:          staticCache,
		mux:                   http.NewServeMux(),
		inFlightStarter:       make(map[string]int),
		inFlightDaily:         make(map[string]int),
		backupSem:             make(chan struct{}, 2),
		importSem:             make(chan struct{}, 4),
		importSemWaitTimeout:  2 * time.Second,
		revocationCache:       make(map[string]revocationCacheEntry),
		recentScans:           make(map[string]recentScanEntry),
	}
	if authMgr != nil && store != nil {
		authMgr.IsSessionRevoked = func(ctx context.Context, uid string, issuedAtNano int64) bool {
			return s.isSessionRevoked(ctx, uid, issuedAtNano)
		}
	}
	if s.Enrich != nil {
		if s.Enrich.ServerTarget == (aiclient.Target{}) && s.ServerTarget.IsConfigured() {
			s.Enrich.ServerTarget = s.ServerTarget
		}
		if s.Enrich.GeminiSummary != nil {
			if !s.Enrich.GeminiSummary.ServerTarget.IsConfigured() && s.ServerTarget.IsConfigured() {
				s.Enrich.GeminiSummary.ServerTarget = s.ServerTarget
			}
			s.Enrich.GeminiSummary.EnableSearchGrounding = cfg.EnableGeminiSearchGrounding
			if cfg.GeminiSummaryThinkingLevel != "" {
				s.Enrich.GeminiSummary.SummaryThinkingLevel = cfg.GeminiSummaryThinkingLevel
			}
			if cfg.GeminiSummaryMaxOutputTokens > 0 {
				s.Enrich.GeminiSummary.SummaryMaxOutputTokens = cfg.GeminiSummaryMaxOutputTokens
			}
			s.Enrich.GeminiSummary.OnSearchQueries = func(qCtx context.Context, count int) {
				if s.DailyGroundingLimiter == nil || s.DailyGroundingLimiter.limit <= 0 || count <= 0 {
					return
				}
				if _, source, _, _, _ := s.resolveGeminiConfig(qCtx); source == "settings" {
					return
				}
				if count > s.DailyGroundingLimiter.limit {
					count = s.DailyGroundingLimiter.limit
				}
				atomicStore, _ := s.Store.(db.AtomicQuotaStore)
				day := time.Now().UTC().Format("2006-01-02")
				for i := 0; i < count; i++ {
					if atomicStore != nil {
						pCtx, cancel := context.WithTimeout(context.WithoutCancel(qCtx), 5*time.Second)
						if _, dErr := atomicStore.ReserveGlobalDailyCap(pCtx, "global:grounding", day, s.DailyGroundingLimiter.limit); dErr != nil {
							log.Printf("grounding daily cap reserve error: %s", crypto.RedactSecrets(dErr.Error()))
						}
						cancel()
					}
					s.DailyGroundingLimiter.Allow("global:grounding")
				}
			}
		}
		s.Enrich.ResolveGemini = func(ctx context.Context) (string, string) {
			apiKey, source, _, summaryModel, _ := s.resolveGeminiConfig(ctx)
			if strings.TrimSpace(apiKey) == "" {
				return "", summaryModel
			}
			if source == "settings" {
				if s.Store == nil {
					return "", summaryModel
				}
				if st, sErr := s.Store.GetSetting(ctx, settingGeminiKeyStatus); sErr != nil || st == "invalid" {
					return "", summaryModel
				}
				return apiKey, summaryModel
			}
			if isFirebaseAuthMode(s.Cfg.AuthMode) {
				if !auth.IsEmailVerified(ctx) {
					return "", summaryModel
				}
				uid := db.UserIDFromContext(ctx)
				if uid == "" {
					uid = db.DefaultUserID
				}
				if s.DailySummaryLimiter != nil && !s.DailySummaryLimiter.CanAllow("global:summary") {
					return "", summaryModel
				}
				if s.SummaryLimiter != nil && !s.SummaryLimiter.CanAllow("summary:"+uid) {
					return "", summaryModel
				}
				if atomicStore, ok := s.Store.(db.AtomicQuotaStore); ok && s.DailySummaryLimiter != nil && s.DailySummaryLimiter.limit > 0 {
					day := time.Now().UTC().Format("2006-01-02")
					if allowed, dErr := atomicStore.ReserveGlobalDailyCap(ctx, "global:summary", day, s.DailySummaryLimiter.limit); dErr != nil || !allowed {
						return "", summaryModel
					}
				}
				if s.DailySummaryLimiter != nil && !s.DailySummaryLimiter.Allow("global:summary") {
					return "", summaryModel
				}
				if s.SummaryLimiter != nil && !s.SummaryLimiter.Allow("summary:"+uid) {
					return "", summaryModel
				}
			}
			return apiKey, summaryModel
		}
		s.Enrich.ResolveGeminiTarget = func(ctx context.Context) (aiclient.Target, string) {
			apiKey, source, _, summaryModel, _ := s.resolveGeminiConfig(ctx)
			if source == "settings" {
				if strings.TrimSpace(apiKey) == "" || s.Store == nil {
					return aiclient.Target{}, summaryModel
				}
				if st, sErr := s.Store.GetSetting(ctx, settingGeminiKeyStatus); sErr != nil || st == "invalid" {
					return aiclient.Target{}, summaryModel
				}
				return aiclient.ForAPIKey(apiKey), summaryModel
			}
			if !s.ServerTarget.IsConfigured() {
				return aiclient.Target{}, summaryModel
			}
			if isFirebaseAuthMode(s.Cfg.AuthMode) {
				if !auth.IsEmailVerified(ctx) {
					return aiclient.Target{}, summaryModel
				}
				uid := db.UserIDFromContext(ctx)
				if uid == "" {
					uid = db.DefaultUserID
				}
				if s.DailySummaryLimiter != nil && !s.DailySummaryLimiter.CanAllow("global:summary") {
					return aiclient.Target{}, summaryModel
				}
				if s.SummaryLimiter != nil && !s.SummaryLimiter.CanAllow("summary:"+uid) {
					return aiclient.Target{}, summaryModel
				}
				if atomicStore, ok := s.Store.(db.AtomicQuotaStore); ok && s.DailySummaryLimiter != nil && s.DailySummaryLimiter.limit > 0 {
					day := time.Now().UTC().Format("2006-01-02")
					if allowed, dErr := atomicStore.ReserveGlobalDailyCap(ctx, "global:summary", day, s.DailySummaryLimiter.limit); dErr != nil || !allowed {
						return aiclient.Target{}, summaryModel
					}
				}
				if s.DailySummaryLimiter != nil && !s.DailySummaryLimiter.Allow("global:summary") {
					return aiclient.Target{}, summaryModel
				}
				if s.SummaryLimiter != nil && !s.SummaryLimiter.Allow("summary:"+uid) {
					return aiclient.Target{}, summaryModel
				}
			}
			return s.ServerTarget, summaryModel
		}
	}
	s.Voice = voice.NewService(voice.Config{
		Model:                 cfg.LiveModel,
		Voice:                 cfg.LiveVoice,
		ServerTarget:          s.ServerTarget,
		AllowedOriginPatterns: sanitizeOriginPatterns(cfg.PublicBaseURL, cfg.AllowedOrigins),
		ResolveKey: func(ctx context.Context) (string, bool) {
			apiKey, source, _, _, _ := s.resolveGeminiConfig(ctx)
			if source == "settings" {
				if strings.TrimSpace(apiKey) == "" || s.Store == nil {
					return "", false
				}
				if st, sErr := s.Store.GetSetting(ctx, settingGeminiKeyStatus); sErr != nil || st == "invalid" {
					return "", false
				}
				return apiKey, false
			}
			return apiKey, source == "env"
		},
		ResolveTarget: func(ctx context.Context) (aiclient.Target, bool) {
			apiKey, source, _, _, _ := s.resolveGeminiConfig(ctx)
			if source == "settings" {
				if strings.TrimSpace(apiKey) == "" || s.Store == nil {
					return aiclient.Target{}, false
				}
				if st, sErr := s.Store.GetSetting(ctx, settingGeminiKeyStatus); sErr != nil || st == "invalid" {
					return aiclient.Target{}, false
				}
				return aiclient.ForAPIKey(apiKey), false
			}
			if s.ServerTarget.IsConfigured() {
				return s.ServerTarget, true
			}
			return aiclient.Target{}, false
		},
		ReserveSession: func(ctx context.Context, r *http.Request) (string, string, func(), func(), int, string, string) {
			apiKey, source, commit, release, block := s.checkAndReserveAICall(ctx, r, "voice")
			if block != nil {
				return "", "", nil, nil, block.HTTPStatus, block.Code, block.Message
			}
			return apiKey, source, commit, release, 0, "", ""
		},
		ReserveTarget: func(ctx context.Context, r *http.Request) (aiclient.Target, string, func(), func(), int, string, string) {
			// Check key state and email verification BEFORE consuming VoiceLimiter tokens
			// so broken keys, missing keys, or unverified emails do not lock out the user.
			preKey, preSource, _, _, _, preUnreadable := s.resolveGeminiConfigStatus(ctx)
			if preUnreadable {
				return aiclient.Target{}, "", nil, nil, http.StatusPreconditionRequired, "USER_KEY_UNREADABLE", "Your saved Gemini API key could not be decrypted. Please re-enter or remove it in Settings."
			}
			if strings.TrimSpace(preKey) == "" && preSource != "vertex" {
				return aiclient.Target{}, "", nil, nil, http.StatusPreconditionRequired, "GEMINI_KEY_REQUIRED", "Connect your free Google AI Studio API key in Settings to use ShelfBox AI."
			}
			if preSource == "settings" {
				if s.Store == nil {
					return aiclient.Target{}, "", nil, nil, http.StatusServiceUnavailable, "QUOTA_UNAVAILABLE", "Quota service temporarily unavailable. Please try again shortly."
				}
				st, stErr := s.Store.GetSetting(ctx, settingGeminiKeyStatus)
				if stErr != nil {
					log.Printf("user key status read failed on voice reserve: %s", crypto.RedactSecrets(stErr.Error()))
					return aiclient.Target{}, "", nil, nil, http.StatusServiceUnavailable, "QUOTA_UNAVAILABLE", "Quota service temporarily unavailable. Please try again shortly."
				}
				if st == "invalid" {
					return aiclient.Target{}, "", nil, nil, http.StatusPreconditionRequired, "USER_KEY_INVALID", "Your saved Gemini API key was rejected by Google. Update or remove it in Settings."
				}
			} else if isFirebaseAuthMode(s.Cfg.AuthMode) && !auth.IsEmailVerified(ctx) {
				return aiclient.Target{}, "", nil, nil, http.StatusForbidden, "EMAIL_NOT_VERIFIED", "Please verify your Google account email or connect your own AI Studio API key."
			}
			if isFirebaseAuthMode(s.Cfg.AuthMode) && s.VoiceLimiter != nil {
				uid := db.UserIDFromContext(ctx)
				if uid == "" {
					uid = db.DefaultUserID
				}
				if !s.VoiceLimiter.Allow("voice:" + uid) {
					return aiclient.Target{}, "", nil, nil, http.StatusTooManyRequests, "RATE_LIMITED", "Too many voice session attempts. Please wait before trying again."
				}
			}
			apiKey, source, commit, release, block := s.checkAndReserveAICall(ctx, r, "voice")
			if block != nil {
				return aiclient.Target{}, "", nil, nil, block.HTTPStatus, block.Code, block.Message
			}
			if source == "settings" && strings.TrimSpace(apiKey) != "" {
				return aiclient.ForAPIKey(apiKey), source, commit, release, 0, "", ""
			}
			if s.ServerTarget.IsConfigured() {
				return s.ServerTarget, source, commit, release, 0, "", ""
			}
			if strings.TrimSpace(apiKey) != "" {
				return aiclient.ForAPIKey(apiKey), source, commit, release, 0, "", ""
			}
			if release != nil {
				release()
			}
			return aiclient.Target{}, "", nil, nil, http.StatusPreconditionRequired, "GEMINI_KEY_REQUIRED", aiclient.ErrNoBackendConfigured.Error()
		},
		OnUpstreamError: func(ctx context.Context, keySource string, err error) {
			s.markUserKeyInvalidIfAuthError(ctx, keySource, err)
		},
		CheckRevoked: func(ctx context.Context) bool {
			if !isFirebaseAuthMode(s.Cfg.AuthMode) {
				return false
			}
			uid := db.UserIDFromContext(ctx)
			if uid == "" || uid == db.DefaultUserID {
				return false
			}
			iatNano, ok := auth.SessionIssuedAtFromContext(ctx)
			if !ok {
				return false
			}
			return s.isSessionRevoked(ctx, uid, iatNano)
		},
	}, store)
	s.registerRoutes()
	if vaultErr == nil && isFirebaseAuthMode(cfg.AuthMode) && strings.EqualFold(strings.TrimSpace(cfg.StorageBackend), "sqlite") {
		return s, errors.New("AUTH_MODE=firebase requires STORAGE_BACKEND=firestore")
	}
	return s, vaultErr
}

func (s *Server) Handler() http.Handler {
	h := s.csrfOriginGuard(s.mux)
	if s.Auth != nil {
		h = s.Auth.Middleware(h)
	}
	return securityHeaders(s.contentSecurityPolicy(), h)
}

func (s *Server) registerRoutes() {
	// Health & Security Metadata
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
	s.mux.HandleFunc("GET /livez", s.handleHealthz)
	s.mux.HandleFunc("GET /readyz", s.handleReadyz)
	s.mux.HandleFunc("GET /robots.txt", s.handleRobotsTxt)
	s.mux.HandleFunc("GET /.well-known/security.txt", s.handleSecurityTxt)

	// Auth
	s.mux.HandleFunc("GET /api/auth/config", s.handleAuthConfig)
	s.mux.HandleFunc("GET /api/auth/me", s.handleAuthMe)
	s.mux.HandleFunc("POST /api/auth/session", s.handleAuthSession)
	s.mux.HandleFunc("POST /api/auth/logout", s.handleAuthLogout)

	// Voice (Gemini Live 1)
	if s.Voice != nil {
		s.mux.HandleFunc("GET /api/voice/status", s.Voice.HandleStatus)
		s.mux.HandleFunc("GET /ws/voice", s.Voice.HandleWS)
	}

	// Stats & Settings
	s.mux.HandleFunc("GET /api/stats", s.handleGetStats)
	s.mux.HandleFunc("GET /api/settings", s.handleGetSettings)
	s.mux.HandleFunc("PUT /api/settings", s.handlePutSettings)
	s.mux.HandleFunc("POST /api/settings/test-key", s.handleTestAPIKey)
	s.mux.HandleFunc("DELETE /api/settings/api-key", s.handleDeleteAPIKey)
	s.mux.HandleFunc("POST /api/enrich/missing", s.handleEnrichMissing)

	// Items
	s.mux.HandleFunc("GET /api/items", s.handleListItems)
	s.mux.HandleFunc("POST /api/items", s.handleCreateItem)
	s.mux.HandleFunc("POST /api/items/import", s.handleBulkImportItems)
	s.mux.HandleFunc("GET /api/items/{id}", s.handleGetItem)
	s.mux.HandleFunc("PUT /api/items/{id}", s.handleUpdateItem)
	s.mux.HandleFunc("DELETE /api/items/{id}", s.handleDeleteItem)
	s.mux.HandleFunc("GET /api/items/{id}/cover", s.handleGetItemCover)
	s.mux.HandleFunc("POST /api/items/{id}/cover", s.handleUploadItemCover)
	s.mux.HandleFunc("DELETE /api/items/{id}/cover", s.handleDeleteItemCover)
	s.mux.HandleFunc("POST /api/items/{id}/enrich", s.handleEnrichItem)
	s.mux.HandleFunc("POST /api/items/{id}/loan", s.handleLoanItem)
	s.mux.HandleFunc("POST /api/items/{id}/return", s.handleReturnItem)

	// Series
	s.mux.HandleFunc("GET /api/series", s.handleListSeries)
	s.mux.HandleFunc("GET /api/series/{id}", s.handleGetSeries)
	s.mux.HandleFunc("PUT /api/series/{id}", s.handleUpdateSeries)
	s.mux.HandleFunc("POST /api/series/{id}/wishlist-missing", s.handleWishlistMissing)

	// Locations & Labels
	s.mux.HandleFunc("GET /api/locations", s.handleListLocations)
	s.mux.HandleFunc("POST /api/locations", s.handleCreateLocation)
	s.mux.HandleFunc("PUT /api/locations/{id}", s.handleUpdateLocation)
	s.mux.HandleFunc("DELETE /api/locations/{id}", s.handleDeleteLocation)

	s.mux.HandleFunc("GET /api/labels", s.handleListLabels)
	s.mux.HandleFunc("POST /api/labels", s.handleCreateLabel)
	s.mux.HandleFunc("PUT /api/labels/{id}", s.handleUpdateLabel)
	s.mux.HandleFunc("DELETE /api/labels/{id}", s.handleDeleteLabel)

	// Lookup & Quick Identify
	s.mux.HandleFunc("GET /api/lookup", s.handleLookup)
	s.mux.HandleFunc("POST /api/quick-identify", s.handleQuickIdentify)

	// Bookshelf Scans
	s.mux.HandleFunc("GET /api/scans", s.handleListScans)
	s.mux.HandleFunc("POST /api/scans", s.handleCreateScan)
	s.mux.HandleFunc("GET /api/scans/{id}", s.handleGetScan)
	s.mux.HandleFunc("DELETE /api/scans/{id}", s.handleDeleteScan)
	s.mux.HandleFunc("GET /api/scans/{id}/image", s.handleGetScanImage)
	s.mux.HandleFunc("GET /api/scans/{id}/candidates/{cid}/lookup", s.handleLookupCandidate)
	s.mux.HandleFunc("POST /api/scans/{id}/candidates/{cid}/confirm", s.handleConfirmCandidate)
	s.mux.HandleFunc("POST /api/scans/{id}/candidates/{cid}/skip", s.handleSkipCandidate)
	s.mux.HandleFunc("POST /api/scans/{id}/candidates/{cid}/reopen", s.handleReopenCandidate)
	s.mux.HandleFunc("POST /api/scans/{id}/confirm-batch", s.handleConfirmBatch)
	s.mux.HandleFunc("POST /api/scans/{id}/skip-batch", s.handleSkipBatch)
	s.mux.HandleFunc("POST /api/scans/{id}/candidates", s.handleAddScanCandidate)

	// Exports & Backup
	s.mux.HandleFunc("GET /api/export/json", s.handleExportJSON)
	s.mux.HandleFunc("GET /api/export/csv", s.handleExportCSV)
	s.mux.HandleFunc("GET /api/backup/db", s.handleBackupDB)

	// Embedded Static SPA UI
	if s.WebFS != nil {
		s.mux.HandleFunc("GET /", s.handleStatic)
	}
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	if s == nil || s.Store == nil {
		writeError(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	if err := s.Store.Ping(r.Context()); err != nil {
		writeError(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

const shelfboxRobotsTxt = "User-agent: *\nDisallow: /api/\nDisallow: /ws/\n"

const shelfboxSecurityTxt = "Contact: mailto:security@netdev.be\n" +
	"Contact: https://github.com/jpaquay/shelfbox/security/advisories/new\n" +
	"Expires: 2027-12-25T00:00:00Z\n" +
	"Preferred-Languages: en, fr, nl\n" +
	"Canonical: https://shelfbox.netdev.be/.well-known/security.txt\n" +
	"Policy: https://github.com/jpaquay/shelfbox/blob/main/SECURITY.md\n"

var (
	localAssetAttrRe    = regexp.MustCompile(`((?:src|href)="\./)([^"?#]+)(")`)
	manifestAssetAttrRe = regexp.MustCompile(`("\./)([^"?#/]+\.[a-zA-Z0-9]+)(")`)
	jsModuleImportRe    = regexp.MustCompile(`((?:from\s+|import\s*\(\s*)(['"]))(\.\.?/[^'"?#]+\.(?:js|mjs))(['"])`)
)

func isJSAsset(name string) bool {
	ext := strings.ToLower(path.Ext(name))
	return ext == ".js" || ext == ".mjs"
}

func isClassicScriptAsset(name string) bool {
	return name == "init.js" || name == "nd-analytics.js"
}

func rewriteManifestAssetURLs(manifest string, hashes map[string]string) string {
	return manifestAssetAttrRe.ReplaceAllStringFunc(manifest, func(match string) string {
		parts := manifestAssetAttrRe.FindStringSubmatch(match)
		if len(parts) != 4 {
			return match
		}
		if h, ok := hashes[parts[2]]; ok && h != "" {
			return parts[1] + parts[2] + "?v=" + h + parts[3]
		}
		return match
	})
}

func isCompressibleAsset(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".html", ".htm", ".js", ".mjs", ".css", ".svg", ".webmanifest", ".json", ".txt", ".xml":
		return true
	default:
		return false
	}
}

func contentTypeForAsset(name string, raw []byte) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".html", ".htm":
		return "text/html; charset=utf-8"
	case ".js", ".mjs":
		return "text/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".webmanifest":
		return "application/manifest+json"
	case ".json":
		return "application/json; charset=utf-8"
	}
	if ct := mime.TypeByExtension(path.Ext(name)); ct != "" {
		return ct
	}
	return http.DetectContentType(raw)
}

func gzipBytes(raw []byte) []byte {
	if len(raw) < 256 {
		return nil
	}
	var buf bytes.Buffer
	gz, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil
	}
	if _, err := gz.Write(raw); err != nil {
		_ = gz.Close()
		return nil
	}
	if err := gz.Close(); err != nil {
		return nil
	}
	if buf.Len() >= len(raw) {
		return nil
	}
	return buf.Bytes()
}

func rewriteAssetURLs(html string, hashes map[string]string) string {
	return localAssetAttrRe.ReplaceAllStringFunc(html, func(match string) string {
		parts := localAssetAttrRe.FindStringSubmatch(match)
		if len(parts) != 4 {
			return match
		}
		if h, ok := hashes[parts[2]]; ok && h != "" {
			return parts[1] + parts[2] + "?v=" + h + parts[3]
		}
		return match
	})
}

func rewriteJSImports(assetPath, src string, hashes map[string]string) string {
	dir := path.Dir(assetPath)
	return jsModuleImportRe.ReplaceAllStringFunc(src, func(match string) string {
		parts := jsModuleImportRe.FindStringSubmatch(match)
		if len(parts) != 5 {
			return match
		}
		target := path.Clean(path.Join(dir, parts[3]))
		if h, ok := hashes[target]; ok && h != "" {
			return parts[1] + parts[3] + "?v=" + h + parts[4]
		}
		return match
	})
}

func buildStaticAssets(webFS fs.FS) (map[string]string, map[string]staticAssetEntry) {
	hashes := make(map[string]string)
	entries := make(map[string]staticAssetEntry)
	if webFS == nil {
		return hashes, entries
	}
	rawFiles := make(map[string][]byte)
	var jsPaths []string
	_ = fs.WalkDir(webFS, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if name != "." && strings.HasPrefix(path.Base(name), ".") {
				return fs.SkipDir
			}
			return nil
		}
		base := path.Base(name)
		if strings.HasPrefix(base, ".") || strings.HasSuffix(strings.ToLower(base), ".go") {
			return nil
		}
		data, rErr := fs.ReadFile(webFS, name)
		if rErr != nil {
			return nil
		}
		rawFiles[name] = data
		if isJSAsset(name) && name != "sw.js" && !isClassicScriptAsset(name) {
			jsPaths = append(jsPaths, name)
		}
		return nil
	})
	sort.Strings(jsPaths)

	// Compute a single atomic graph hash across all ES modules so cyclic imports
	// (e.g. app.js <-> views/*.js) always resolve to one canonical module URL.
	var jsGraphHash string
	if len(jsPaths) > 0 {
		h := sha256.New()
		for _, p := range jsPaths {
			_, _ = io.WriteString(h, p)
			_, _ = h.Write([]byte{0})
			_, _ = h.Write(rawFiles[p])
			_, _ = h.Write([]byte{0})
		}
		jsGraphHash = hex.EncodeToString(h.Sum(nil)[:6])
	}

	for name, data := range rawFiles {
		if name == "index.html" || name == "sw.js" || name == "manifest.webmanifest" {
			continue
		}
		if isJSAsset(name) && !isClassicScriptAsset(name) && jsGraphHash != "" {
			hashes[name] = jsGraphHash
			continue
		}
		sum := sha256.Sum256(data)
		hashes[name] = hex.EncodeToString(sum[:6])
	}

	for name, data := range rawFiles {
		served := data
		if name == "index.html" {
			served = []byte(rewriteAssetURLs(string(data), hashes))
		} else if name == "manifest.webmanifest" {
			served = []byte(rewriteManifestAssetURLs(string(data), hashes))
		} else if isJSAsset(name) && name != "sw.js" && !isClassicScriptAsset(name) {
			served = []byte(rewriteJSImports(name, string(data), hashes))
		}
		sum := sha256.Sum256(served)
		var gz []byte
		if isCompressibleAsset(name) {
			gz = gzipBytes(served)
		}
		entries[name] = staticAssetEntry{
			raw:         served,
			gzipData:    gz,
			etag:        `"` + hex.EncodeToString(sum[:16]) + `"`,
			contentType: contentTypeForAsset(name, served),
		}
	}
	return hashes, entries
}

func acceptsGzip(header string) bool {
	accepted := false
	for _, part := range strings.Split(strings.ToLower(header), ",") {
		tok := strings.TrimSpace(part)
		explicitZero := false
		if idx := strings.IndexByte(tok, ';'); idx >= 0 {
			params := strings.TrimSpace(tok[idx+1:])
			tok = strings.TrimSpace(tok[:idx])
			qRejected := false
			for _, p := range strings.Split(params, ";") {
				kv := strings.SplitN(strings.TrimSpace(p), "=", 2)
				if len(kv) == 2 && strings.TrimSpace(kv[0]) == "q" {
					q, err := strconv.ParseFloat(strings.TrimSpace(kv[1]), 64)
					if err != nil || !(q > 0 && q <= 1) {
						if err == nil && q == 0 {
							explicitZero = true
						}
						qRejected = true
						break
					}
				}
			}
			if qRejected {
				if tok == "gzip" && explicitZero {
					return false
				}
				continue
			}
		}
		if tok == "gzip" {
			accepted = true
		}
	}
	return accepted
}

func serveStaticEntry(w http.ResponseWriter, r *http.Request, ent staticAssetEntry, cacheControl string) {
	h := w.Header()
	h.Set("Content-Type", ent.contentType)
	h.Set("ETag", ent.etag)
	h.Set("Cache-Control", cacheControl)
	if len(ent.gzipData) > 0 {
		h.Add("Vary", "Accept-Encoding")
	}
	if ifNoneMatchMatches(r.Header.Get("If-None-Match"), ent.etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if len(ent.gzipData) > 0 && acceptsGzip(r.Header.Get("Accept-Encoding")) {
		h.Set("Content-Encoding", "gzip")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(ent.gzipData)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(ent.raw)
}

func (s *Server) handleRobotsTxt(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, shelfboxRobotsTxt)
}

func (s *Server) handleSecurityTxt(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, shelfboxSecurityTxt)
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	normPath := path.Clean("/" + strings.ReplaceAll(r.URL.Path, `\`, `/`))
	if normPath == "/api" || strings.HasPrefix(normPath, "/api/") || normPath == "/ws" || strings.HasPrefix(normPath, "/ws/") {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if s == nil || s.WebFS == nil {
		writeError(w, http.StatusNotFound, "ui not found")
		return
	}
	cleanPath := strings.TrimPrefix(normPath, "/")
	if cleanPath == "" || cleanPath == "." {
		cleanPath = "index.html"
	}
	for _, seg := range strings.Split(cleanPath, "/") {
		if strings.HasPrefix(seg, ".") {
			http.NotFound(w, r)
			return
		}
	}
	if strings.HasSuffix(strings.ToLower(path.Base(cleanPath)), ".go") {
		http.NotFound(w, r)
		return
	}

	serveIndex := func() {
		if ent, ok := s.staticAssets["index.html"]; ok {
			serveStaticEntry(w, r, ent, "no-cache")
			return
		}
		indexBytes, err := fs.ReadFile(s.WebFS, "index.html")
		if err != nil {
			writeError(w, http.StatusNotFound, "ui not found")
			return
		}
		rendered := rewriteAssetURLs(string(indexBytes), s.assetHashes)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, rendered)
	}

	if cleanPath == "index.html" {
		serveIndex()
		return
	}

	// Serve exact embedded file if present; never fall back to index.html for missing static assets.
	if ent, ok := s.staticAssets[cleanPath]; ok {
		cacheControl := "public, max-age=300, stale-while-revalidate=600"
		if cleanPath == "sw.js" || cleanPath == "manifest.webmanifest" {
			cacheControl = "no-cache"
		} else if expected, hasHash := s.assetHashes[cleanPath]; hasHash && expected != "" && r.URL.Query().Get("v") == expected {
			cacheControl = "public, max-age=31536000, immutable"
		}
		serveStaticEntry(w, r, ent, cacheControl)
		return
	}
	if f, err := s.WebFS.Open(cleanPath); err == nil {
		info, statErr := f.Stat()
		_ = f.Close()
		if statErr != nil || info.IsDir() {
			http.NotFound(w, r)
			return
		}
		if cleanPath == "sw.js" || cleanPath == "manifest.webmanifest" {
			w.Header().Set("Cache-Control", "no-cache")
		} else if expected, ok := s.assetHashes[cleanPath]; ok && expected != "" && r.URL.Query().Get("v") == expected {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "public, max-age=300, stale-while-revalidate=600")
		}
		http.FileServerFS(s.WebFS).ServeHTTP(w, r)
		return
	}
	switch strings.ToLower(path.Ext(cleanPath)) {
	case ".js", ".mjs", ".css", ".svg", ".png", ".jpg", ".jpeg", ".webp", ".ico", ".map", ".json", ".txt", ".xml", ".html", ".htm", ".yml", ".yaml", ".toml", ".env":
		http.NotFound(w, r)
		return
	}

	serveIndex()
}

var allowedGeminiModels = map[string]bool{
	"gemini-4-helium":       true,
	"gemini-4-neon":         true,
	"gemini-4-hydrogen":     true,
	"gemini-4-carbon":       true,
	"gemini-3.8-flash":      true,
	"gemini-3.5-flash-lite": true,
}

func (s *Server) isAllowedModel(model string) bool {
	model = strings.TrimSpace(model)
	if model == "" {
		return false
	}
	if allowedGeminiModels[model] {
		return true
	}
	if model == strings.TrimSpace(s.Cfg.VisionModel) || model == strings.TrimSpace(s.Cfg.SummaryModel) {
		return true
	}
	return false
}

func (s *Server) resolveGeminiConfigStatus(ctx context.Context) (apiKey, source, visionModel, summaryModel, prefLang string, keyUnreadable bool) {
	if s == nil {
		return
	}
	if s.Cfg.AllowServerGeminiKey {
		if envKey := strings.TrimSpace(s.Cfg.GeminiAPIKey); envKey != "" {
			apiKey = envKey
			source = "env"
		} else if s.ServerTarget.IsVertex() {
			source = "vertex"
		}
	} else if s.ServerTarget.IsVertex() && (strings.EqualFold(strings.TrimSpace(s.Cfg.AIBackend), "vertex") || strings.EqualFold(strings.TrimSpace(s.Cfg.AIBackend), "vertexai")) {
		source = "vertex"
	}
	visionModel = s.Cfg.VisionModel
	summaryModel = s.Cfg.SummaryModel
	if s.Store == nil {
		return
	}
	if dbKey, err := s.Store.GetSetting(ctx, "gemini_api_key"); err == nil && strings.TrimSpace(dbKey) != "" {
		source = "settings"
		apiKey = ""
		if plain, dErr := s.decryptUserAPIKey(ctx, dbKey); dErr == nil && strings.TrimSpace(plain) != "" {
			apiKey = strings.TrimSpace(plain)
			if crypto.NeedsReencrypt(dbKey) {
				if upgraded, eErr := s.encryptUserAPIKey(ctx, apiKey); eErr == nil && upgraded != "" && upgraded != dbKey {
					_ = s.Store.SetSetting(ctx, settingGeminiKey, upgraded)
				}
			}
		} else {
			keyUnreadable = true
		}
	}
	if m, err := s.Store.GetSetting(ctx, "vision_model"); err == nil && s.isAllowedModel(m) {
		visionModel = strings.TrimSpace(m)
	}
	if m, err := s.Store.GetSetting(ctx, "summary_model"); err == nil && s.isAllowedModel(m) {
		summaryModel = strings.TrimSpace(m)
	}
	if lang, err := s.Store.GetSetting(ctx, "preferred_language"); err == nil {
		prefLang = strings.TrimSpace(lang)
	}
	return
}

func (s *Server) resolveGeminiConfig(ctx context.Context) (apiKey, source, visionModel, summaryModel, prefLang string) {
	apiKey, source, visionModel, summaryModel, prefLang, _ = s.resolveGeminiConfigStatus(ctx)
	return
}

const revocationCacheTTL = 5 * time.Second

func (s *Server) revocationLock(uid string) *sync.Mutex {
	h := fnv.New32a()
	_, _ = h.Write([]byte(uid))
	return &s.revocationStripes[h.Sum32()%uint32(len(s.revocationStripes))]
}

func (s *Server) invalidateRevocationCache(uid string) {
	if s == nil || uid == "" {
		return
	}
	s.revocationCacheMu.Lock()
	s.revocationEpoch++
	delete(s.revocationCache, uid)
	s.revocationCacheMu.Unlock()
}

func (s *Server) getSessionRevokedAfter(ctx context.Context, uid string) (int64, error) {
	if s == nil || s.Store == nil || uid == "" {
		return 0, nil
	}
	now := time.Now()
	s.revocationCacheMu.RLock()
	if ent, ok := s.revocationCache[uid]; ok && now.Before(ent.expiresAt) {
		s.revocationCacheMu.RUnlock()
		return ent.revokedAfter, nil
	}
	startEpoch := s.revocationEpoch
	s.revocationCacheMu.RUnlock()

	raw, err := s.Store.GetSetting(db.WithUserID(ctx, uid), settingSessionRevokedAfter)
	if err != nil {
		return 0, err
	}
	var revokedAfter int64
	if strings.TrimSpace(raw) != "" {
		parsed, pErr := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if pErr != nil {
			return 0, pErr
		}
		if parsed < 0 {
			return 0, fmt.Errorf("corrupt %s value", settingSessionRevokedAfter)
		}
		if parsed > 0 {
			revokedAfter = parsed
		}
	}

	s.revocationCacheMu.Lock()
	// Skip caching if an invalidation ran while GetSetting was in flight so a stale
	// pre-logout read can never overwrite or re-populate the cache after logout.
	if s.revocationEpoch == startEpoch {
		if s.revocationCache == nil {
			s.revocationCache = make(map[string]revocationCacheEntry)
		}
		if len(s.revocationCache) >= 1024 {
			for k, v := range s.revocationCache {
				if !now.Before(v.expiresAt) {
					delete(s.revocationCache, k)
				}
			}
			if len(s.revocationCache) >= 1024 {
				s.revocationCache = make(map[string]revocationCacheEntry)
			}
		}
		s.revocationCache[uid] = revocationCacheEntry{
			revokedAfter: revokedAfter,
			expiresAt:    now.Add(revocationCacheTTL),
		}
	}
	s.revocationCacheMu.Unlock()
	return revokedAfter, nil
}

func (s *Server) isSessionRevoked(ctx context.Context, uid string, issuedAtNano int64) bool {
	revokedAfter, err := s.getSessionRevokedAfter(ctx, uid)
	if err != nil {
		log.Printf("session revocation lookup failed (uid=%s): %v", uid, err)
		return true
	}
	if revokedAfter <= 0 {
		return false
	}
	return issuedAtNano < revokedAfter
}

func (s *Server) isIDTokenRevoked(ctx context.Context, user *auth.User) bool {
	if user == nil || user.UID == "" {
		return true
	}
	revokedAfter, err := s.getSessionRevokedAfter(ctx, user.UID)
	if err != nil {
		log.Printf("id_token revocation lookup failed (uid=%s): %v", user.UID, err)
		return true
	}
	if revokedAfter <= 0 {
		return false
	}
	if user.IssuedAt <= 0 {
		return true
	}
	const maxSafeIatSec = (math.MaxInt64 - 999_999_999) / 1_000_000_000
	var issuedAtEnd int64
	if user.IssuedAt > maxSafeIatSec {
		issuedAtEnd = math.MaxInt64
	} else {
		issuedAtEnd = user.IssuedAt*1_000_000_000 + 999_999_999
	}
	return issuedAtEnd < revokedAfter
}

func isFirebaseAuthMode(mode string) bool {
	return strings.EqualFold(strings.TrimSpace(mode), "firebase")
}

func isFirestoreBackend(backend string) bool {
	return strings.EqualFold(strings.TrimSpace(backend), "firestore")
}

func isHTTPSURL(raw string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(raw)), "https://")
}

func (s *Server) csrfOriginGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cleanPath := path.Clean("/" + strings.ReplaceAll(r.URL.Path, `\`, `/`))
		if isFirebaseAuthMode(s.Cfg.AuthMode) {
			checkCSRF := false
			if cleanPath == "/api" || strings.HasPrefix(cleanPath, "/api/") {
				switch r.Method {
				case http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch:
					checkCSRF = true
				}
			} else if cleanPath == "/ws" || strings.HasPrefix(cleanPath, "/ws/") {
				checkCSRF = true
			}
			if checkCSRF {
				bearerAuthed := false
				if fb, present := auth.AuthFromBearerFromContext(r.Context()); present {
					bearerAuthed = fb
				} else if s.Auth != nil {
					if _, fromBearer, ok := s.Auth.UserFromRequestWithSource(r); ok && fromBearer {
						bearerAuthed = true
					}
				}
				if !bearerAuthed && !s.isTrustedOrigin(r) {
					writeCodeError(w, http.StatusForbidden, "CSRF_ORIGIN_REJECTED", "untrusted request origin")
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

func sanitizeOriginPatterns(publicBaseURL string, raw []string) []string {
	seen := make(map[string]struct{})
	var out []string
	addHost := func(h string) {
		clean := strings.ToLower(strings.TrimSpace(h))
		if clean == "" || strings.Contains(clean, "*") {
			return
		}
		if strings.Contains(clean, "://") {
			u, err := url.Parse(clean)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.Opaque != "" ||
				(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
				return
			}
			clean = strings.ToLower(u.Host)
		}
		if strings.ContainsAny(clean, " /\\?#@;,'\"`%<>{}|^()") || strings.IndexFunc(clean, func(r rune) bool { return r <= 0x20 || (r >= 0x7f && r <= 0x9f) }) >= 0 {
			return
		}
		u, err := url.Parse("https://" + clean)
		if err != nil || u.Host != clean || u.Hostname() == "" || u.User != nil || u.Opaque != "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
			return
		}
		if port := u.Port(); port != "" {
			p, pErr := strconv.Atoi(port)
			if pErr != nil || p < 1 || p > 65535 || strconv.Itoa(p) != port {
				return
			}
		}
		if _, ok := seen[clean]; ok {
			return
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	if publicBaseURL != "" {
		addHost(publicBaseURL)
	}
	for _, pat := range raw {
		addHost(pat)
	}
	return out
}

func (s *Server) isTrustedOrigin(r *http.Request) bool {
	if s == nil || r == nil {
		return false
	}
	originVals := r.Header.Values("Origin")
	if len(originVals) > 1 || len(r.Header.Values("Sec-Fetch-Site")) > 1 {
		return false
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	secFetchSite := strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))
	if len(originVals) == 1 && origin == "" {
		return false
	}
	if origin == "" {
		return strings.EqualFold(secFetchSite, "same-origin")
	}
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Hostname() == "" ||
		u.User != nil || u.Opaque != "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	if (isHTTPSURL(s.Cfg.PublicBaseURL) || auth.IsRequestHTTPS(r)) && u.Scheme != "https" {
		return false
	}
	allowedPatterns := sanitizeOriginPatterns(s.Cfg.PublicBaseURL, s.Cfg.AllowedOrigins)
	if len(allowedPatterns) == 0 {
		return strings.EqualFold(u.Host, r.Host)
	}
	for _, allowed := range allowedPatterns {
		if strings.EqualFold(u.Host, allowed) {
			return true
		}
	}
	return false
}

func (s *Server) contentSecurityPolicy() string {
	var connectWS strings.Builder
	for _, host := range sanitizeOriginPatterns(s.Cfg.PublicBaseURL, s.Cfg.AllowedOrigins) {
		connectWS.WriteString(" wss://")
		connectWS.WriteString(host)
		if !isHTTPSURL(s.Cfg.PublicBaseURL) {
			connectWS.WriteString(" ws://")
			connectWS.WriteString(host)
		}
	}
	return "default-src 'self'; " +
		"script-src 'self' https://www.gstatic.com https://apis.google.com https://www.googletagmanager.com; " +
		"style-src-elem 'self'; " +
		"style-src-attr 'none'; " +
		"img-src 'self' data: blob: https://books.google.com https://books.googleusercontent.com https://*.googleusercontent.com https://*.ggpht.com https://covers.openlibrary.org https://*.mzstatic.com https://upload.wikimedia.org https://www.google-analytics.com https://*.google-analytics.com https://*.googletagmanager.com; " +
		"media-src 'self' blob:; " +
		"worker-src 'self'; " +
		"connect-src 'self'" + connectWS.String() + " https://identitytoolkit.googleapis.com https://securetoken.googleapis.com https://www.googleapis.com https://*.firebaseio.com https://*.firebaseapp.com https://www.google-analytics.com https://*.google-analytics.com https://analytics.google.com https://*.analytics.google.com https://*.googletagmanager.com; " +
		"frame-src 'self' https://*.firebaseapp.com https://accounts.google.com; " +
		"object-src 'none'; " +
		"base-uri 'self'; " +
		"form-action 'self'; " +
		"frame-ancestors 'none'; " +
		"upgrade-insecure-requests"
}

func securityHeaders(csp string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		h.Set("Cross-Origin-Opener-Policy", "same-origin-allow-popups")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Permissions-Policy", "camera=(self), microphone=(self), geolocation=(), payment=(), usb=(), interest-cohort=()")
		h.Set("Content-Security-Policy", csp)
		if auth.IsRequestHTTPS(r) {
			h.Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains; preload")
		}
		normPath := path.Clean("/" + strings.ReplaceAll(r.URL.Path, `\`, `/`))
		if normPath == "/api" || strings.HasPrefix(normPath, "/api/") || normPath == "/ws" || strings.HasPrefix(normPath, "/ws/") {
			h.Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": crypto.RedactSecrets(msg)})
}

func writeStoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, db.ErrUnauthorized):
		writeError(w, http.StatusUnauthorized, err.Error())
	case errors.Is(err, db.ErrNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, db.ErrConflict):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, db.ErrInvalid):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, db.ErrUnsupported):
		writeError(w, http.StatusNotImplemented, err.Error())
	default:
		log.Printf("store error: %s", crypto.RedactSecrets(err.Error()))
		writeError(w, http.StatusInternalServerError, "internal server error")
	}
}

func decodeJSON(r *http.Request, dst any) error {
	if r == nil || r.Body == nil {
		return io.EOF
	}
	body := http.MaxBytesReader(nil, r.Body, 512<<10)
	dec := json.NewDecoder(body)
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return err
		}
		return errors.New("unexpected trailing JSON data")
	}
	return nil
}

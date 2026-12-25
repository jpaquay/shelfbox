package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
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
	mux                   *http.ServeMux

	userQuotaMu     sync.Mutex
	userQuotaLocks  map[string]*sync.Mutex
	quotaMu         sync.Mutex
	inFlightStarter map[string]int
	inFlightDaily   map[string]int

	recentScanMu sync.Mutex
	recentScans  map[string]recentScanEntry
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
	if cfg.AuthMode == "firebase" && cfg.FirebaseProjectID != "" {
		verifier = auth.NewFirebaseVerifier(cfg.FirebaseProjectID)
	}
	authMgr := auth.NewSessionManager(cfg.AuthMode, cfg.SessionSecret, verifier)
	if strings.HasPrefix(strings.ToLower(cfg.PublicBaseURL), "https://") {
		authMgr.ForceSecureCookie = true
	}

	vaultReq := cfg.AuthMode == "firebase" || cfg.StorageBackend == "firestore"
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

	dailySummaryCap := cfg.ServerDailyEnrichCap
	if dailySummaryCap <= 0 {
		dailySummaryCap = config.DefaultServerDailyEnrichCap
	}
	dailyGroundingCap := cfg.ServerDailyGroundingCap
	if dailyGroundingCap <= 0 {
		dailyGroundingCap = config.DefaultServerDailyGroundingCap
	}
	var serverTarget aiclient.Target
	if cfg.AllowServerGeminiKey || strings.EqualFold(strings.TrimSpace(cfg.AIBackend), "vertex") || strings.EqualFold(strings.TrimSpace(cfg.AIBackend), "vertexai") || strings.TrimSpace(cfg.VertexProjectID) != "" {
		if resolved, tErr := aiclient.ResolveServer(cfg.AIBackend, cfg.GeminiAPIKey, cfg.VertexProjectID, cfg.VertexLocation); tErr == nil {
			serverTarget = resolved
		}
	}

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
		DailyScanLimiter:      newUserRateLimiter(cfg.ServerDailyScanCap, 24*time.Hour),
		DailyVoiceLimiter:     newUserRateLimiter(cfg.ServerDailyVoiceCap, 24*time.Hour),
		DailyQuickScanLimiter: newUserRateLimiter(cfg.ServerDailyQuickScanCap, 24*time.Hour),
		DailySummaryLimiter:   newUserRateLimiter(dailySummaryCap, 24*time.Hour),
		DailyGroundingLimiter: newUserRateLimiter(dailyGroundingCap, 24*time.Hour),
		IPBurstLimiter:        newUserRateLimiter(20, time.Hour),
		QuickIPBurstLimiter:   newUserRateLimiter(120, time.Hour),
		AuthLimiter:           newUserRateLimiter(30, time.Hour),
		WebFS:                 webFS,
		assetHashes:           computeAssetHashes(webFS),
		mux:                   http.NewServeMux(),
		userQuotaLocks:        make(map[string]*sync.Mutex),
		inFlightStarter:       make(map[string]int),
		inFlightDaily:         make(map[string]int),
		recentScans:           make(map[string]recentScanEntry),
	}
	if authMgr != nil && store != nil {
		authMgr.IsSessionRevoked = func(ctx context.Context, uid string, issuedAtNano int64) bool {
			raw, err := store.GetSetting(db.WithUserID(ctx, uid), settingSessionRevokedAfter)
			if err != nil || strings.TrimSpace(raw) == "" {
				return false
			}
			revokedAfter, pErr := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
			if pErr != nil || revokedAfter <= 0 {
				return false
			}
			return issuedAtNano < revokedAfter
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
			s.Enrich.GeminiSummary.OnSearchQueries = func(_ context.Context, count int) {
				if s.DailyGroundingLimiter == nil || count <= 0 {
					return
				}
				for i := 0; i < count; i++ {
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
				if st, _ := s.Store.GetSetting(ctx, settingGeminiKeyStatus); st == "invalid" {
					return "", summaryModel
				}
				return apiKey, summaryModel
			}
			if s.Cfg.AuthMode == "firebase" {
				if !auth.IsEmailVerified(ctx) {
					return "", summaryModel
				}
				uid := db.UserIDFromContext(ctx)
				if s.SummaryLimiter != nil && !s.SummaryLimiter.Allow("summary:"+uid) {
					return "", summaryModel
				}
				if s.DailySummaryLimiter != nil && !s.DailySummaryLimiter.Allow("global:summary") {
					return "", summaryModel
				}
			}
			return apiKey, summaryModel
		}
		s.Enrich.ResolveGeminiTarget = func(ctx context.Context) (aiclient.Target, string) {
			apiKey, source, _, summaryModel, _ := s.resolveGeminiConfig(ctx)
			if source == "settings" {
				if strings.TrimSpace(apiKey) == "" {
					return aiclient.Target{}, summaryModel
				}
				if st, _ := s.Store.GetSetting(ctx, settingGeminiKeyStatus); st == "invalid" {
					return aiclient.Target{}, summaryModel
				}
				return aiclient.ForAPIKey(apiKey), summaryModel
			}
			if !s.ServerTarget.IsConfigured() {
				return aiclient.Target{}, summaryModel
			}
			if s.Cfg.AuthMode == "firebase" {
				if !auth.IsEmailVerified(ctx) {
					return aiclient.Target{}, summaryModel
				}
				uid := db.UserIDFromContext(ctx)
				if s.SummaryLimiter != nil && !s.SummaryLimiter.Allow("summary:"+uid) {
					return aiclient.Target{}, summaryModel
				}
				if s.DailySummaryLimiter != nil && !s.DailySummaryLimiter.Allow("global:summary") {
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
			return apiKey, source == "env"
		},
		ResolveTarget: func(ctx context.Context) (aiclient.Target, bool) {
			apiKey, source, _, _, _ := s.resolveGeminiConfig(ctx)
			if source == "settings" && strings.TrimSpace(apiKey) != "" {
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
	}, store)
	s.registerRoutes()
	return s, vaultErr
}

func (s *Server) Handler() http.Handler {
	h := s.csrfOriginGuard(s.mux)
	if s.Auth != nil {
		h = s.Auth.Middleware(h)
	}
	return securityHeaders(h)
}

func (s *Server) registerRoutes() {
	// Health & Security Metadata
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
	s.mux.HandleFunc("GET /livez", s.handleHealthz)
	s.mux.HandleFunc("GET /readyz", s.handleReadyz)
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
	if err := s.Store.Ping(r.Context()); err != nil {
		writeError(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

const shelfboxSecurityTxt = "Contact: mailto:security@netdev.be\n" +
	"Contact: https://github.com/jpaquay/shelfbox/security/advisories/new\n" +
	"Expires: 2027-12-25T00:00:00Z\n" +
	"Preferred-Languages: en, fr, nl\n" +
	"Canonical: https://shelfbox.netdev.be/.well-known/security.txt\n" +
	"Policy: https://github.com/jpaquay/shelfbox/blob/main/SECURITY.md\n"

var localAssetAttrRe = regexp.MustCompile(`((?:src|href)="\./)([^"?#]+)(")`)

func computeAssetHashes(webFS fs.FS) map[string]string {
	hashes := make(map[string]string)
	if webFS == nil {
		return hashes
	}
	_ = fs.WalkDir(webFS, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || name == "index.html" || name == "sw.js" || name == "manifest.webmanifest" {
			return nil
		}
		data, rErr := fs.ReadFile(webFS, name)
		if rErr != nil {
			return nil
		}
		sum := sha256.Sum256(data)
		hashes[name] = hex.EncodeToString(sum[:6])
		return nil
	})
	return hashes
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

func (s *Server) handleSecurityTxt(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, shelfboxSecurityTxt)
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	cleanPath := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
	if cleanPath == "" || cleanPath == "." {
		cleanPath = "index.html"
	}

	serveIndex := func() {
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
	if f, err := s.WebFS.Open(cleanPath); err == nil {
		_ = f.Close()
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
	case ".js", ".mjs", ".css", ".svg", ".png", ".jpg", ".jpeg", ".webp", ".ico", ".map", ".json":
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
	visionModel = s.Cfg.VisionModel
	if m, err := s.Store.GetSetting(ctx, "vision_model"); err == nil && s.isAllowedModel(m) {
		visionModel = strings.TrimSpace(m)
	}
	summaryModel = s.Cfg.SummaryModel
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

func (s *Server) csrfOriginGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cleanPath := path.Clean("/" + r.URL.Path)
		if s.Cfg.AuthMode == "firebase" && strings.HasPrefix(cleanPath, "/api/") {
			switch r.Method {
			case http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch:
				bearerAuthed := false
				if s.Auth != nil {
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
			if u, err := url.Parse(clean); err == nil && u.Host != "" {
				clean = strings.ToLower(u.Host)
			} else {
				return
			}
		}
		if strings.ContainsAny(clean, " /\\?#@") {
			return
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
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "same-origin") {
		return true
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return false
	}
	if strings.HasPrefix(strings.ToLower(s.Cfg.PublicBaseURL), "https://") && u.Scheme != "https" {
		hn := strings.ToLower(u.Hostname())
		if hn != "localhost" && hn != "127.0.0.1" {
			return false
		}
	}
	if strings.EqualFold(u.Host, r.Host) {
		return true
	}
	for _, allowed := range sanitizeOriginPatterns(s.Cfg.PublicBaseURL, s.Cfg.AllowedOrigins) {
		if strings.EqualFold(u.Host, allowed) {
			return true
		}
	}
	return false
}

const shelfboxCSP = "default-src 'self'; " +
	"script-src 'self' https://www.gstatic.com https://apis.google.com https://www.googletagmanager.com blob:; " +
	"style-src-elem 'self' https://fonts.googleapis.com; " +
	"style-src-attr 'unsafe-inline'; " +
	"img-src 'self' data: blob: https: https://www.google-analytics.com https://*.google-analytics.com https://*.googletagmanager.com; " +
	"media-src 'self' blob:; " +
	"worker-src 'self' blob:; " +
	"connect-src 'self' wss: https://identitytoolkit.googleapis.com https://securetoken.googleapis.com https://www.googleapis.com https://*.firebaseio.com https://*.firebaseapp.com https://www.google-analytics.com https://*.google-analytics.com https://analytics.google.com https://*.analytics.google.com https://*.googletagmanager.com; " +
	"frame-src 'self' https://*.firebaseapp.com https://accounts.google.com; " +
	"object-src 'none'; " +
	"base-uri 'self'; " +
	"form-action 'self'; " +
	"frame-ancestors 'none'; " +
	"upgrade-insecure-requests"

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		h.Set("Cross-Origin-Opener-Policy", "same-origin-allow-popups")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Permissions-Policy", "camera=(self), microphone=(self), geolocation=(), payment=(), usb=(), interest-cohort=()")
		h.Set("Content-Security-Policy", shelfboxCSP)
		if auth.IsRequestHTTPS(r) {
			h.Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains; preload")
		}
		if strings.HasPrefix(path.Clean("/"+r.URL.Path), "/api/") {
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
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

func decodeJSON(r *http.Request, dst any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 2<<20))
	return dec.Decode(dst)
}

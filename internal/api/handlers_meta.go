package api

import (
	"context"
	"crypto/subtle"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jpaquay/shelfbox/internal/auth"
	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/crypto"
	"github.com/jpaquay/shelfbox/internal/db"
	"github.com/jpaquay/shelfbox/internal/enrich"
	"github.com/jpaquay/shelfbox/internal/vision"
)

const (
	maxLocationNameLen = 200
	maxExportItems     = 100_000
)

var preferredLangRe = regexp.MustCompile(`^[a-z]{2,3}(-[a-z0-9]{2,8})*$`)

func rateLimitKeyForRequest(r *http.Request) string {
	keyID := db.UserIDFromContext(r.Context())
	if keyID == "" || keyID == db.DefaultUserID {
		keyID = "ip:" + clientIPFromRequest(r)
	}
	return keyID
}

func (s *Server) blobBackend() string {
	if strings.TrimSpace(s.Cfg.GCSBucket) != "" {
		return "gcs"
	}
	return "local"
}

func (s *Server) handleGetStats(w http.ResponseWriter, r *http.Request) {
	st, err := s.Store.GetStats(r.Context())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		db.Stats
		StorageBackend string `json:"storage_backend"`
		BlobBackend    string `json:"blob_backend"`
	}{
		Stats:          st,
		StorageBackend: s.Store.Backend(),
		BlobBackend:    s.blobBackend(),
	})
}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	apiKey, source, visionModel, summaryModel, prefLang := s.resolveGeminiConfig(r.Context())
	quota := s.getQuotaStatus(r.Context())
	hasAI := apiKey != "" || (source == "vertex" && s.ServerTarget.IsVertex())
	defaultMode := s.Cfg.EffectiveDefaultScanMode()
	modeOrder := []string{config.ScanModeSingleShelf, config.ScanModeFullShelf}
	if defaultMode == config.ScanModeFullShelf {
		modeOrder = []string{config.ScanModeFullShelf, config.ScanModeSingleShelf}
	}
	scanModes := make([]map[string]any, 0, len(modeOrder))
	for _, m := range modeOrder {
		scanModes = append(scanModes, map[string]any{
			"id":         m,
			"max_dim":    s.Cfg.EffectiveScanMaxDim(m),
			"resolution": s.Cfg.EffectiveVisionResolution(m),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"has_api_key":        hasAI,
		"api_key_source":     source,
		"ai_backend":         source,
		"vision_model":       visionModel,
		"summary_model":      summaryModel,
		"preferred_language": prefLang,
		"storage_backend":    s.Store.Backend(),
		"blob_backend":       s.blobBackend(),
		"quota":              quota,
		"scan_config": map[string]any{
			"default_mode":           defaultMode,
			"poll_interval_ms":       s.Cfg.EffectiveScanPollIntervalMs(),
			"quick_identify_max_dim": s.Cfg.EffectiveScanMaxDimQuickIdentify(),
			"cover_max_dim":          s.Cfg.EffectiveScanMaxDimCover(),
			"modes":                  scanModes,
		},
	})
}

func (s *Server) handlePutSettings(w http.ResponseWriter, r *http.Request) {
	var body struct {
		GeminiAPIKey      *string `json:"gemini_api_key"`
		VisionModel       *string `json:"vision_model"`
		SummaryModel      *string `json:"summary_model"`
		PreferredLanguage *string `json:"preferred_language"`
		VerifyKey         *bool   `json:"verify_key"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if body.VisionModel != nil {
		vm := strings.TrimSpace(*body.VisionModel)
		if vm != "" && !s.isAllowedModel(vm) {
			writeCodeError(w, http.StatusBadRequest, "INVALID_MODEL", "unsupported vision_model")
			return
		}
	}
	if body.SummaryModel != nil {
		sm := strings.TrimSpace(*body.SummaryModel)
		if sm != "" && !s.isAllowedModel(sm) {
			writeCodeError(w, http.StatusBadRequest, "INVALID_MODEL", "unsupported summary_model")
			return
		}
	}
	if body.PreferredLanguage != nil {
		lang := strings.ToLower(strings.TrimSpace(*body.PreferredLanguage))
		if lang != "" && (len(lang) > 16 || !preferredLangRe.MatchString(lang)) {
			writeCodeError(w, http.StatusBadRequest, "INVALID_LANGUAGE", "invalid preferred_language")
			return
		}
	}
	var autoVisionModel string
	if body.GeminiAPIKey != nil {
		rawKey := strings.TrimSpace(*body.GeminiAPIKey)
		if rawKey != "" {
			if err := crypto.ValidateGeminiKeyFormat(rawKey); err != nil {
				writeCodeError(w, http.StatusBadRequest, "INVALID_KEY_FORMAT", err.Error())
				return
			}
			tier := ""
			if body.VerifyKey == nil || *body.VerifyKey {
				if s.KeyTestLimiter != nil {
					keyID := db.UserIDFromContext(r.Context())
					if keyID == "" || keyID == db.DefaultUserID {
						keyID = "ip:" + clientIPFromRequest(r)
					}
					if !s.KeyTestLimiter.Allow("testkey:" + keyID) {
						writeCodeError(w, http.StatusTooManyRequests, "RATE_LIMITED", "Too many API key verification attempts. Please wait before trying again.")
						return
					}
				}
				probe := vision.ProbeGeminiAPIKey(r.Context(), rawKey, s.ProbeBaseURL)
				if !probe.Valid {
					writeCodeError(w, http.StatusBadRequest, probe.Code, probe.Message)
					return
				}
				tier = probe.Tier
				if tier == "free" && (body.VisionModel == nil || strings.TrimSpace(*body.VisionModel) == "" || strings.TrimSpace(*body.VisionModel) == "gemini-4-neon") {
					autoVisionModel = "gemini-4-helium"
				}
			}
			encKey, encErr := s.encryptUserAPIKey(r.Context(), rawKey)
			if encErr != nil {
				writeError(w, http.StatusInternalServerError, "failed to secure API key")
				return
			}
			uid := db.UserIDFromContext(r.Context())
			if uid == "" {
				uid = db.DefaultUserID
			}
			uidMu := s.userQuotaLock(uid)
			uidMu.Lock()
			prevKey, prevKeyErr := s.Store.GetSetting(r.Context(), settingGeminiKey)
			prevFP, prevFPErr := s.Store.GetSetting(r.Context(), settingGeminiFingerprint)
			prevStatus, prevStatusErr := s.Store.GetSetting(r.Context(), settingGeminiKeyStatus)
			prevTier, prevTierErr := s.Store.GetSetting(r.Context(), settingGeminiTier)
			rollback := func(written int) {
				rbCtx, cancelRB := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
				defer cancelRB()
				if written >= 4 && prevTierErr == nil {
					_ = s.Store.SetSetting(rbCtx, settingGeminiTier, prevTier)
				}
				if written >= 3 && prevStatusErr == nil {
					_ = s.Store.SetSetting(rbCtx, settingGeminiKeyStatus, prevStatus)
				}
				if written >= 2 && prevFPErr == nil {
					_ = s.Store.SetSetting(rbCtx, settingGeminiFingerprint, prevFP)
				}
				if written >= 1 && prevKeyErr == nil {
					_ = s.Store.SetSetting(rbCtx, settingGeminiKey, prevKey)
				}
			}
			if err := s.Store.SetSetting(r.Context(), settingGeminiKey, encKey); err != nil {
				uidMu.Unlock()
				writeStoreError(w, err)
				return
			}
			if err := s.Store.SetSetting(r.Context(), settingGeminiFingerprint, crypto.Fingerprint(rawKey)); err != nil {
				rollback(1)
				uidMu.Unlock()
				writeStoreError(w, err)
				return
			}
			if err := s.Store.SetSetting(r.Context(), settingGeminiKeyStatus, "valid"); err != nil {
				rollback(2)
				uidMu.Unlock()
				writeStoreError(w, err)
				return
			}
			// Always overwrite gemini_key_tier (clearing to "" when unverified) so stale
			// tier metadata from a previous key never persists across key rotation.
			if err := s.Store.SetSetting(r.Context(), settingGeminiTier, tier); err != nil {
				rollback(3)
				uidMu.Unlock()
				writeStoreError(w, err)
				return
			}
			uidMu.Unlock()
		}
	}
	if autoVisionModel != "" {
		if err := s.Store.SetSetting(r.Context(), settingVisionModel, autoVisionModel); err != nil {
			writeStoreError(w, err)
			return
		}
	} else if body.VisionModel != nil {
		if err := s.Store.SetSetting(r.Context(), settingVisionModel, strings.TrimSpace(*body.VisionModel)); err != nil {
			writeStoreError(w, err)
			return
		}
	}
	if body.SummaryModel != nil {
		if err := s.Store.SetSetting(r.Context(), settingSummaryModel, strings.TrimSpace(*body.SummaryModel)); err != nil {
			writeStoreError(w, err)
			return
		}
	}
	if body.PreferredLanguage != nil {
		if err := s.Store.SetSetting(r.Context(), settingPreferredLanguage, strings.ToLower(strings.TrimSpace(*body.PreferredLanguage))); err != nil {
			writeStoreError(w, err)
			return
		}
	}
	s.handleGetSettings(w, r)
}

func (s *Server) handleTestAPIKey(w http.ResponseWriter, r *http.Request) {
	if s.KeyTestLimiter != nil {
		keyID := db.UserIDFromContext(r.Context())
		if keyID == "" || keyID == db.DefaultUserID {
			keyID = "ip:" + clientIPFromRequest(r)
		}
		if !s.KeyTestLimiter.Allow("testkey:" + keyID) {
			writeCodeError(w, http.StatusTooManyRequests, "RATE_LIMITED", "Too many API key test attempts. Please wait before trying again.")
			return
		}
	}
	var body struct {
		GeminiAPIKey string `json:"gemini_api_key"`
		UseSaved     bool   `json:"use_saved"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	key := strings.TrimSpace(body.GeminiAPIKey)
	usingSaved := false
	if key == "" && body.UseSaved {
		savedKey, source, _, _, _, keyUnreadable := s.resolveGeminiConfigStatus(r.Context())
		if keyUnreadable {
			writeCodeError(w, http.StatusPreconditionRequired, "USER_KEY_UNREADABLE", "Your saved Gemini API key could not be decrypted. Please re-enter or remove it in Settings.")
			return
		}
		if source == "settings" && savedKey != "" {
			key = savedKey
			usingSaved = true
		}
	}
	if key == "" {
		writeCodeError(w, http.StatusBadRequest, "MISSING_KEY", "Provide an AI Studio API key to test.")
		return
	}
	if err := crypto.ValidateGeminiKeyFormat(key); err != nil {
		writeCodeError(w, http.StatusBadRequest, "INVALID_KEY_FORMAT", err.Error())
		return
	}
	res := vision.ProbeGeminiAPIKey(r.Context(), key, s.ProbeBaseURL)
	if usingSaved {
		uid := db.UserIDFromContext(r.Context())
		if uid == "" {
			uid = db.DefaultUserID
		}
		uidMu := s.userQuotaLock(uid)
		uidMu.Lock()
		matchesSaved := false
		if curKey, kErr := s.Store.GetSetting(r.Context(), settingGeminiKey); kErr == nil && strings.TrimSpace(curKey) != "" {
			if plain, dErr := s.decryptUserAPIKey(r.Context(), curKey); dErr == nil && subtle.ConstantTimeCompare([]byte(strings.TrimSpace(plain)), []byte(key)) == 1 {
				matchesSaved = true
			}
		}
		if matchesSaved {
			if res.Valid {
				_ = s.Store.SetSetting(r.Context(), settingGeminiKeyStatus, "valid")
				if res.Tier != "" {
					_ = s.Store.SetSetting(r.Context(), settingGeminiTier, res.Tier)
				}
			} else if res.Code == "INVALID_KEY" || res.Code == "KEY_RESTRICTED" {
				_ = s.Store.SetSetting(r.Context(), settingGeminiKeyStatus, "invalid")
			}
		}
		uidMu.Unlock()
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleDeleteAPIKey(w http.ResponseWriter, r *http.Request) {
	uid := db.UserIDFromContext(r.Context())
	if uid == "" {
		uid = db.DefaultUserID
	}
	uidMu := s.userQuotaLock(uid)
	uidMu.Lock()
	for _, k := range []string{settingGeminiKey, settingGeminiFingerprint, settingGeminiTier, settingGeminiKeyStatus} {
		if err := s.Store.SetSetting(r.Context(), k, ""); err != nil {
			uidMu.Unlock()
			writeStoreError(w, err)
			return
		}
	}
	uidMu.Unlock()
	s.handleGetSettings(w, r)
}

func (s *Server) handleEnrichMissing(w http.ResponseWriter, r *http.Request) {
	if s.Enrich == nil {
		writeError(w, http.StatusServiceUnavailable, "enrichment disabled")
		return
	}
	_, keySource, _, _, _, keyUnreadable := s.resolveGeminiConfigStatus(r.Context())
	if keyUnreadable {
		writeCodeError(w, http.StatusPreconditionRequired, "USER_KEY_UNREADABLE", "Your saved Gemini API key could not be decrypted. Please re-enter or remove it in Settings.")
		return
	}
	if keySource == "settings" && s.Store != nil {
		st, stErr := s.Store.GetSetting(r.Context(), settingGeminiKeyStatus)
		if stErr != nil {
			log.Printf("user key status read failed on enrich missing: %s", crypto.RedactSecrets(stErr.Error()))
			writeCodeError(w, http.StatusServiceUnavailable, "QUOTA_UNAVAILABLE", "Quota service temporarily unavailable. Please try again shortly.")
			return
		}
		if st == "invalid" {
			writeCodeError(w, http.StatusPreconditionRequired, "USER_KEY_INVALID", "Your saved Gemini API key was rejected by Google. Update or remove it in Settings.")
			return
		}
	}
	if isFirebaseAuthMode(s.Cfg.AuthMode) && keySource != "settings" && !auth.IsEmailVerified(r.Context()) {
		writeCodeError(w, http.StatusForbidden, "EMAIL_NOT_VERIFIED", "Please verify your Google account email or connect your own AI Studio API key.")
		return
	}
	if s.EnrichLimiter != nil {
		keyID := db.UserIDFromContext(r.Context())
		if keyID == "" || keyID == db.DefaultUserID {
			keyID = "ip:" + clientIPFromRequest(r)
		}
		if !s.EnrichLimiter.Allow("enrich:" + keyID) {
			writeCodeError(w, http.StatusTooManyRequests, "RATE_LIMITED", "Too many bulk enrichment requests. Please wait before trying again.")
			return
		}
	}
	limit := s.Cfg.EnrichMissingBatchLimit
	if limit <= 0 {
		limit = config.DefaultEnrichMissingBatchLimit
	}
	if limit > db.MaxListItemsLimit {
		limit = db.MaxListItemsLimit
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n < limit {
			limit = n
		}
	}
	ids, err := s.Store.ListItemsNeedingEnrichment(r.Context(), limit)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	capped := len(ids) >= limit
	if keySource != "settings" && len(ids) > 0 {
		if s.Cfg.ServerDailyEnrichCap == 0 {
			writeCodeError(w, http.StatusTooManyRequests, "SERVER_DAILY_CAP_REACHED", "Daily server bulk enrichment cap reached. Connect your own Gemini API key in Settings or try again tomorrow.")
			return
		}
		if s.Cfg.ServerDailyEnrichCap > 0 {
			allowed := s.Enrich.ReserveDailyBulk(s.Cfg.ServerDailyEnrichCap, len(ids))
			if allowed == 0 {
				writeCodeError(w, http.StatusTooManyRequests, "SERVER_DAILY_CAP_REACHED", "Daily server bulk enrichment cap reached. Connect your own Gemini API key in Settings or try again tomorrow.")
				return
			}
			if allowed < len(ids) {
				ids = ids[:allowed]
				capped = true
			}
		}
	}
	for _, id := range ids {
		s.Enrich.Enqueue(r.Context(), id)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"queued": len(ids),
		"capped": capped,
	})
}

func (s *Server) handleListLocations(w http.ResponseWriter, r *http.Request) {
	locs, err := s.Store.ListLocations(r.Context())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"locations": locs})
}

func (s *Server) handleCreateLocation(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		ParentID    string `json:"parent_id"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if len(body.Name) > maxLocationNameLen || len(body.Description) > maxItemTextLen {
		writeError(w, http.StatusBadRequest, "location field exceeds max length")
		return
	}
	if hasInvalidUTF8OrNUL(body.Name) || hasInvalidUTF8OrNUL(body.Description) {
		writeError(w, http.StatusBadRequest, "invalid text encoding or NUL byte")
		return
	}
	if pid := strings.TrimSpace(body.ParentID); pid != "" && !isValidResourceID(pid) {
		writeError(w, http.StatusBadRequest, "invalid parent_id")
		return
	}
	loc, err := s.Store.CreateLocation(r.Context(), body.Name, body.Description, body.ParentID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, loc)
}

func (s *Server) handleUpdateLocation(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !isValidResourceID(id) {
		writeError(w, http.StatusBadRequest, "invalid location id")
		return
	}
	var body struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		ParentID    string `json:"parent_id"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if len(body.Name) > maxLocationNameLen || len(body.Description) > maxItemTextLen {
		writeError(w, http.StatusBadRequest, "location field exceeds max length")
		return
	}
	if hasInvalidUTF8OrNUL(body.Name) || hasInvalidUTF8OrNUL(body.Description) {
		writeError(w, http.StatusBadRequest, "invalid text encoding or NUL byte")
		return
	}
	if pid := strings.TrimSpace(body.ParentID); pid != "" && !isValidResourceID(pid) {
		writeError(w, http.StatusBadRequest, "invalid parent_id")
		return
	}
	loc, err := s.Store.UpdateLocation(r.Context(), id, body.Name, body.Description, body.ParentID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, loc)
}

func (s *Server) handleDeleteLocation(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !isValidResourceID(id) {
		writeError(w, http.StatusBadRequest, "invalid location id")
		return
	}
	if err := s.Store.DeleteLocation(r.Context(), id); err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"deleted": id})
}

func (s *Server) handleListLabels(w http.ResponseWriter, r *http.Request) {
	labels, err := s.Store.ListLabels(r.Context())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"labels": labels})
}

func (s *Server) handleCreateLabel(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name  string `json:"name"`
		Color string `json:"color"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if len(body.Name) > maxResourceIDLen || len(body.Color) > maxItemCodeLen {
		writeError(w, http.StatusBadRequest, "label field exceeds max length")
		return
	}
	if hasInvalidUTF8OrNUL(body.Name) || hasInvalidUTF8OrNUL(body.Color) {
		writeError(w, http.StatusBadRequest, "invalid text encoding or NUL byte")
		return
	}
	lb, err := s.Store.CreateLabel(r.Context(), body.Name, body.Color)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, lb)
}

func (s *Server) handleUpdateLabel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !isValidResourceID(id) {
		writeError(w, http.StatusBadRequest, "invalid label id")
		return
	}
	var body struct {
		Name  string `json:"name"`
		Color string `json:"color"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if len(body.Name) > maxResourceIDLen || len(body.Color) > maxItemCodeLen {
		writeError(w, http.StatusBadRequest, "label field exceeds max length")
		return
	}
	if hasInvalidUTF8OrNUL(body.Name) || hasInvalidUTF8OrNUL(body.Color) {
		writeError(w, http.StatusBadRequest, "invalid text encoding or NUL byte")
		return
	}
	lb, err := s.Store.UpdateLabel(r.Context(), id, body.Name, body.Color)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, lb)
}

func (s *Server) handleDeleteLabel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !isValidResourceID(id) {
		writeError(w, http.StatusBadRequest, "invalid label id")
		return
	}
	if err := s.Store.DeleteLabel(r.Context(), id); err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"deleted": id})
}

func (s *Server) handleLookup(w http.ResponseWriter, r *http.Request) {
	if s.LookupLimiter != nil && !s.LookupLimiter.Allow("lookup:"+rateLimitKeyForRequest(r)) {
		writeCodeError(w, http.StatusTooManyRequests, "RATE_LIMITED", "Too many lookup requests. Please wait before trying again.")
		return
	}
	q := r.URL.Query()
	isbn := q.Get("isbn")
	title := q.Get("title")
	series := q.Get("series")
	volume := q.Get("volume")
	author := q.Get("author")
	lang := q.Get("lang")
	if len(isbn) > maxItemCodeLen ||
		len(title) > maxQueryParamLen ||
		len(series) > maxQueryParamLen ||
		len(volume) > maxFilterParamLen ||
		len(author) > maxQueryParamLen ||
		len(lang) > maxItemCodeLen {
		writeError(w, http.StatusBadRequest, "query parameter exceeds max length")
		return
	}
	if s.Enrich == nil {
		writeJSON(w, http.StatusOK, map[string]any{"matches": []any{}})
		return
	}
	matches := s.Enrich.SearchMatches(r.Context(), enrich.SearchQuery{
		ISBN:         isbn,
		Title:        title,
		SeriesName:   series,
		VolumeNumber: volume,
		Author:       author,
		Language:     lang,
	})
	writeJSON(w, http.StatusOK, map[string]any{"matches": matches})
}

func (s *Server) handleQuickIdentify(w http.ResponseWriter, r *http.Request) {
	if s.Vision == nil {
		writeError(w, http.StatusServiceUnavailable, "vision analyzer unavailable")
		return
	}
	if r.Body == nil {
		writeError(w, http.StatusBadRequest, "invalid upload")
		return
	}
	maxBytes := s.Cfg.MaxUploadBytes()
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes+1024*1024)
	parseMem := maxBytes
	if parseMem > maxScanMultipartInMem {
		parseMem = maxScanMultipartInMem
	}
	if err := r.ParseMultipartForm(parseMem); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "upload exceeds size limit")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid upload")
		return
	}
	if r.MultipartForm != nil {
		defer func() { _ = r.MultipartForm.RemoveAll() }()
	}
	file, _, err := r.FormFile("image")
	if err != nil {
		writeError(w, http.StatusBadRequest, "missing image field")
		return
	}
	defer file.Close()

	imageBytes, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if err != nil || len(imageBytes) == 0 || int64(len(imageBytes)) > maxBytes {
		writeError(w, http.StatusBadRequest, "invalid image size")
		return
	}
	mimeType := http.DetectContentType(imageBytes)
	if imageExtForMime(mimeType) == "" {
		writeError(w, http.StatusBadRequest, "unsupported image format")
		return
	}
	if _, _, bErr := vision.ValidateImageBounds(imageBytes, vision.MaxVisionImageDim, vision.MaxVisionImagePixels); bErr != nil {
		writeCodeError(w, http.StatusBadRequest, "IMAGE_TOO_LARGE", bErr.Error())
		return
	}

	apiKey, keySource, commitUsage, releaseUsage, block := s.checkAndReserveAICall(r.Context(), r, "quick_scan")
	if block != nil {
		writeCodeError(w, block.HTTPStatus, block.Code, block.Message)
		return
	}
	defer releaseUsage()
	_, _, visionModel, _, _ := s.resolveGeminiConfig(r.Context())
	var (
		detected     *vision.DetectedBook
		singleTriage *vision.SingleItemTriage
	)
	if detailed, ok := s.Vision.(vision.SingleItemDetailedAnalyzer); ok {
		res, dErr := detailed.IdentifySingleItemDetailed(r.Context(), imageBytes, mimeType, apiKey, visionModel)
		err = dErr
		if res != nil {
			detected = res.Book
			singleTriage = res.Triage
		}
	} else {
		detected, err = s.Vision.IdentifySingleItem(r.Context(), imageBytes, mimeType, apiKey, visionModel)
	}
	if err != nil {
		if s.markUserKeyInvalidIfMatching(r.Context(), keySource, apiKey, err) {
			writeCodeError(w, http.StatusPreconditionRequired, "USER_KEY_INVALID", "Your saved Gemini API key was rejected by Google. Update or remove it in Settings.")
			return
		}
		if errors.Is(err, vision.ErrMissingAPIKey) {
			writeCodeError(w, http.StatusPreconditionRequired, "GEMINI_KEY_REQUIRED", "GEMINI_API_KEY is not configured")
			return
		}
		if errors.Is(err, vision.ErrNoBooksDetected) {
			writeCodeError(w, http.StatusUnprocessableEntity, "NO_BOOKS_DETECTED", "No book, comic cover, or ISBN barcode detected in this photo. Please take a clearer shot.")
			return
		}
		// If the client aborted mid-flight after upstream AI dispatch, still charge quota.
		if r.Context().Err() != nil {
			commitUsage()
		}
		log.Printf("quick identify vision error: %s", crypto.RedactSecrets(err.Error()))
		writeError(w, http.StatusBadGateway, "vision identification failed")
		return
	}
	if detected == nil {
		writeError(w, http.StatusBadGateway, "vision identification failed")
		return
	}
	commitUsage()

	var matches []enrich.MetadataCandidate
	if s.Enrich != nil {
		matches = s.Enrich.SearchMatches(r.Context(), enrich.SearchQuery{
			ISBN:         detected.ISBN,
			Title:        detected.Title,
			SeriesName:   detected.SeriesName,
			VolumeNumber: detected.VolumeNumber,
			Author:       detected.Authors,
			Language:     detected.Language,
		})
	}
	resp := map[string]any{
		"detected": detected,
		"matches":  matches,
	}
	if singleTriage != nil {
		resp["triage"] = singleTriage
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) listAllItemsForExport(ctx context.Context) ([]db.Item, error) {
	const pageSize = 1000
	var all []db.Item
	offset := 0
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		page, total, err := s.Store.ListItems(ctx, db.ItemFilter{
			Sort:   "series_asc",
			Limit:  pageSize,
			Offset: offset,
		})
		if err != nil {
			return nil, err
		}
		if len(page) == 0 {
			break
		}
		if len(all) > maxExportItems-len(page) {
			return nil, fmt.Errorf("%w: export exceeds maximum of %d items", db.ErrInvalid, maxExportItems)
		}
		all = append(all, page...)
		if offset > math.MaxInt-len(page) {
			break
		}
		offset += len(page)
		if offset >= total {
			break
		}
	}
	if all == nil {
		all = []db.Item{}
	}
	return all, nil
}

func sanitizeExportLabel(lb db.Label) db.Label {
	lb.ID = sanitizeCSVCell(lb.ID)
	lb.Name = sanitizeCSVCell(lb.Name)
	lb.Color = sanitizeCSVCell(lb.Color)
	return lb
}

func sanitizeExportLocation(loc db.Location) db.Location {
	loc.ID = sanitizeCSVCell(loc.ID)
	loc.Name = sanitizeCSVCell(loc.Name)
	loc.Description = sanitizeCSVCell(loc.Description)
	loc.ParentID = sanitizeCSVCell(loc.ParentID)
	loc.Path = sanitizeCSVCell(loc.Path)
	return loc
}

func sanitizeExportItem(it db.Item) db.Item {
	it.ID = sanitizeCSVCell(it.ID)
	it.Title = sanitizeCSVCell(it.Title)
	it.Subtitle = sanitizeCSVCell(it.Subtitle)
	it.ItemType = sanitizeCSVCell(it.ItemType)
	it.SeriesID = sanitizeCSVCell(it.SeriesID)
	it.SeriesName = sanitizeCSVCell(it.SeriesName)
	it.VolumeNumber = sanitizeCSVCell(it.VolumeNumber)
	it.Authors = sanitizeCSVCell(it.Authors)
	it.Illustrators = sanitizeCSVCell(it.Illustrators)
	it.Publisher = sanitizeCSVCell(it.Publisher)
	it.ISBN10 = sanitizeCSVCell(it.ISBN10)
	it.ISBN13 = sanitizeCSVCell(it.ISBN13)
	it.Language = sanitizeCSVCell(it.Language)
	it.Summary = sanitizeCSVCell(it.Summary)
	it.Notes = sanitizeCSVCell(it.Notes)
	it.LocationID = sanitizeCSVCell(it.LocationID)
	it.LocationPath = sanitizeCSVCell(it.LocationPath)
	it.ReadingStatus = sanitizeCSVCell(it.ReadingStatus)
	it.LoanedTo = sanitizeCSVCell(it.LoanedTo)
	it.LoanedAt = sanitizeCSVCell(it.LoanedAt)
	it.LoanDueAt = sanitizeCSVCell(it.LoanDueAt)
	it.CoverPath = sanitizeCSVCell(it.CoverPath)
	it.CoverURL = sanitizeCSVCell(it.CoverURL)
	it.CoverSourceURL = sanitizeCSVCell(it.CoverSourceURL)
	it.EnrichStatus = sanitizeCSVCell(it.EnrichStatus)
	it.EnrichError = sanitizeCSVCell(it.EnrichError)
	it.ScanCandidateID = sanitizeCSVCell(it.ScanCandidateID)
	if len(it.Labels) > 0 {
		labels := make([]db.Label, len(it.Labels))
		for i, lb := range it.Labels {
			labels[i] = sanitizeExportLabel(lb)
		}
		it.Labels = labels
	} else {
		it.Labels = []db.Label{}
	}
	return it
}

func sanitizeExportSeries(sr db.Series) db.Series {
	sr.ID = sanitizeCSVCell(sr.ID)
	sr.Name = sanitizeCSVCell(sr.Name)
	sr.ItemType = sanitizeCSVCell(sr.ItemType)
	sr.Publisher = sanitizeCSVCell(sr.Publisher)
	sr.Notes = sanitizeCSVCell(sr.Notes)
	sr.CoverItemID = sanitizeCSVCell(sr.CoverItemID)
	sr.CoverURL = sanitizeCSVCell(sr.CoverURL)
	if len(sr.Items) > 0 {
		items := make([]db.Item, len(sr.Items))
		for i, it := range sr.Items {
			items[i] = sanitizeExportItem(it)
		}
		sr.Items = items
	}
	return sr
}

func (s *Server) handleExportJSON(w http.ResponseWriter, r *http.Request) {
	if s.ExportLimiter != nil && !s.ExportLimiter.Allow("export:"+rateLimitKeyForRequest(r)) {
		writeCodeError(w, http.StatusTooManyRequests, "RATE_LIMITED", "Too many export requests. Please wait before trying again.")
		return
	}
	items, err := s.listAllItemsForExport(r.Context())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	locs, err := s.Store.ListLocations(r.Context())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	series, err := s.Store.ListSeries(r.Context())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	labels, err := s.Store.ListLabels(r.Context())
	if err != nil {
		writeStoreError(w, err)
		return
	}

	safeItems := make([]db.Item, len(items))
	for i, it := range items {
		safeItems[i] = sanitizeExportItem(it)
	}
	safeSeries := make([]db.Series, len(series))
	for i, sr := range series {
		safeSeries[i] = sanitizeExportSeries(sr)
	}
	safeLocs := make([]db.Location, len(locs))
	for i, loc := range locs {
		safeLocs[i] = sanitizeExportLocation(loc)
	}
	safeLabels := make([]db.Label, len(labels))
	for i, lb := range labels {
		safeLabels[i] = sanitizeExportLabel(lb)
	}

	if err := r.Context().Err(); err != nil {
		writeCodeError(w, http.StatusServiceUnavailable, "REQUEST_CANCELED", "export canceled")
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="shelfbox-export.json"`)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"items":     safeItems,
		"series":    safeSeries,
		"locations": safeLocs,
		"labels":    safeLabels,
	})
}

func isCSVFormulaPrefix(r rune) bool {
	switch r {
	case '=', '+', '-', '@', '|',
		'\uff1d', '\uff0b', '\uff0d', '\uff20', '\uff5c',
		'\ufe66', '\ufe62', '\ufe63', '\ufe6b',
		'\u2212':
		return true
	}
	return false
}

func isCSVLeadingIgnorable(r rune) bool {
	return unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
}

func sanitizeCSVCell(s string) string {
	if s == "" {
		return s
	}
	first := s[0]
	if first < 0x20 || first == 0x7f || first == '=' || first == '+' || first == '-' || first == '@' || first == '|' {
		return "'" + s
	}
	if first < 0x80 && first != ' ' {
		return s
	}
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if isCSVFormulaPrefix(r) {
			return "'" + s
		}
		if (r == utf8.RuneError && size == 1) || isCSVLeadingIgnorable(r) {
			i += size
			continue
		}
		break
	}
	return s
}

func (s *Server) handleExportCSV(w http.ResponseWriter, r *http.Request) {
	if s.ExportLimiter != nil && !s.ExportLimiter.Allow("export:"+rateLimitKeyForRequest(r)) {
		writeCodeError(w, http.StatusTooManyRequests, "RATE_LIMITED", "Too many export requests. Please wait before trying again.")
		return
	}
	items, err := s.listAllItemsForExport(r.Context())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if err := r.Context().Err(); err != nil {
		writeCodeError(w, http.StatusServiceUnavailable, "REQUEST_CANCELED", "export canceled")
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="shelfbox-export.csv"`)
	cw := csv.NewWriter(w)
	_ = cw.Write([]string{
		"id", "title", "subtitle", "item_type", "series_name", "volume_number",
		"authors", "illustrators", "publisher", "published_year",
		"isbn13", "isbn10", "language", "location", "reading_status",
		"rating", "loaned_to", "summary",
	})
	for _, it := range items {
		if r.Context().Err() != nil {
			return
		}
		yr := ""
		if it.PublishedYear != nil {
			yr = strconv.Itoa(*it.PublishedYear)
		}
		_ = cw.Write([]string{
			sanitizeCSVCell(it.ID), sanitizeCSVCell(it.Title), sanitizeCSVCell(it.Subtitle),
			sanitizeCSVCell(it.ItemType), sanitizeCSVCell(it.SeriesName), sanitizeCSVCell(it.VolumeNumber),
			sanitizeCSVCell(it.Authors), sanitizeCSVCell(it.Illustrators), sanitizeCSVCell(it.Publisher), yr,
			sanitizeCSVCell(it.ISBN13), sanitizeCSVCell(it.ISBN10), sanitizeCSVCell(it.Language),
			sanitizeCSVCell(it.LocationPath), sanitizeCSVCell(it.ReadingStatus),
			strconv.Itoa(it.Rating), sanitizeCSVCell(it.LoanedTo), sanitizeCSVCell(it.Summary),
		})
	}
	cw.Flush()
	if err := cw.Error(); err != nil {
		log.Printf("export csv flush error: %v", err)
	}
}

func (s *Server) handleBackupDB(w http.ResponseWriter, r *http.Request) {
	if s.BackupLimiter != nil {
		keyID := db.UserIDFromContext(r.Context())
		if keyID == "" || keyID == db.DefaultUserID {
			keyID = "ip:" + clientIPFromRequest(r)
		}
		if !s.BackupLimiter.Allow("backup:" + keyID) {
			writeCodeError(w, http.StatusTooManyRequests, "RATE_LIMITED", "Too many database backup requests. Please wait before trying again.")
			return
		}
	}
	if s.Store.Backend() != "sqlite" {
		writeError(w, http.StatusNotImplemented, "SQLite backup is only available on the sqlite storage backend")
		return
	}
	if s.backupSem != nil {
		select {
		case s.backupSem <- struct{}{}:
			defer func() { <-s.backupSem }()
		default:
			writeCodeError(w, http.StatusServiceUnavailable, "BACKUP_BUSY", "A database backup is already in progress. Please try again shortly.")
			return
		}
	}
	tmpDir := strings.TrimSpace(s.Cfg.DataDir)
	if tmpDir != "" {
		if err := os.MkdirAll(tmpDir, 0o750); err != nil {
			log.Printf("backup mkdir failed: %s", crypto.RedactSecrets(err.Error()))
			writeError(w, http.StatusInternalServerError, "failed to create database backup")
			return
		}
	}
	subDir, err := os.MkdirTemp(tmpDir, "shelfbox-backup-*")
	if err != nil {
		log.Printf("backup temp dir failed: %s", crypto.RedactSecrets(err.Error()))
		writeError(w, http.StatusInternalServerError, "failed to create database backup")
		return
	}
	defer os.RemoveAll(subDir)
	tmpFile := filepath.Join(subDir, "shelfbox-backup.db")

	if err := s.Store.BackupTo(r.Context(), tmpFile); err != nil {
		writeStoreError(w, err)
		return
	}
	_ = os.Chmod(tmpFile, 0o600)
	if err := db.StripSettingFromSQLiteFile(r.Context(), tmpFile, settingGeminiKey, settingGeminiFingerprint, settingGeminiTier, settingGeminiKeyStatus); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to sanitize database backup")
		return
	}
	_ = os.Chmod(tmpFile, 0o600)
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(5 * time.Minute))
	w.Header().Set("Content-Type", "application/x-sqlite3")
	w.Header().Set("Content-Disposition", `attachment; filename="shelfbox-backup.db"`)
	http.ServeFile(w, r, tmpFile)
}

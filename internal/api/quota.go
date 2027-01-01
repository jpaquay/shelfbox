package api

import (
	"context"
	"crypto/subtle"
	"errors"
	"hash/fnv"
	"log"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jpaquay/shelfbox/internal/auth"
	"github.com/jpaquay/shelfbox/internal/crypto"
	"github.com/jpaquay/shelfbox/internal/db"
)

const (
	settingGeminiKey             = "gemini_api_key"
	settingGeminiFingerprint     = "gemini_key_fingerprint"
	settingGeminiTier            = "gemini_key_tier"
	settingGeminiKeyStatus       = "gemini_key_status"
	settingStarterScansUsed      = "starter_scans_used"
	settingStarterVoiceUsed      = "starter_voice_used"
	settingStarterQuickScansUsed = "starter_quick_scans_used"
	settingVisionModel           = "vision_model"
	settingSummaryModel          = "summary_model"
	settingPreferredLanguage     = "preferred_language"
	settingSessionRevokedAfter   = "session_revoked_after"
)

// QuotaStatus summarizes the user's starter pack allowance and BYOK key state (never returning raw keys).
type QuotaStatus struct {
	StarterScansUsed       int    `json:"starter_scans_used"`
	StarterScansLimit      int    `json:"starter_scans_limit"`
	StarterVoiceUsed       int    `json:"starter_voice_used"`
	StarterVoiceLimit      int    `json:"starter_voice_limit"`
	StarterQuickScansUsed  int    `json:"starter_quick_scans_used"`
	StarterQuickScansLimit int    `json:"starter_quick_scans_limit"`
	HasUserKey             bool   `json:"has_user_key"`
	UserKeyFingerprint     string `json:"user_key_fingerprint,omitempty"`
	UserKeyTier            string `json:"user_key_tier,omitempty"`
	UserKeyStatus          string `json:"user_key_status,omitempty"`
	ServerKeyAvailable     bool   `json:"server_key_available"`
	Unlimited              bool   `json:"unlimited,omitempty"`
	QuotaEnforced          bool   `json:"quota_enforced"`
}

type quotaBlockError struct {
	HTTPStatus int
	Code       string
	Message    string
}

var errCorruptQuotaCounter = errors.New("corrupt quota counter")

func (s *Server) getQuotaCounter(ctx context.Context, key string) (int, error) {
	raw, err := s.Store.GetSetting(ctx, key)
	if err != nil {
		return math.MaxInt, err
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, nil
	}
	v, err := strconv.Atoi(trimmed)
	if err != nil {
		if errors.Is(err, strconv.ErrRange) && !strings.HasPrefix(trimmed, "-") {
			return math.MaxInt, nil
		}
		return math.MaxInt, errCorruptQuotaCounter
	}
	if v < 0 {
		return math.MaxInt, errCorruptQuotaCounter
	}
	return v, nil
}

func (s *Server) getIntSetting(ctx context.Context, key string) int {
	v, err := s.getQuotaCounter(ctx, key)
	if err != nil {
		return 0
	}
	return v
}

func (s *Server) isUnlimitedUser(ctx context.Context) bool {
	if !isFirebaseAuthMode(s.Cfg.AuthMode) || len(s.Cfg.UnlimitedEmails) == 0 {
		return false
	}
	u := auth.UserFromContext(ctx)
	if u == nil || !u.EmailVerified {
		return false
	}
	email := strings.ToLower(strings.TrimSpace(u.Email))
	if email == "" {
		return false
	}
	for _, allowed := range s.Cfg.UnlimitedEmails {
		if email == strings.ToLower(strings.TrimSpace(allowed)) {
			return true
		}
	}
	return false
}

func (s *Server) effectiveStarterLimits(ctx context.Context) (scans, voice, quickScans int) {
	scans = s.Cfg.StarterScanLimit
	voice = s.Cfg.StarterVoiceLimit
	quickScans = s.Cfg.StarterQuickScanLimit
	if !isFirebaseAuthMode(s.Cfg.AuthMode) || len(s.Cfg.UserQuotaOverrides) == 0 {
		return scans, voice, quickScans
	}
	u := auth.UserFromContext(ctx)
	if u == nil || !u.EmailVerified {
		return scans, voice, quickScans
	}
	email := strings.ToLower(strings.TrimSpace(u.Email))
	if email == "" {
		return scans, voice, quickScans
	}
	if ov, ok := s.Cfg.UserQuotaOverrides[email]; ok {
		if ov.Scans > 0 {
			scans = ov.Scans
		}
		if ov.Voice > 0 {
			voice = ov.Voice
		}
		if ov.QuickScans > 0 {
			quickScans = ov.QuickScans
		}
	}
	return scans, voice, quickScans
}

func (s *Server) getQuotaStatus(ctx context.Context) QuotaStatus {
	_, source, _, _, _, keyUnreadable := s.resolveGeminiConfigStatus(ctx)
	hasUserKey := source == "settings"
	var fp, tier, status string
	if s.Store != nil && (hasUserKey || keyUnreadable) {
		fp, _ = s.Store.GetSetting(ctx, settingGeminiFingerprint)
		tier, _ = s.Store.GetSetting(ctx, settingGeminiTier)
		status, _ = s.Store.GetSetting(ctx, settingGeminiKeyStatus)
	}

	if keyUnreadable {
		status = "unreadable"
	} else if hasUserKey && status == "" {
		status = "valid"
	}

	scanLimit, voiceLimit, quickLimit := s.effectiveStarterLimits(ctx)

	var scansUsed, voiceUsed, quickUsed int
	if s.Store != nil {
		scansUsed = s.getIntSetting(ctx, settingStarterScansUsed)
		voiceUsed = s.getIntSetting(ctx, settingStarterVoiceUsed)
		quickUsed = s.getIntSetting(ctx, settingStarterQuickScansUsed)
	}

	return QuotaStatus{
		StarterScansUsed:       scansUsed,
		StarterScansLimit:      scanLimit,
		StarterVoiceUsed:       voiceUsed,
		StarterVoiceLimit:      voiceLimit,
		StarterQuickScansUsed:  quickUsed,
		StarterQuickScansLimit: quickLimit,
		HasUserKey:             hasUserKey,
		UserKeyFingerprint:     fp,
		UserKeyTier:            tier,
		UserKeyStatus:          status,
		ServerKeyAvailable:     (s.Cfg.AllowServerGeminiKey && strings.TrimSpace(s.Cfg.GeminiAPIKey) != "") || s.ServerTarget.IsVertex(),
		Unlimited:              s.isUnlimitedUser(ctx),
		QuotaEnforced:          isFirebaseAuthMode(s.Cfg.AuthMode),
	}
}

func (s *Server) userQuotaLock(uid string) *sync.Mutex {
	h := fnv.New32a()
	_, _ = h.Write([]byte(uid))
	return &s.userQuotaStripes[h.Sum32()%uint32(len(s.userQuotaStripes))]
}

// reserveSummaryQuota atomically reserves both per-user and global daily summary quota
// across in-flight calls so concurrent requests cannot double-burn Firestore global daily
// cap or leave DailySummaryLimiter drained when SummaryLimiter rejects a peer call.
func (s *Server) reserveSummaryQuota(ctx context.Context) bool {
	if s == nil || !auth.IsEmailVerified(ctx) {
		return false
	}
	uid := db.UserIDFromContext(ctx)
	if uid == "" {
		uid = db.DefaultUserID
	}
	const dailyKey = "global:summary"
	userKey := "summary:" + uid

	s.quotaMu.Lock()
	if s.DailySummaryLimiter != nil && s.DailySummaryLimiter.Remaining(dailyKey) <= s.inFlightDaily[dailyKey] {
		s.quotaMu.Unlock()
		return false
	}
	if s.SummaryLimiter != nil && s.SummaryLimiter.Remaining(userKey) <= s.inFlightSummary[userKey] {
		s.quotaMu.Unlock()
		return false
	}
	if s.inFlightDaily == nil {
		s.inFlightDaily = make(map[string]int)
	}
	if s.inFlightSummary == nil {
		s.inFlightSummary = make(map[string]int)
	}
	if s.DailySummaryLimiter != nil {
		s.inFlightDaily[dailyKey]++
	}
	if s.SummaryLimiter != nil {
		s.inFlightSummary[userKey]++
	}
	s.quotaMu.Unlock()

	releaseInFlight := func() {
		if s.DailySummaryLimiter != nil {
			if d := s.inFlightDaily[dailyKey]; d <= 1 {
				delete(s.inFlightDaily, dailyKey)
			} else {
				s.inFlightDaily[dailyKey] = d - 1
			}
		}
		if s.SummaryLimiter != nil {
			if n := s.inFlightSummary[userKey]; n <= 1 {
				delete(s.inFlightSummary, userKey)
			} else {
				s.inFlightSummary[userKey] = n - 1
			}
		}
	}

	if atomicStore, ok := s.Store.(db.AtomicQuotaStore); ok && s.DailySummaryLimiter != nil && s.DailySummaryLimiter.limit > 0 {
		day := time.Now().UTC().Format("2006-01-02")
		allowed, dErr := atomicStore.ReserveGlobalDailyCap(ctx, dailyKey, day, s.DailySummaryLimiter.limit)
		if dErr != nil || !allowed {
			s.quotaMu.Lock()
			releaseInFlight()
			s.quotaMu.Unlock()
			return false
		}
	}

	s.quotaMu.Lock()
	defer s.quotaMu.Unlock()
	releaseInFlight()
	if s.DailySummaryLimiter != nil && !s.DailySummaryLimiter.CanAllow(dailyKey) {
		return false
	}
	if s.SummaryLimiter != nil && !s.SummaryLimiter.CanAllow(userKey) {
		return false
	}
	if s.DailySummaryLimiter != nil {
		s.DailySummaryLimiter.Allow(dailyKey)
	}
	if s.SummaryLimiter != nil {
		s.SummaryLimiter.Allow(userKey)
	}
	return true
}

func (s *Server) checkAndReserveAICall(ctx context.Context, r *http.Request, kind string) (apiKey string, keySource string, commit func(), release func(), block *quotaBlockError) {
	noop := func() {}
	var keyUnreadable bool
	apiKey, keySource, _, _, _, keyUnreadable = s.resolveGeminiConfigStatus(ctx)
	if keyUnreadable {
		return "", "", noop, noop, &quotaBlockError{
			HTTPStatus: http.StatusPreconditionRequired,
			Code:       "USER_KEY_UNREADABLE",
			Message:    "Your saved Gemini API key could not be decrypted. Please re-enter or remove it in Settings.",
		}
	}
	if strings.TrimSpace(apiKey) == "" && keySource != "vertex" {
		return "", "", noop, noop, &quotaBlockError{
			HTTPStatus: http.StatusPreconditionRequired,
			Code:       "GEMINI_KEY_REQUIRED",
			Message:    "Connect your free Google AI Studio API key in Settings to use ShelfBox AI.",
		}
	}

	if keySource == "settings" {
		st, stErr := s.Store.GetSetting(ctx, settingGeminiKeyStatus)
		if stErr != nil {
			log.Printf("user key status read failed: %s", crypto.RedactSecrets(stErr.Error()))
			return "", "", noop, noop, &quotaBlockError{
				HTTPStatus: http.StatusServiceUnavailable,
				Code:       "QUOTA_UNAVAILABLE",
				Message:    "Quota service temporarily unavailable. Please try again shortly.",
			}
		}
		if st == "invalid" {
			return "", "", noop, noop, &quotaBlockError{
				HTTPStatus: http.StatusPreconditionRequired,
				Code:       "USER_KEY_INVALID",
				Message:    "Your saved Gemini API key was rejected by Google. Update or remove it in Settings.",
			}
		}
		return apiKey, keySource, noop, noop, nil
	}

	// Server-hosted key / Vertex ADC path ("env" or "vertex")
	if !isFirebaseAuthMode(s.Cfg.AuthMode) {
		return apiKey, keySource, noop, noop, nil
	}

	if !auth.IsEmailVerified(ctx) {
		return "", "", noop, noop, &quotaBlockError{
			HTTPStatus: http.StatusForbidden,
			Code:       "EMAIL_NOT_VERIFIED",
			Message:    "Please verify your Google account email or connect your own AI Studio API key.",
		}
	}

	if s.isUnlimitedUser(ctx) {
		return apiKey, keySource, noop, noop, nil
	}

	burstLimiter := s.IPBurstLimiter
	if kind == "quick_scan" && s.QuickIPBurstLimiter != nil {
		burstLimiter = s.QuickIPBurstLimiter
	}
	if r != nil && burstLimiter != nil && !burstLimiter.Allow("ip:"+clientIPFromRequest(r)) {
		return "", "", noop, noop, &quotaBlockError{
			HTTPStatus: http.StatusTooManyRequests,
			Code:       "IP_RATE_LIMITED",
			Message:    "Too many AI requests from this network. Try again shortly or connect your own AI Studio API key.",
		}
	}

	uid := db.UserIDFromContext(ctx)
	if uid == "" {
		uid = db.DefaultUserID
	}

	scanLimit, voiceLimit, quickLimit := s.effectiveStarterLimits(ctx)

	var settingKey, dailyKey, exceededMsg, capMsg string
	var limit int
	var dailyLimiter *userRateLimiter
	switch kind {
	case "scan":
		settingKey = settingStarterScansUsed
		limit = scanLimit
		dailyLimiter = s.DailyScanLimiter
		dailyKey = "global:scan"
		exceededMsg = "Your free starter scans are used up. Connect your own free Google AI Studio key in 60 seconds to continue."
		capMsg = "Shared starter scan capacity is full for today. Connect your own free Google AI Studio key to continue immediately."
	case "voice":
		settingKey = settingStarterVoiceUsed
		limit = voiceLimit
		dailyLimiter = s.DailyVoiceLimiter
		dailyKey = "global:voice"
		exceededMsg = "Your free starter voice pack is used up. Connect your own free Google AI Studio key in 60 seconds to continue."
		capMsg = "Shared starter voice capacity is full for today. Connect your own free Google AI Studio key to continue immediately."
	case "quick_scan":
		settingKey = settingStarterQuickScansUsed
		limit = quickLimit
		dailyLimiter = s.DailyQuickScanLimiter
		dailyKey = "global:quick_scan"
		exceededMsg = "Your free single-cover scan allowance is used up. Connect your own free Google AI Studio key in 60 seconds to continue."
		capMsg = "Shared single-cover scan capacity is full for today. Connect your own free Google AI Studio key to continue immediately."
	default:
		return "", "", noop, noop, &quotaBlockError{
			HTTPStatus: http.StatusBadRequest,
			Code:       "INVALID_QUOTA_KIND",
			Message:    "Invalid AI quota category.",
		}
	}

	// Per-UID striped lock serializes store read+write without blocking unrelated users across Firestore RPCs.
	uidMu := s.userQuotaLock(uid)
	uidMu.Lock()
	used, qErr := s.getQuotaCounter(ctx, settingKey)
	if qErr != nil {
		uidMu.Unlock()
		if errors.Is(qErr, errCorruptQuotaCounter) {
			log.Printf("quota counter corrupt (uid=%s key=%s)", uid, settingKey)
			return "", "", noop, noop, &quotaBlockError{
				HTTPStatus: http.StatusPaymentRequired,
				Code:       "STARTER_QUOTA_EXCEEDED",
				Message:    exceededMsg,
			}
		}
		log.Printf("quota counter read failed (uid=%s key=%s): %s", uid, settingKey, crypto.RedactSecrets(qErr.Error()))
		return "", "", noop, noop, &quotaBlockError{
			HTTPStatus: http.StatusServiceUnavailable,
			Code:       "QUOTA_UNAVAILABLE",
			Message:    "Quota service temporarily unavailable. Please try again shortly.",
		}
	}

	slotKey := uid + ":" + kind
	s.quotaMu.Lock()
	if s.inFlightStarter == nil {
		s.inFlightStarter = make(map[string]int)
	}
	if s.inFlightDaily == nil {
		s.inFlightDaily = make(map[string]int)
	}
	inFlight := s.inFlightStarter[slotKey]
	if limit <= 0 || used >= limit || inFlight >= limit-used {
		s.quotaMu.Unlock()
		uidMu.Unlock()
		return "", "", noop, noop, &quotaBlockError{
			HTTPStatus: http.StatusPaymentRequired,
			Code:       "STARTER_QUOTA_EXCEEDED",
			Message:    exceededMsg,
		}
	}
	if dailyLimiter != nil && dailyLimiter.Remaining(dailyKey) <= s.inFlightDaily[dailyKey] {
		s.quotaMu.Unlock()
		uidMu.Unlock()
		return "", "", noop, noop, &quotaBlockError{
			HTTPStatus: http.StatusServiceUnavailable,
			Code:       "SERVER_DAILY_CAP_REACHED",
			Message:    capMsg,
		}
	}
	s.inFlightStarter[slotKey] = inFlight + 1
	if dailyLimiter != nil {
		s.inFlightDaily[dailyKey]++
	}
	s.quotaMu.Unlock()
	uidMu.Unlock()

	releaseInFlight := func() {
		s.quotaMu.Lock()
		if dailyLimiter != nil {
			if d := s.inFlightDaily[dailyKey]; d <= 1 {
				delete(s.inFlightDaily, dailyKey)
			} else {
				s.inFlightDaily[dailyKey] = d - 1
			}
		}
		if n := s.inFlightStarter[slotKey]; n <= 1 {
			delete(s.inFlightStarter, slotKey)
		} else {
			s.inFlightStarter[slotKey] = n - 1
		}
		s.quotaMu.Unlock()
	}

	dailyPreReserved := false
	if atomicStore, ok := s.Store.(db.AtomicQuotaStore); ok && dailyLimiter != nil && dailyLimiter.limit > 0 {
		reserveCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		day := time.Now().UTC().Format("2006-01-02")
		allowed, dErr := atomicStore.ReserveGlobalDailyCap(reserveCtx, dailyKey, day, dailyLimiter.limit)
		cancel()
		if dErr != nil {
			releaseInFlight()
			log.Printf("daily cap reserve error (key=%s): %s", dailyKey, crypto.RedactSecrets(dErr.Error()))
			return "", "", noop, noop, &quotaBlockError{
				HTTPStatus: http.StatusServiceUnavailable,
				Code:       "QUOTA_UNAVAILABLE",
				Message:    "Quota service temporarily unavailable. Please try again shortly.",
			}
		}
		if !allowed {
			releaseInFlight()
			return "", "", noop, noop, &quotaBlockError{
				HTTPStatus: http.StatusServiceUnavailable,
				Code:       "SERVER_DAILY_CAP_REACHED",
				Message:    capMsg,
			}
		}
		dailyPreReserved = true
	}

	var finalizeOnce sync.Once
	releaseSlot := func(persist bool) {
		finalizeOnce.Do(func() {
			if persist {
				// Keep uidMu held until inFlightStarter is decremented (lock order: uidMu -> quotaMu)
				// so a concurrent reservation cannot read the incremented persisted count alongside
				// the not-yet-decremented in-flight slot and double-count this call (both atomic
				// and non-atomic stores).
				uidMu.Lock()
				defer uidMu.Unlock()

				persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				defer cancel()
				if atomicStore, ok := s.Store.(db.AtomicQuotaStore); ok {
					if _, allowed, qErr := atomicStore.IncrementQuotaIfUnderLimit(persistCtx, settingKey, limit); qErr != nil {
						log.Printf("quota increment error (uid=%s key=%s): %s", uid, settingKey, crypto.RedactSecrets(qErr.Error()))
					} else if !allowed {
						log.Printf("quota atomic cap reached on commit (uid=%s key=%s limit=%d)", uid, settingKey, limit)
					}
					if !dailyPreReserved && dailyLimiter != nil && dailyLimiter.limit > 0 {
						day := time.Now().UTC().Format("2006-01-02")
						if allowed, dErr := atomicStore.ReserveGlobalDailyCap(persistCtx, dailyKey, day, dailyLimiter.limit); dErr != nil {
							log.Printf("daily cap reserve error (key=%s): %s", dailyKey, crypto.RedactSecrets(dErr.Error()))
						} else if !allowed {
							log.Printf("daily cap reached on commit (key=%s limit=%d)", dailyKey, dailyLimiter.limit)
						}
					}
				} else {
					cur, rErr := s.getQuotaCounter(persistCtx, settingKey)
					if rErr != nil {
						log.Printf("quota read error on commit (uid=%s key=%s): %s", uid, settingKey, crypto.RedactSecrets(rErr.Error()))
					} else {
						if cur < math.MaxInt {
							cur++
						}
						if err := s.Store.SetSetting(persistCtx, settingKey, strconv.Itoa(cur)); err != nil {
							log.Printf("quota persist error (uid=%s key=%s): %s", uid, settingKey, crypto.RedactSecrets(err.Error()))
						}
					}
				}
			}
			s.quotaMu.Lock()
			if persist && dailyLimiter != nil {
				dailyLimiter.Allow(dailyKey)
			}
			if dailyLimiter != nil {
				if d := s.inFlightDaily[dailyKey]; d <= 1 {
					delete(s.inFlightDaily, dailyKey)
				} else {
					s.inFlightDaily[dailyKey] = d - 1
				}
			}
			if n := s.inFlightStarter[slotKey]; n <= 1 {
				delete(s.inFlightStarter, slotKey)
			} else {
				s.inFlightStarter[slotKey] = n - 1
			}
			s.quotaMu.Unlock()
		})
	}
	commit = func() { releaseSlot(true) }
	release = func() { releaseSlot(false) }
	return apiKey, keySource, commit, release, nil
}

func isUserKeyAuthError(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "api_key_invalid") ||
		strings.Contains(lower, "api key not valid") ||
		strings.Contains(lower, "permission_denied") ||
		strings.Contains(lower, "status 401") ||
		strings.Contains(lower, "status 403")
}

func (s *Server) markUserKeyInvalidIfAuthError(ctx context.Context, keySource string, err error) (handled bool) {
	if err == nil || keySource != "settings" || s.Store == nil {
		return false
	}
	if isUserKeyAuthError(err) {
		_ = s.Store.SetSetting(ctx, settingGeminiKeyStatus, "invalid")
		return true
	}
	return false
}

// markUserKeyInvalidIfPresent marks the user's saved key invalid under the per-UID lock
// only when a saved key is still present, preventing late voice errors from polluting
// gemini_key_status after key deletion.
func (s *Server) markUserKeyInvalidIfPresent(ctx context.Context, keySource string, err error) (handled bool) {
	if err == nil || keySource != "settings" || s.Store == nil || !isUserKeyAuthError(err) {
		return false
	}
	uid := db.UserIDFromContext(ctx)
	if uid == "" {
		uid = db.DefaultUserID
	}
	uidMu := s.userQuotaLock(uid)
	uidMu.Lock()
	defer uidMu.Unlock()
	curKey, kErr := s.Store.GetSetting(ctx, settingGeminiKey)
	if kErr != nil || strings.TrimSpace(curKey) == "" {
		return true
	}
	_ = s.Store.SetSetting(ctx, settingGeminiKeyStatus, "invalid")
	return true
}

// markUserKeyInvalidIfMatching marks the user's saved key invalid only if it still
// matches usedKey, preventing a late failure from poisoning a newly rotated or deleted key
// (including keys that share a masked prefix/suffix fingerprint).
func (s *Server) markUserKeyInvalidIfMatching(ctx context.Context, keySource, usedKey string, err error) (handled bool) {
	if err == nil || keySource != "settings" || s.Store == nil || !isUserKeyAuthError(err) {
		return false
	}
	uid := db.UserIDFromContext(ctx)
	if uid == "" {
		uid = db.DefaultUserID
	}
	usedKey = strings.TrimSpace(usedKey)
	if usedKey == "" {
		return true
	}
	uidMu := s.userQuotaLock(uid)
	uidMu.Lock()
	defer uidMu.Unlock()
	curKey, kErr := s.Store.GetSetting(ctx, settingGeminiKey)
	if kErr != nil || strings.TrimSpace(curKey) == "" {
		return true
	}
	plain, dErr := s.decryptUserAPIKey(ctx, curKey)
	if dErr != nil || subtle.ConstantTimeCompare([]byte(strings.TrimSpace(plain)), []byte(usedKey)) != 1 {
		return true
	}
	_ = s.Store.SetSetting(ctx, settingGeminiKeyStatus, "invalid")
	return true
}

func writeCodeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{
		"error": crypto.RedactSecrets(msg),
		"code":  code,
	})
}

func (s *Server) encryptUserAPIKey(ctx context.Context, plaintext string) (string, error) {
	plaintext = strings.TrimSpace(plaintext)
	if plaintext == "" {
		return "", nil
	}
	uid := db.UserIDFromContext(ctx)
	if uid == "" {
		uid = db.DefaultUserID
	}
	if s.VaultErr != nil {
		return "", s.VaultErr
	}
	if s.Vault == nil {
		if isFirebaseAuthMode(s.Cfg.AuthMode) || isFirestoreBackend(s.Cfg.StorageBackend) {
			return "", errors.New("BYOK encryption vault unavailable: KEY_ENCRYPTION_SECRET is required")
		}
		return plaintext, nil
	}
	return s.Vault.Encrypt(uid, settingGeminiKey, plaintext)
}

func (s *Server) decryptUserAPIKey(ctx context.Context, stored string) (string, error) {
	stored = strings.TrimSpace(stored)
	if stored == "" {
		return "", nil
	}
	uid := db.UserIDFromContext(ctx)
	if uid == "" {
		uid = db.DefaultUserID
	}
	if s.VaultErr != nil {
		return "", s.VaultErr
	}
	if s.Vault == nil {
		if isFirebaseAuthMode(s.Cfg.AuthMode) || isFirestoreBackend(s.Cfg.StorageBackend) {
			return "", errors.New("BYOK encryption vault unavailable: KEY_ENCRYPTION_SECRET is required")
		}
		return stored, nil
	}
	return s.Vault.Decrypt(uid, settingGeminiKey, stored)
}

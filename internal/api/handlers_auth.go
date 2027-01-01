package api

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jpaquay/shelfbox/internal/auth"
	"github.com/jpaquay/shelfbox/internal/crypto"
	"github.com/jpaquay/shelfbox/internal/db"
)

const maxFirebaseIDTokenLen = 16 << 10

func (s *Server) handleAuthConfig(w http.ResponseWriter, r *http.Request) {
	mode := strings.ToLower(strings.TrimSpace(s.Cfg.AuthMode))
	if mode == "" {
		mode = s.Cfg.AuthMode
	}
	resp := map[string]any{
		"auth_mode": mode,
	}
	if isFirebaseAuthMode(s.Cfg.AuthMode) {
		authDomain := strings.TrimSpace(s.Cfg.FirebaseAuthDomain)
		if authDomain == "" && s.Cfg.FirebaseProjectID != "" {
			authDomain = s.Cfg.FirebaseProjectID + ".firebaseapp.com"
		}
		resp["firebase"] = map[string]string{
			"apiKey":     s.Cfg.FirebaseAPIKey,
			"authDomain": authDomain,
			"projectId":  s.Cfg.FirebaseProjectID,
			"appId":      s.Cfg.FirebaseAppID,
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleAuthMe(w http.ResponseWriter, r *http.Request) {
	if !isFirebaseAuthMode(s.Cfg.AuthMode) {
		writeJSON(w, http.StatusOK, map[string]any{
			"auth_mode":     "none",
			"authenticated": true,
			"user":          nil,
		})
		return
	}
	user := auth.UserFromContext(r.Context())
	if user == nil && s.Auth != nil {
		if u, ok := s.Auth.UserFromRequest(r); ok {
			user = u
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"auth_mode":     "firebase",
		"authenticated": user != nil,
		"user":          user,
	})
}

func (s *Server) handleAuthSession(w http.ResponseWriter, r *http.Request) {
	if !isFirebaseAuthMode(s.Cfg.AuthMode) || s.Auth == nil || s.Auth.Verifier == nil {
		writeError(w, http.StatusBadRequest, "firebase authentication is not enabled")
		return
	}
	if s.AuthLimiter != nil && !s.AuthLimiter.Allow("auth:"+clientIPFromRequest(r)) {
		writeCodeError(w, http.StatusTooManyRequests, "RATE_LIMITED", "Too many authentication attempts. Please try again shortly.")
		return
	}
	if r.Body == nil {
		writeError(w, http.StatusBadRequest, "id_token is required")
		return
	}
	var body struct {
		IDToken string `json:"id_token"`
	}
	limited := http.MaxBytesReader(w, r.Body, 64<<10)
	dec := json.NewDecoder(limited)
	if err := dec.Decode(&body); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "request body exceeds limit")
			return
		}
		writeError(w, http.StatusBadRequest, "id_token is required")
		return
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "request body exceeds limit")
			return
		}
		writeError(w, http.StatusBadRequest, "unexpected trailing JSON data")
		return
	}
	idToken := strings.TrimSpace(body.IDToken)
	if idToken == "" || len(idToken) > maxFirebaseIDTokenLen {
		writeError(w, http.StatusBadRequest, "id_token is required")
		return
	}
	user, err := s.Auth.Verifier.Verify(r.Context(), idToken)
	if err != nil || user == nil {
		if err != nil {
			log.Printf("auth session token verification failed: %v", crypto.RedactSecrets(err.Error()))
		}
		writeError(w, http.StatusUnauthorized, "invalid Firebase ID token")
		return
	}
	if s.isIDTokenRevoked(r.Context(), user) {
		writeError(w, http.StatusUnauthorized, "session has been revoked; please sign in again")
		return
	}
	if err := s.Auth.SetSessionCookie(w, r, *user); err != nil {
		log.Printf("auth session cookie creation failed: %v", crypto.RedactSecrets(err.Error()))
		writeError(w, http.StatusInternalServerError, "failed to create session")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated": true,
		"user":          user,
	})
}

func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	if s == nil {
		writeError(w, http.StatusServiceUnavailable, "authentication unavailable")
		return
	}
	if isFirebaseAuthMode(s.Cfg.AuthMode) && s.Store != nil {
		user := auth.UserFromContext(r.Context())
		if user == nil && s.Auth != nil {
			if u, ok := s.Auth.UserFromRequest(r); ok {
				user = u
			}
		}
		if user != nil && user.UID != "" {
			uCtx := db.WithUserID(r.Context(), user.UID)
			// Serialize per-UID read-modify-write so concurrent logouts cannot regress
			// the revocation watermark. Lock order: revocationLock -> revocationCacheMu.
			revMu := s.revocationLock(user.UID)
			revMu.Lock()
			revokedAfter := time.Now().UnixNano()
			prevRaw, gErr := s.Store.GetSetting(uCtx, settingSessionRevokedAfter)
			if gErr != nil {
				revMu.Unlock()
				log.Printf("auth logout session revocation read failed: %v", crypto.RedactSecrets(gErr.Error()))
				writeError(w, http.StatusServiceUnavailable, "failed to revoke session")
				return
			}
			if prev, pErr := strconv.ParseInt(strings.TrimSpace(prevRaw), 10, 64); pErr == nil && prev >= revokedAfter {
				if prev < math.MaxInt64 {
					revokedAfter = prev + 1
				} else {
					revokedAfter = math.MaxInt64
				}
			}
			err := s.Store.SetSetting(uCtx, settingSessionRevokedAfter, strconv.FormatInt(revokedAfter, 10))
			s.invalidateRevocationCache(user.UID)
			revMu.Unlock()
			if err != nil {
				log.Printf("auth logout session revocation persist failed: %v", crypto.RedactSecrets(err.Error()))
				writeError(w, http.StatusServiceUnavailable, "failed to revoke session")
				return
			}
		}
	}
	if s.Auth != nil {
		s.Auth.ClearSessionCookie(w, r)
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

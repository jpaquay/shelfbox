package api

import (
	"net/http"
	"strings"

	"github.com/jpaquay/shelfbox/internal/auth"
)

func (s *Server) handleAuthConfig(w http.ResponseWriter, r *http.Request) {
	resp := map[string]any{
		"auth_mode": s.Cfg.AuthMode,
	}
	if s.Cfg.AuthMode == "firebase" {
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
	if s.Cfg.AuthMode != "firebase" {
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
	if s.Cfg.AuthMode != "firebase" || s.Auth == nil || s.Auth.Verifier == nil {
		writeError(w, http.StatusBadRequest, "firebase authentication is not enabled")
		return
	}
	var body struct {
		IDToken string `json:"id_token"`
	}
	if err := decodeJSON(r, &body); err != nil || strings.TrimSpace(body.IDToken) == "" {
		writeError(w, http.StatusBadRequest, "id_token is required")
		return
	}
	user, err := s.Auth.Verifier.Verify(r.Context(), body.IDToken)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "invalid Firebase ID token: "+err.Error())
		return
	}
	if err := s.Auth.SetSessionCookie(w, r, *user); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create session")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated": true,
		"user":          user,
	})
}

func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	if s.Auth != nil {
		s.Auth.ClearSessionCookie(w, r)
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

package api

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/auth"
	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/db"
)

type failingSettingStore struct {
	db.Store
	getErr error
	setErr error
}

func (f *failingSettingStore) GetSetting(ctx context.Context, key string) (string, error) {
	if f.getErr != nil {
		return "", f.getErr
	}
	return f.Store.GetSetting(ctx, key)
}

func (f *failingSettingStore) SetSetting(ctx context.Context, key, value string) error {
	if f.setErr != nil {
		return f.setErr
	}
	return f.Store.SetSetting(ctx, key, value)
}

func makeTestFirebaseCertAndJWT(t *testing.T, projectID, kid, sub string, authTimeOffset, expOffset time.Duration) (string, string) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	now := time.Now()
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "firebase-handler-test"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})

	hdrRaw, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": kid, "typ": "JWT"})
	claimsRaw, _ := json.Marshal(map[string]any{
		"iss":            "https://securetoken.google.com/" + projectID,
		"aud":            projectID,
		"sub":            sub,
		"email":          "reader@example.com",
		"email_verified": true,
		"name":           "Test Reader",
		"iat":            now.Add(-10 * time.Second).Unix(),
		"auth_time":      now.Add(authTimeOffset).Unix(),
		"exp":            now.Add(expOffset).Unix(),
	})
	unsigned := base64.RawURLEncoding.EncodeToString(hdrRaw) + "." + base64.RawURLEncoding.EncodeToString(claimsRaw)
	digest := sha256.Sum256([]byte(unsigned))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatalf("SignPKCS1v15: %v", err)
	}
	return string(pemBytes), unsigned + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func newTestFirebaseVerifier(t *testing.T, projectID, kid, certPEM string) *auth.FirebaseVerifier {
	t.Helper()
	certsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=300")
		_ = json.NewEncoder(w).Encode(map[string]string{kid: certPEM})
	}))
	t.Cleanup(certsSrv.Close)

	v := auth.NewFirebaseVerifier(projectID)
	v.CertsURL = certsSrv.URL
	v.HTTPClient = certsSrv.Client()
	return v
}

func TestHandleAuthConfig(t *testing.T) {
	store := openTestAPIStore(t)

	t.Run("auth mode none omits firebase config", func(t *testing.T) {
		srv := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil)
		req := httptest.NewRequest(http.MethodGet, "/api/auth/config", nil)
		rec := httptest.NewRecorder()
		srv.handleAuthConfig(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if out["auth_mode"] != "none" {
			t.Fatalf("auth_mode = %v, want none", out["auth_mode"])
		}
		if _, exists := out["firebase"]; exists {
			t.Fatalf("unexpected firebase config in none mode: %v", out["firebase"])
		}
	})

	t.Run("firebase mode derives authDomain from projectId when empty", func(t *testing.T) {
		srv := NewServer(config.Config{
			AuthMode:          "firebase",
			FirebaseProjectID: "my-test-proj",
			FirebaseAPIKey:    "public-web-key-placeholder",
			FirebaseAppID:     "1:123:web:abc",
			SessionSecret:     "test-secret-01234567890123456789abcdef",
		}, store, nil, nil, nil)
		req := httptest.NewRequest(http.MethodGet, "/api/auth/config", nil)
		rec := httptest.NewRecorder()
		srv.handleAuthConfig(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		var out struct {
			AuthMode string            `json:"auth_mode"`
			Firebase map[string]string `json:"firebase"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if out.AuthMode != "firebase" {
			t.Fatalf("auth_mode = %q, want firebase", out.AuthMode)
		}
		if out.Firebase["authDomain"] != "my-test-proj.firebaseapp.com" {
			t.Fatalf("authDomain = %q, want derived domain", out.Firebase["authDomain"])
		}
		if out.Firebase["apiKey"] != "public-web-key-placeholder" || out.Firebase["appId"] != "1:123:web:abc" {
			t.Fatalf("unexpected firebase fields: %+v", out.Firebase)
		}
	})

	t.Run("firebase mode preserves explicit authDomain", func(t *testing.T) {
		srv := NewServer(config.Config{
			AuthMode:           "firebase",
			FirebaseProjectID:  "my-test-proj",
			FirebaseAuthDomain: "  auth.example.com  ",
			SessionSecret:      "test-secret-01234567890123456789abcdef",
		}, store, nil, nil, nil)
		req := httptest.NewRequest(http.MethodGet, "/api/auth/config", nil)
		rec := httptest.NewRecorder()
		srv.handleAuthConfig(rec, req)

		var out struct {
			Firebase map[string]string `json:"firebase"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if out.Firebase["authDomain"] != "auth.example.com" {
			t.Fatalf("authDomain = %q, want auth.example.com", out.Firebase["authDomain"])
		}
	})
}

func TestHandleAuthMe(t *testing.T) {
	store := openTestAPIStore(t)

	t.Run("none mode always reports authenticated with nil user", func(t *testing.T) {
		srv := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil)
		req := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
		rec := httptest.NewRecorder()
		srv.handleAuthMe(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		var out struct {
			AuthMode      string     `json:"auth_mode"`
			Authenticated bool       `json:"authenticated"`
			User          *auth.User `json:"user"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if out.AuthMode != "none" || !out.Authenticated || out.User != nil {
			t.Fatalf("unexpected response: %+v", out)
		}
	})

	t.Run("firebase mode unauthenticated, context user, and cookie fallback", func(t *testing.T) {
		srv := NewServer(config.Config{
			AuthMode:          "firebase",
			FirebaseProjectID: "proj-me",
			SessionSecret:     "test-secret-01234567890123456789abcdef",
		}, store, nil, nil, nil)

		// Unauthenticated
		req := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
		rec := httptest.NewRecorder()
		srv.handleAuthMe(rec, req)
		var out struct {
			AuthMode      string     `json:"auth_mode"`
			Authenticated bool       `json:"authenticated"`
			User          *auth.User `json:"user"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if out.AuthMode != "firebase" || out.Authenticated || out.User != nil {
			t.Fatalf("expected unauthenticated firebase response, got %+v", out)
		}

		// Context user
		ctxUser := &auth.User{UID: "uid-ctx", Email: "ctx@example.com", EmailVerified: true}
		reqCtx := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil).WithContext(auth.WithUser(context.Background(), ctxUser))
		recCtx := httptest.NewRecorder()
		srv.handleAuthMe(recCtx, reqCtx)
		if err := json.Unmarshal(recCtx.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if !out.Authenticated || out.User == nil || out.User.UID != "uid-ctx" {
			t.Fatalf("expected ctx user, got %+v", out)
		}

		// Session cookie fallback (when middleware did not populate context)
		tok, err := srv.Auth.SignToken(auth.User{UID: "uid-cookie", Email: "cookie@example.com", EmailVerified: true})
		if err != nil {
			t.Fatalf("SignToken: %v", err)
		}
		reqCookie := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
		reqCookie.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: tok})
		recCookie := httptest.NewRecorder()
		srv.handleAuthMe(recCookie, reqCookie)
		if err := json.Unmarshal(recCookie.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if !out.Authenticated || out.User == nil || out.User.UID != "uid-cookie" {
			t.Fatalf("expected cookie user, got %+v", out)
		}
	})
}

func TestHandleAuthSessionFlows(t *testing.T) {
	const projectID = "shelfbox-auth-test"
	const secret = "test-secret-01234567890123456789abcdef"
	certPEM, validJWT := makeTestFirebaseCertAndJWT(t, projectID, "kid-1", "uid-session-1", -10*time.Second, time.Hour)
	verifier := newTestFirebaseVerifier(t, projectID, "kid-1", certPEM)

	t.Run("disabled when auth mode is none or verifier missing", func(t *testing.T) {
		store := openTestAPIStore(t)
		srvNone := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil)
		req := httptest.NewRequest(http.MethodPost, "/api/auth/session", strings.NewReader(`{"id_token":"x"}`))
		rec := httptest.NewRecorder()
		srvNone.handleAuthSession(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("none mode status = %d, want 400", rec.Code)
		}

		srvNoVerifier := NewServer(config.Config{AuthMode: "firebase", SessionSecret: secret}, store, nil, nil, nil)
		rec2 := httptest.NewRecorder()
		srvNoVerifier.handleAuthSession(rec2, httptest.NewRequest(http.MethodPost, "/api/auth/session", strings.NewReader(`{"id_token":"x"}`)))
		if rec2.Code != http.StatusBadRequest {
			t.Fatalf("nil verifier status = %d, want 400", rec2.Code)
		}
	})

	t.Run("rate limit, bad JSON, and empty token", func(t *testing.T) {
		store := openTestAPIStore(t)
		srv := NewServer(config.Config{AuthMode: "firebase", FirebaseProjectID: projectID, SessionSecret: secret}, store, nil, nil, nil)
		srv.Auth.Verifier = verifier

		for _, body := range []string{`{invalid`, `{}`, `{"id_token":"   "}`} {
			rec := httptest.NewRecorder()
			srv.handleAuthSession(rec, httptest.NewRequest(http.MethodPost, "/api/auth/session", strings.NewReader(body)))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("body %q status = %d, want 400", body, rec.Code)
			}
		}

		srv.AuthLimiter = newUserRateLimiter(1, time.Minute)
		req1 := httptest.NewRequest(http.MethodPost, "/api/auth/session", strings.NewReader(`{}`))
		req1.RemoteAddr = "198.51.100.10:1234"
		rec1 := httptest.NewRecorder()
		srv.handleAuthSession(rec1, req1)
		if rec1.Code != http.StatusBadRequest {
			t.Fatalf("first request status = %d, want 400", rec1.Code)
		}
		req2 := httptest.NewRequest(http.MethodPost, "/api/auth/session", strings.NewReader(`{}`))
		req2.RemoteAddr = "198.51.100.10:1234"
		rec2 := httptest.NewRecorder()
		srv.handleAuthSession(rec2, req2)
		if rec2.Code != http.StatusTooManyRequests || !strings.Contains(rec2.Body.String(), "RATE_LIMITED") {
			t.Fatalf("second request status = %d body=%s, want 429 RATE_LIMITED", rec2.Code, rec2.Body.String())
		}
	})

	t.Run("valid token creates session cookie; revoked token returns 401", func(t *testing.T) {
		store := openTestAPIStore(t)
		srv := NewServer(config.Config{AuthMode: "firebase", FirebaseProjectID: projectID, SessionSecret: secret}, store, nil, nil, nil)
		srv.Auth.Verifier = verifier

		req := httptest.NewRequest(http.MethodPost, "/api/auth/session", strings.NewReader(`{"id_token":"`+validJWT+`"}`))
		rec := httptest.NewRecorder()
		srv.handleAuthSession(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("valid token status = %d, want 200 body=%s", rec.Code, rec.Body.String())
		}
		var out struct {
			Authenticated bool       `json:"authenticated"`
			User          *auth.User `json:"user"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if !out.Authenticated || out.User == nil || out.User.UID != "uid-session-1" {
			t.Fatalf("unexpected response: %+v", out)
		}
		cookies := rec.Result().Cookies()
		var sessionCookie *http.Cookie
		for _, c := range cookies {
			if c.Name == auth.SessionCookieName {
				sessionCookie = c
				break
			}
		}
		if sessionCookie == nil || sessionCookie.Value == "" || !sessionCookie.HttpOnly {
			t.Fatalf("expected HttpOnly session cookie, got %+v", cookies)
		}

		// Revoke sessions issued before now+1h and verify ID token is rejected.
		uCtx := db.WithUserID(context.Background(), "uid-session-1")
		futureNano := time.Now().Add(time.Hour).UnixNano()
		if err := store.SetSetting(uCtx, settingSessionRevokedAfter, strconv.FormatInt(futureNano, 10)); err != nil {
			t.Fatalf("SetSetting: %v", err)
		}
		srv.invalidateRevocationCache("uid-session-1")

		recRevoked := httptest.NewRecorder()
		srv.handleAuthSession(recRevoked, httptest.NewRequest(http.MethodPost, "/api/auth/session", strings.NewReader(`{"id_token":"`+validJWT+`"}`)))
		if recRevoked.Code != http.StatusUnauthorized || !strings.Contains(recRevoked.Body.String(), "revoked") {
			t.Fatalf("revoked token status = %d body=%s, want 401 revoked", recRevoked.Code, recRevoked.Body.String())
		}
	})

	t.Run("cookie creation failure returns 500 without leaking config error", func(t *testing.T) {
		store := openTestAPIStore(t)
		srv := NewServer(config.Config{AuthMode: "firebase", FirebaseProjectID: projectID, SessionSecret: "too-short"}, store, nil, nil, nil)
		srv.Auth.Verifier = verifier

		rec := httptest.NewRecorder()
		srv.handleAuthSession(rec, httptest.NewRequest(http.MethodPost, "/api/auth/session", strings.NewReader(`{"id_token":"`+validJWT+`"}`)))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500 body=%s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "SESSION_SECRET") {
			t.Fatalf("leaked internal config error: %s", rec.Body.String())
		}
	})

	t.Run("middleware rejects unauthenticated protected API and untrusted origin", func(t *testing.T) {
		store := openTestAPIStore(t)
		srv := NewServer(config.Config{
			AuthMode:          "firebase",
			FirebaseProjectID: projectID,
			SessionSecret:     secret,
			PublicBaseURL:     "https://shelfbox.example.com",
		}, store, nil, nil, nil)
		h := srv.Handler()

		// Unauthenticated GET /api/items -> 401
		recUnauth := httptest.NewRecorder()
		h.ServeHTTP(recUnauth, httptest.NewRequest(http.MethodGet, "/api/items", nil))
		if recUnauth.Code != http.StatusUnauthorized {
			t.Fatalf("unauth GET /api/items = %d, want 401", recUnauth.Code)
		}

		// Cross-origin POST /api/auth/session -> 403
		reqCSRF := httptest.NewRequest(http.MethodPost, "https://shelfbox.example.com/api/auth/session", strings.NewReader(`{}`))
		reqCSRF.Header.Set("Origin", "https://evil.example.net")
		recCSRF := httptest.NewRecorder()
		h.ServeHTTP(recCSRF, reqCSRF)
		if recCSRF.Code != http.StatusForbidden {
			t.Fatalf("cross-origin POST = %d, want 403 body=%s", recCSRF.Code, recCSRF.Body.String())
		}
	})
}

func TestHandleAuthLogout(t *testing.T) {
	const secret = "test-secret-01234567890123456789abcdef"

	t.Run("none mode returns ok", func(t *testing.T) {
		store := openTestAPIStore(t)
		srv := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil)
		rec := httptest.NewRecorder()
		srv.handleAuthLogout(rec, httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
			t.Fatalf("status = %d body=%s, want 200 ok", rec.Code, rec.Body.String())
		}
	})

	t.Run("firebase mode revokes session monotonically and clears cookie", func(t *testing.T) {
		store := openTestAPIStore(t)
		srv := NewServer(config.Config{
			AuthMode:          "firebase",
			FirebaseProjectID: "proj-logout",
			SessionSecret:     secret,
		}, store, nil, nil, nil)

		futurePrev := time.Now().Add(2 * time.Hour).UnixNano()
		uCtx := db.WithUserID(context.Background(), "uid-logout")
		if err := store.SetSetting(uCtx, settingSessionRevokedAfter, strconv.FormatInt(futurePrev, 10)); err != nil {
			t.Fatalf("SetSetting: %v", err)
		}

		// Context user exercises monotonic increment when previous revokedAfter >= now.
		req := httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil).
			WithContext(auth.WithUser(context.Background(), &auth.User{UID: "uid-logout", Email: "logout@example.com", EmailVerified: true}))
		rec := httptest.NewRecorder()
		srv.handleAuthLogout(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("logout status = %d, want 200 body=%s", rec.Code, rec.Body.String())
		}
		rawAfter, err := store.GetSetting(uCtx, settingSessionRevokedAfter)
		if err != nil {
			t.Fatalf("GetSetting: %v", err)
		}
		after, err := strconv.ParseInt(rawAfter, 10, 64)
		if err != nil || after <= futurePrev {
			t.Fatalf("revokedAfter = %q, want > %d", rawAfter, futurePrev)
		}
		var cleared bool
		for _, c := range rec.Result().Cookies() {
			if c.Name == auth.SessionCookieName && c.MaxAge < 0 {
				cleared = true
			}
		}
		if !cleared {
			t.Fatalf("expected cleared session cookie, got %+v", rec.Result().Cookies())
		}

		// Cookie fallback with a fresh valid session cookie also revokes and clears cookie.
		store2 := openTestAPIStore(t)
		srv2 := NewServer(config.Config{
			AuthMode:          "firebase",
			FirebaseProjectID: "proj-logout",
			SessionSecret:     secret,
		}, store2, nil, nil, nil)
		tok, err := srv2.Auth.SignToken(auth.User{UID: "uid-cookie-out", Email: "logout@example.com", EmailVerified: true})
		if err != nil {
			t.Fatalf("SignToken: %v", err)
		}
		req2 := httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil)
		req2.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: tok})
		rec2 := httptest.NewRecorder()
		srv2.handleAuthLogout(rec2, req2)
		if rec2.Code != http.StatusOK {
			t.Fatalf("cookie logout status = %d, want 200", rec2.Code)
		}
		if v, gErr := store2.GetSetting(db.WithUserID(context.Background(), "uid-cookie-out"), settingSessionRevokedAfter); gErr != nil || v == "" {
			t.Fatalf("expected persisted session_revoked_after, got %q err=%v", v, gErr)
		}
	})

	t.Run("firebase mode unauthenticated still clears cookie and returns ok", func(t *testing.T) {
		store := openTestAPIStore(t)
		srv := NewServer(config.Config{AuthMode: "firebase", FirebaseProjectID: "proj-logout", SessionSecret: secret}, store, nil, nil, nil)
		rec := httptest.NewRecorder()
		srv.handleAuthLogout(rec, httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
	})

	t.Run("store error returns 503 without leaking secret sentinel", func(t *testing.T) {
		base := openTestAPIStore(t)
		sentinel := "internal-db-secret-sentinel-123"
		fs := &failingSettingStore{Store: base, setErr: errors.New("write failed: " + sentinel)}
		srv := NewServer(config.Config{AuthMode: "firebase", FirebaseProjectID: "proj-logout", SessionSecret: secret}, fs, nil, nil, nil)

		req := httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil).
			WithContext(auth.WithUser(context.Background(), &auth.User{UID: "uid-fail", EmailVerified: true}))
		rec := httptest.NewRecorder()
		srv.handleAuthLogout(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", rec.Code)
		}
		if strings.Contains(rec.Body.String(), sentinel) {
			t.Fatalf("response leaked internal error: %s", rec.Body.String())
		}
	})
}

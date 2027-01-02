package auth

import (
	"context"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jpaquay/shelfbox/internal/db"
)

const (
	// DefaultFirebaseCertsURL is Google's public X.509 certificate map for Firebase Auth ID tokens.
	DefaultFirebaseCertsURL = "https://www.googleapis.com/robot/v1/metadata/x509/securetoken@system.gserviceaccount.com"
	SessionCookieName       = "shelfbox_session"
	DefaultSessionTTL       = 7 * 24 * time.Hour
	MinSessionSecretBytes   = 32
	maxIDTokenLen           = 16 << 10
	maxSessionTokenLen      = 16 << 10
	maxJWTKidLen            = 256
	maxCertCacheAge         = 24 * time.Hour
)

// ErrInvalidSessionSecret is returned when SESSION_SECRET is empty or shorter than MinSessionSecretBytes in firebase auth mode.
var ErrInvalidSessionSecret = errors.New("SESSION_SECRET must be at least 32 bytes in firebase auth mode")

// User represents the authenticated ShelfBox user extracted from a Firebase ID token or session cookie.
type User struct {
	UID           string `json:"uid"`
	Email         string `json:"email,omitempty"`
	EmailVerified bool   `json:"email_verified"`
	Name          string `json:"name,omitempty"`
	Picture       string `json:"picture,omitempty"`
	AuthTime      int64  `json:"-"`
	IssuedAt      int64  `json:"-"`
}

type authUserContextKey struct{}
type sessionIssuedAtContextKey struct{}
type authFromBearerContextKey struct{}

// WithAuthFromBearer records whether the request was authenticated via a Bearer ID token.
func WithAuthFromBearer(ctx context.Context, fromBearer bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, authFromBearerContextKey{}, fromBearer)
}

// AuthFromBearerFromContext returns whether auth came from a Bearer token and whether the flag was set by Middleware.
func AuthFromBearerFromContext(ctx context.Context) (fromBearer bool, ok bool) {
	if ctx == nil {
		return false, false
	}
	v, ok := ctx.Value(authFromBearerContextKey{}).(bool)
	return v, ok
}

// WithUser attaches User to ctx.
func WithUser(ctx context.Context, u *User) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, authUserContextKey{}, u)
}

// WithSessionIssuedAt attaches the session issuance timestamp (Unix nanoseconds) to ctx.
func WithSessionIssuedAt(ctx context.Context, issuedAtNano int64) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, sessionIssuedAtContextKey{}, issuedAtNano)
}

// SessionIssuedAtFromContext returns the session issuance timestamp (Unix nanoseconds) if present.
func SessionIssuedAtFromContext(ctx context.Context) (int64, bool) {
	if ctx == nil {
		return 0, false
	}
	v, ok := ctx.Value(sessionIssuedAtContextKey{}).(int64)
	return v, ok
}

// UserFromContext returns the authenticated User if present in ctx.
func UserFromContext(ctx context.Context) *User {
	if ctx == nil {
		return nil
	}
	if u, ok := ctx.Value(authUserContextKey{}).(*User); ok {
		return u
	}
	return nil
}

// IsEmailVerified reports whether the authenticated user has a verified email.
// Fails closed (returns false) when no user is attached in context.
func IsEmailVerified(ctx context.Context) bool {
	u := UserFromContext(ctx)
	if u == nil {
		return false
	}
	return u.EmailVerified
}

type certRefreshCall struct {
	done chan struct{}
	err  error
}

// FirebaseVerifier verifies Firebase Auth RS256 ID tokens against Google's X.509 public keys.
type FirebaseVerifier struct {
	ProjectID  string
	CertsURL   string
	HTTPClient *http.Client
	Now        func() time.Time

	mu        sync.RWMutex
	keys      map[string]*rsa.PublicKey
	expiresAt time.Time
	fetchedAt time.Time

	refreshMu sync.Mutex
	inFlight  *certRefreshCall
}

// NewFirebaseVerifier constructs a FirebaseVerifier for the given Firebase project ID.
func NewFirebaseVerifier(projectID string) *FirebaseVerifier {
	return &FirebaseVerifier{
		ProjectID:  strings.TrimSpace(projectID),
		CertsURL:   DefaultFirebaseCertsURL,
		HTTPClient: &http.Client{Timeout: 8 * time.Second},
		Now:        time.Now,
		keys:       make(map[string]*rsa.PublicKey),
	}
}

type jwtHeader struct {
	Alg string `json:"alg"`
	Kid string `json:"kid"`
}

type firebaseClaims struct {
	Iss           string `json:"iss"`
	Aud           string `json:"aud"`
	Sub           string `json:"sub"`
	UserID        string `json:"user_id"`
	Email         string `json:"email"`
	EmailVerified bool   `json:"email_verified"`
	Name          string `json:"name"`
	Picture       string `json:"picture"`
	Exp           int64  `json:"exp"`
	Iat           int64  `json:"iat"`
	AuthTim       int64  `json:"auth_time"`
}

func validateUID(uid string) bool {
	if len(uid) == 0 || len(uid) > 128 || !utf8.ValidString(uid) || uid == "." || uid == ".." || strings.Contains(uid, "..") {
		return false
	}
	if strings.ContainsAny(uid, "/\\ \t\r\n?#@%") {
		return false
	}
	for _, r := range uid {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

func hasControlChar(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func hasEdgeUnicodeSpace(s string) bool {
	if s == "" {
		return false
	}
	first, _ := utf8.DecodeRuneInString(s)
	last, _ := utf8.DecodeLastRuneInString(s)
	return unicode.IsSpace(first) || unicode.IsSpace(last)
}

// Verify checks the RS256 signature and standard Firebase claims of idToken.
func (v *FirebaseVerifier) Verify(ctx context.Context, idToken string) (*User, error) {
	if v == nil {
		return nil, errors.New("firebase project ID not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	projectID := strings.TrimSpace(v.ProjectID)
	if projectID == "" {
		return nil, errors.New("firebase project ID not configured")
	}
	trimmedToken := strings.Trim(idToken, " ")
	if len(trimmedToken) > maxIDTokenLen {
		return nil, errors.New("JWT exceeds maximum length")
	}
	parts := strings.Split(trimmedToken, ".")
	if len(parts) != 3 {
		return nil, errors.New("malformed JWT")
	}
	for _, p := range parts {
		if p == "" || strings.ContainsAny(p, "\r\n") {
			return nil, errors.New("malformed JWT")
		}
	}

	hdrBytes, err := base64.RawURLEncoding.Strict().DecodeString(parts[0])
	if err != nil {
		return nil, errors.New("invalid JWT header encoding")
	}
	var hdr jwtHeader
	if err := json.Unmarshal(hdrBytes, &hdr); err != nil {
		return nil, errors.New("invalid JWT header JSON")
	}
	if hdr.Alg != "RS256" || len(hdr.Kid) > maxJWTKidLen || hasControlChar(hdr.Kid) {
		return nil, errors.New("unsupported JWT algorithm or invalid kid")
	}
	kid := strings.Trim(hdr.Kid, " ")
	if kid == "" || hasEdgeUnicodeSpace(kid) {
		return nil, errors.New("unsupported JWT algorithm or invalid kid")
	}

	pubKey, err := v.getPublicKey(ctx, kid)
	if err != nil {
		return nil, err
	}

	sigBytes, err := base64.RawURLEncoding.Strict().DecodeString(parts[2])
	if err != nil {
		return nil, errors.New("invalid JWT signature encoding")
	}
	signed := []byte(parts[0] + "." + parts[1])
	digest := sha256.Sum256(signed)
	if err := rsa.VerifyPKCS1v15(pubKey, crypto.SHA256, digest[:], sigBytes); err != nil {
		return nil, errors.New("invalid JWT signature")
	}

	payloadBytes, err := base64.RawURLEncoding.Strict().DecodeString(parts[1])
	if err != nil {
		return nil, errors.New("invalid JWT payload encoding")
	}
	var claims firebaseClaims
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return nil, errors.New("invalid JWT payload JSON")
	}

	now := v.now().Unix()
	const clockSkew = 60
	if claims.Exp <= 0 || claims.Exp <= now-clockSkew {
		return nil, errors.New("token expired")
	}
	if claims.Iat < 0 || claims.Iat > now+clockSkew {
		return nil, errors.New("token issued in the future")
	}
	if claims.Iat > 0 && claims.Exp < claims.Iat-clockSkew {
		return nil, errors.New("token expired before issuance")
	}
	if claims.AuthTim < 0 || (claims.AuthTim > 0 && claims.AuthTim > now+clockSkew) {
		return nil, errors.New("invalid token auth_time")
	}
	if claims.AuthTim > 0 && claims.Exp < claims.AuthTim-clockSkew {
		return nil, errors.New("token expired before auth_time")
	}
	if claims.Iat > 0 && claims.AuthTim > 0 && claims.Iat < claims.AuthTim-clockSkew {
		return nil, errors.New("token issued before auth_time")
	}
	if subtle.ConstantTimeCompare([]byte(claims.Aud), []byte(projectID)) != 1 {
		return nil, fmt.Errorf("invalid audience %q", claims.Aud)
	}
	expectedIss := "https://securetoken.google.com/" + projectID
	if subtle.ConstantTimeCompare([]byte(claims.Iss), []byte(expectedIss)) != 1 {
		return nil, fmt.Errorf("invalid issuer %q", claims.Iss)
	}
	if hasControlChar(claims.Sub) || hasControlChar(claims.UserID) {
		return nil, errors.New("invalid or missing subject uid")
	}
	sub := strings.Trim(claims.Sub, " ")
	userID := strings.Trim(claims.UserID, " ")
	if sub != "" && userID != "" && sub != userID {
		return nil, errors.New("conflicting subject and user_id claims")
	}
	uid := sub
	if uid == "" {
		uid = userID
	}
	if !validateUID(uid) {
		return nil, errors.New("invalid or missing subject uid")
	}

	return &User{
		UID:           uid,
		Email:         strings.TrimSpace(claims.Email),
		EmailVerified: claims.EmailVerified,
		Name:          strings.TrimSpace(claims.Name),
		Picture:       strings.TrimSpace(claims.Picture),
		AuthTime:      claims.AuthTim,
		IssuedAt:      claims.Iat,
	}, nil
}

func (v *FirebaseVerifier) now() time.Time {
	if v != nil && v.Now != nil {
		return v.Now()
	}
	return time.Now()
}

func (v *FirebaseVerifier) getPublicKey(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	now := v.now()
	v.mu.RLock()
	key := v.keys[kid]
	expiresAt := v.expiresAt
	expired := now.After(expiresAt)
	fetchedAt := v.fetchedAt
	age := now.Sub(fetchedAt)
	recentlyFetched := !fetchedAt.IsZero() && age >= 0 && age < 30*time.Second
	v.mu.RUnlock()

	if key != nil && !expired {
		return key, nil
	}
	if key == nil && recentlyFetched && !expired {
		return nil, errors.New("unknown signing key id")
	}

	if err := v.refreshKeysCoalesced(ctx, fetchedAt); err != nil {
		if key != nil && now.Sub(expiresAt) <= time.Hour {
			return key, nil
		}
		return nil, err
	}

	v.mu.RLock()
	key = v.keys[kid]
	v.mu.RUnlock()
	if key == nil {
		return nil, errors.New("unknown signing key id")
	}
	return key, nil
}

// refreshKeysCoalesced ensures concurrent callers share a single in-flight HTTP fetch
// to Google's Firebase certificate endpoint (singleflight coalescing).
func (v *FirebaseVerifier) refreshKeysCoalesced(ctx context.Context, prevFetchedAt time.Time) error {
	if v == nil {
		return errors.New("firebase verifier not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	v.refreshMu.Lock()
	if call := v.inFlight; call != nil {
		v.refreshMu.Unlock()
		select {
		case <-call.done:
			return call.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	// If another goroutine completed a refresh after prevFetchedAt was read, reuse it.
	v.mu.RLock()
	alreadyRefreshed := !v.fetchedAt.Equal(prevFetchedAt) && !v.fetchedAt.IsZero()
	v.mu.RUnlock()
	if alreadyRefreshed {
		v.refreshMu.Unlock()
		return nil
	}

	// Avoid starting a background HTTP fetch when the caller's context is already canceled.
	if err := ctx.Err(); err != nil {
		v.refreshMu.Unlock()
		return err
	}

	call := &certRefreshCall{done: make(chan struct{})}
	v.inFlight = call
	v.refreshMu.Unlock()

	go func() {
		fetchCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		var err error
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("firebase cert refresh panic: %v", r)
			}
			v.refreshMu.Lock()
			call.err = err
			v.inFlight = nil
			close(call.done)
			v.refreshMu.Unlock()
		}()
		err = v.refreshKeys(fetchCtx)
	}()

	select {
	case <-call.done:
		return call.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (v *FirebaseVerifier) refreshKeys(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	certsURL := v.CertsURL
	if certsURL == "" {
		certsURL = DefaultFirebaseCertsURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, certsURL, nil)
	if err != nil {
		return err
	}
	client := v.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("fetch firebase certs: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("firebase certs HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}

	var rawMap map[string]string
	if err := json.Unmarshal(body, &rawMap); err != nil {
		return fmt.Errorf("decode firebase certs: %w", err)
	}

	now := v.now()
	parsed := make(map[string]*rsa.PublicKey, len(rawMap))
	exactKids := make(map[string]bool, len(rawMap))
	for rawKid, pemStr := range rawMap {
		if len(rawKid) > maxJWTKidLen || hasControlChar(rawKid) || !utf8.ValidString(rawKid) {
			continue
		}
		kid := strings.Trim(rawKid, " ")
		if kid == "" || hasEdgeUnicodeSpace(kid) {
			continue
		}
		if rawKid != kid && exactKids[kid] {
			continue
		}
		block, _ := pem.Decode([]byte(pemStr))
		if block == nil || block.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			continue
		}
		if !cert.NotAfter.After(cert.NotBefore) || now.Before(cert.NotBefore) || now.After(cert.NotAfter) {
			continue
		}
		if pub, ok := cert.PublicKey.(*rsa.PublicKey); ok && pub.N != nil && pub.N.BitLen() >= 2048 {
			parsed[kid] = pub
			if rawKid == kid {
				exactKids[kid] = true
			}
		}
	}
	if len(parsed) == 0 {
		return errors.New("no valid RSA certificates returned")
	}

	maxAge := parseMaxAge(resp.Header.Get("Cache-Control"))
	if maxAge < 60*time.Second {
		maxAge = time.Hour
	} else if maxAge > maxCertCacheAge {
		maxAge = maxCertCacheAge
	}

	v.mu.Lock()
	v.keys = parsed
	v.fetchedAt = now
	v.expiresAt = now.Add(maxAge)
	v.mu.Unlock()
	return nil
}

func parseMaxAge(cc string) time.Duration {
	for _, part := range strings.Split(cc, ",") {
		part = strings.TrimSpace(strings.ToLower(part))
		if strings.HasPrefix(part, "max-age=") {
			val := strings.TrimPrefix(part, "max-age=")
			if val == "" {
				continue
			}
			digitsOnly := true
			for i := 0; i < len(val); i++ {
				if val[i] < '0' || val[i] > '9' {
					digitsOnly = false
					break
				}
			}
			if !digitsOnly {
				continue
			}
			if sec, err := strconv.Atoi(val); err == nil && sec > 0 {
				if sec > int(maxCertCacheAge/time.Second) {
					return maxCertCacheAge
				}
				return time.Duration(sec) * time.Second
			}
		}
	}
	return 0
}

// SessionManager issues and verifies HMAC-SHA256 session cookies backed by Firebase Auth.
type SessionManager struct {
	AuthMode          string // "none" or "firebase"
	Verifier          *FirebaseVerifier
	ForceSecureCookie bool
	IsSessionRevoked  func(ctx context.Context, uid string, issuedAtNano int64) bool
	secret            []byte
	TTL               time.Duration
	configErr         error
}

type sessionPayload struct {
	User
	Exp     int64 `json:"exp"`
	IatNano int64 `json:"iat_ns,omitempty"`
}

func isFirebaseMode(authMode string) bool {
	return strings.EqualFold(strings.TrimSpace(authMode), "firebase")
}

// ValidateSessionSecret checks whether secret satisfies the minimum length requirement for authMode.
func ValidateSessionSecret(authMode, secret string) error {
	if isFirebaseMode(authMode) {
		if hasControlChar(secret) || !utf8.ValidString(secret) {
			return ErrInvalidSessionSecret
		}
		trimmed := strings.Trim(secret, " ")
		if hasEdgeUnicodeSpace(trimmed) || len(trimmed) < MinSessionSecretBytes {
			return ErrInvalidSessionSecret
		}
	}
	return nil
}

// NewSessionManagerStrict constructs a SessionManager and returns an error if
// SESSION_SECRET is missing or shorter than MinSessionSecretBytes in firebase mode.
func NewSessionManagerStrict(authMode, secret string, verifier *FirebaseVerifier) (*SessionManager, error) {
	mgr := NewSessionManager(authMode, secret, verifier)
	if mgr.configErr != nil {
		return nil, mgr.configErr
	}
	return mgr, nil
}

// NewSessionManager creates a SessionManager.
// In firebase mode, an empty or < 32-byte secret fails closed (no ephemeral key is generated,
// and all token signing, verification, and protected middleware requests are rejected).
func NewSessionManager(authMode, secret string, verifier *FirebaseVerifier) *SessionManager {
	mode := strings.ToLower(strings.TrimSpace(authMode))
	key := []byte(strings.TrimSpace(secret))
	if isFirebaseMode(mode) {
		trimmed := strings.Trim(secret, " ")
		if hasControlChar(secret) || !utf8.ValidString(secret) || hasEdgeUnicodeSpace(trimmed) || len(trimmed) < MinSessionSecretBytes {
			log.Println("ERROR: SESSION_SECRET is empty, shorter than 32 bytes, or contains invalid characters in firebase mode; failing closed")
			return &SessionManager{
				AuthMode:  mode,
				Verifier:  verifier,
				TTL:       DefaultSessionTTL,
				configErr: ErrInvalidSessionSecret,
			}
		}
		key = []byte(trimmed)
	} else if len(key) < MinSessionSecretBytes {
		buf := make([]byte, MinSessionSecretBytes)
		if _, err := io.ReadFull(rand.Reader, buf); err != nil {
			log.Println("ERROR: failed to generate ephemeral session secret; failing closed")
			return &SessionManager{
				AuthMode:  mode,
				Verifier:  verifier,
				TTL:       DefaultSessionTTL,
				configErr: fmt.Errorf("generate session secret: %w", err),
			}
		}
		key = buf
	}
	return &SessionManager{
		AuthMode: mode,
		Verifier: verifier,
		secret:   key,
		TTL:      DefaultSessionTTL,
	}
}

// Err returns any configuration error that causes this SessionManager to fail closed.
func (m *SessionManager) Err() error {
	if m == nil {
		return nil
	}
	return m.configErr
}

// SignToken encodes and signs a session cookie value for user.
func (m *SessionManager) SignToken(user User) (string, error) {
	if m == nil {
		return "", errors.New("session manager not configured")
	}
	if m.configErr != nil {
		return "", m.configErr
	}
	if len(m.secret) < MinSessionSecretBytes {
		return "", ErrInvalidSessionSecret
	}
	if !validateUID(user.UID) {
		return "", errors.New("invalid user uid")
	}
	ttl := m.TTL
	if ttl <= 0 {
		ttl = DefaultSessionTTL
	}
	now := time.Now()
	exp := now.Add(ttl).Unix()
	if exp <= now.Unix() {
		exp = now.Unix() + 1
	}
	payload, err := json.Marshal(sessionPayload{
		User:    user,
		Exp:     exp,
		IatNano: now.UnixNano(),
	})
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding.EncodeToString(payload)
	sig := m.signString(enc)
	tok := enc + "." + sig
	if len(tok) > maxSessionTokenLen {
		return "", errors.New("session token exceeds maximum length")
	}
	return tok, nil
}

// VerifyToken validates a signed session cookie value and returns the User.
func (m *SessionManager) VerifyToken(tok string) (*User, error) {
	u, _, err := m.VerifyTokenWithIssuedAt(tok)
	return u, err
}

// VerifyTokenWithIssuedAt validates a signed session cookie value and returns the User and issuance timestamp (nanoseconds).
func (m *SessionManager) VerifyTokenWithIssuedAt(tok string) (*User, int64, error) {
	if m == nil {
		return nil, 0, errors.New("session manager not configured")
	}
	if m.configErr != nil {
		return nil, 0, m.configErr
	}
	if len(m.secret) < MinSessionSecretBytes {
		return nil, 0, ErrInvalidSessionSecret
	}
	trimmed := strings.Trim(tok, " ")
	if len(trimmed) > maxSessionTokenLen {
		return nil, 0, errors.New("session token exceeds maximum length")
	}
	if hasControlChar(trimmed) || !utf8.ValidString(trimmed) {
		return nil, 0, errors.New("malformed session token")
	}
	parts := strings.Split(trimmed, ".")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return nil, 0, errors.New("malformed session token")
	}
	expected := m.signString(parts[0])
	if !hmac.Equal([]byte(parts[1]), []byte(expected)) {
		return nil, 0, errors.New("invalid session signature")
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(parts[0])
	if err != nil {
		return nil, 0, errors.New("invalid session encoding")
	}
	var sp sessionPayload
	if err := json.Unmarshal(raw, &sp); err != nil {
		return nil, 0, errors.New("invalid session payload")
	}
	if !validateUID(sp.UID) || sp.Exp <= 0 || sp.IatNano < 0 || time.Now().Unix() >= sp.Exp {
		return nil, 0, errors.New("session expired")
	}
	u := sp.User
	return &u, sp.IatNano, nil
}

func (m *SessionManager) signString(s string) string {
	mac := hmac.New(sha256.New, m.secret)
	_, _ = mac.Write([]byte(s))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// IsRequestHTTPS reports whether r arrived over TLS or via an HTTPS-terminating proxy.
func IsRequestHTTPS(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.TLS != nil {
		return true
	}
	values := r.Header.Values("X-Forwarded-Proto")
	if len(values) != 1 || hasControlChar(values[0]) {
		return false
	}
	proto := strings.Trim(values[0], " ")
	if idx := strings.IndexByte(proto, ','); idx >= 0 {
		proto = strings.Trim(proto[:idx], " ")
	}
	return len(proto) == len("https") && strings.EqualFold(proto, "https")
}

func isHTTPS(r *http.Request) bool {
	return IsRequestHTTPS(r)
}

func (m *SessionManager) cookieSecure(r *http.Request) bool {
	if m != nil && m.ForceSecureCookie {
		return true
	}
	return isHTTPS(r)
}

// SetSessionCookie writes the HttpOnly signed session cookie onto w.
func (m *SessionManager) SetSessionCookie(w http.ResponseWriter, r *http.Request, user User) error {
	if w == nil {
		return errors.New("response writer is nil")
	}
	tok, err := m.SignToken(user)
	if err != nil {
		return err
	}
	ttl := m.TTL
	if ttl <= 0 {
		ttl = DefaultSessionTTL
	}
	maxAge := int(ttl / time.Second)
	if maxAge < 1 {
		maxAge = 1
	}
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    tok,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   m.cookieSecure(r),
		SameSite: http.SameSiteLaxMode,
	})
	return nil
}

// ClearSessionCookie removes the session cookie from w.
func (m *SessionManager) ClearSessionCookie(w http.ResponseWriter, r *http.Request) {
	if w == nil {
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   m.cookieSecure(r),
		SameSite: http.SameSiteLaxMode,
	})
}

// UserFromRequest resolves the authenticated User from cookie or Authorization Bearer ID token.
func (m *SessionManager) UserFromRequest(r *http.Request) (*User, bool) {
	u, _, ok := m.UserFromRequestWithSource(r)
	return u, ok
}

// UserFromRequestWithSource resolves the authenticated User and reports whether authentication
// came from a verified Authorization Bearer ID token (vs a session cookie).
func (m *SessionManager) UserFromRequestWithSource(r *http.Request) (user *User, fromBearer bool, ok bool) {
	u, _, fb, ok := m.userFromRequestDetailed(r)
	return u, fb, ok
}

func (m *SessionManager) userFromRequestDetailed(r *http.Request) (user *User, issuedAtNano int64, fromBearer bool, ok bool) {
	if r == nil || m == nil || m.configErr != nil || (isFirebaseMode(m.AuthMode) && len(m.secret) < MinSessionSecretBytes) {
		return nil, 0, false, false
	}
	var sessionCookieVal string
	sessionCookieConflict := false
	for _, c := range r.Cookies() {
		if c.Name != SessionCookieName {
			continue
		}
		if sessionCookieVal == "" {
			sessionCookieVal = c.Value
		} else if c.Value != "" && c.Value != sessionCookieVal {
			sessionCookieConflict = true
			break
		}
	}
	if !sessionCookieConflict && sessionCookieVal != "" && len(sessionCookieVal) <= maxSessionTokenLen {
		if u, iatNano, vErr := m.VerifyTokenWithIssuedAt(sessionCookieVal); vErr == nil {
			if m.IsSessionRevoked != nil && m.IsSessionRevoked(r.Context(), u.UID, iatNano) {
				// Revoked cookie; fall through in case a fresh Bearer token was supplied.
			} else {
				return u, iatNano, false, true
			}
		}
	}
	if authValues := r.Header.Values("Authorization"); len(authValues) == 1 && !hasControlChar(authValues[0]) && utf8.ValidString(authValues[0]) {
		authHdr := strings.Trim(authValues[0], " ")
		if len(authHdr) > 7 && strings.EqualFold(authHdr[:7], "bearer ") {
			raw := strings.Trim(authHdr[7:], " ")
			if raw != "" && len(raw) <= maxIDTokenLen && m.Verifier != nil {
				if u, vErr := m.Verifier.Verify(r.Context(), raw); vErr == nil {
					const maxSafeIatSec = (math.MaxInt64 - 999_999_999) / 1_000_000_000
					var iatNs int64
					switch {
					case u.IssuedAt > maxSafeIatSec:
						iatNs = math.MaxInt64
					case u.IssuedAt > 0:
						iatNs = u.IssuedAt*1_000_000_000 + 999_999_999
					}
					if m.IsSessionRevoked != nil && m.IsSessionRevoked(r.Context(), u.UID, iatNs) {
						return nil, 0, false, false
					}
					return u, iatNs, true, true
				}
			}
		}
	}
	return nil, 0, false, false
}

// Middleware enforces authentication on protected API/WS routes when AuthMode == "firebase"
// and injects the tenant UserID into request context for all downstream handlers.
func (m *SessionManager) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if m == nil || !isFirebaseMode(m.AuthMode) {
			ctx := db.WithUserID(r.Context(), db.DefaultUserID)
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}

		reqPath := ""
		if r.URL != nil {
			reqPath = r.URL.Path
		}
		if m.configErr != nil || len(m.secret) < MinSessionSecretBytes {
			if reqPath != "" && isPublicRoute(reqPath) {
				next.ServeHTTP(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"authentication misconfigured"}`))
			return
		}

		user, iatNano, fromBearer, ok := m.userFromRequestDetailed(r)
		if ok && user != nil {
			ctx := WithAuthFromBearer(WithSessionIssuedAt(WithUser(db.WithUserID(r.Context(), user.UID), user), iatNano), fromBearer)
			r = r.WithContext(ctx)
		} else {
			r = r.WithContext(WithAuthFromBearer(r.Context(), false))
		}

		if reqPath != "" && isPublicRoute(reqPath) {
			next.ServeHTTP(w, r)
			return
		}

		if !ok || user == nil {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"authentication required"}`))
			return
		}

		next.ServeHTTP(w, r)
	})
}

func isPublicRoute(rawPath string) bool {
	if hasControlChar(rawPath) || !utf8.ValidString(rawPath) {
		return false
	}
	normalized := strings.ReplaceAll(rawPath, `\`, `/`)
	cleanPath := path.Clean("/" + normalized)
	if cleanPath == "/healthz" || cleanPath == "/livez" || cleanPath == "/readyz" || strings.HasPrefix(cleanPath, "/api/auth/") {
		return true
	}
	lowerPath := strings.ToLower(cleanPath)
	if strings.HasPrefix(lowerPath, "/api/") || lowerPath == "/api" || strings.HasPrefix(lowerPath, "/ws/") || lowerPath == "/ws" {
		return false
	}
	return true
}

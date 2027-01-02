package auth

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/db"
)

type roundTripFuncR118 func(*http.Request) (*http.Response, error)

func (fn roundTripFuncR118) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

func makeTestCertAndKeyR118(t *testing.T, now time.Time) (*rsa.PrivateKey, string) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(118),
		Subject:      pkix.Name{CommonName: "r118-test-signer"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("x509.CreateCertificate: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	return priv, string(pemBytes)
}

func signTestJWTR118(t *testing.T, priv *rsa.PrivateKey, hdr map[string]any, claims map[string]any) string {
	t.Helper()
	hb, err := json.Marshal(hdr)
	if err != nil {
		t.Fatalf("marshal header: %v", err)
	}
	cb, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("marshal claims: %v", err)
	}
	hEnc := base64.RawURLEncoding.EncodeToString(hb)
	cEnc := base64.RawURLEncoding.EncodeToString(cb)
	signed := hEnc + "." + cEnc
	digest := sha256.Sum256([]byte(signed))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatalf("rsa.SignPKCS1v15: %v", err)
	}
	return signed + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func TestFirebaseVerifierCoalesceAndErrorsR118(t *testing.T) {
	baseNow := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	priv, certPEM := makeTestCertAndKeyR118(t, baseNow)
	projectID := "shelfbox-r118-test"
	kid := "kid-r118-primary"

	certBody, err := json.Marshal(map[string]string{kid: certPEM})
	if err != nil {
		t.Fatalf("marshal certs: %v", err)
	}

	var fetchCount atomic.Int64
	gate := make(chan struct{})
	firstStarted := make(chan struct{}, 1)

	v := NewFirebaseVerifier(projectID)
	v.CertsURL = "https://certs.invalid/r118"
	v.Now = func() time.Time { return baseNow }
	v.HTTPClient = &http.Client{
		Transport: roundTripFuncR118(func(r *http.Request) (*http.Response, error) {
			n := fetchCount.Add(1)
			if n == 1 {
				select {
				case firstStarted <- struct{}{}:
				default:
				}
				<-gate
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Cache-Control": []string{"public, max-age=120"}},
				Body:       io.NopCloser(bytes.NewReader(certBody)),
			}, nil
		}),
	}

	validToken := signTestJWTR118(t, priv,
		map[string]any{"alg": "RS256", "kid": kid},
		map[string]any{
			"iss":            "https://securetoken.google.com/" + projectID,
			"aud":            projectID,
			"sub":            "uid-r118-valid",
			"email":          "reader@example.com",
			"email_verified": true,
			"iat":            baseNow.Add(-time.Minute).Unix(),
			"auth_time":      baseNow.Add(-2 * time.Minute).Unix(),
			"exp":            baseNow.Add(time.Hour).Unix(),
		},
	)

	const workers = 10
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			u, vErr := v.Verify(context.Background(), validToken)
			if vErr != nil {
				errCh <- vErr
				return
			}
			if u.UID != "uid-r118-valid" || !u.EmailVerified {
				errCh <- errors.New("unexpected user payload")
			}
		}()
	}

	// Wait until the single in-flight fetch starts, then verify a canceled caller exits promptly.
	select {
	case <-firstStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for cert fetch start")
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, cErr := v.Verify(canceledCtx, validToken); !errors.Is(cErr, context.Canceled) {
		t.Fatalf("expected context.Canceled for canceled waiter, got: %v", cErr)
	}

	close(gate)
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatalf("coalesced Verify failed: %v", e)
	}
	if got := fetchCount.Load(); got != 1 {
		t.Fatalf("expected singleflight fetchCount == 1, got %d", got)
	}

	// Verify claim edge rejections using cached key.
	badCases := []struct {
		name    string
		hdr     map[string]any
		claims  map[string]any
		wantErr string
	}{
		{
			name: "wrong alg",
			hdr:  map[string]any{"alg": "HS256", "kid": kid},
			claims: map[string]any{
				"iss": "https://securetoken.google.com/" + projectID,
				"aud": projectID,
				"sub": "uid-r118",
				"exp": baseNow.Add(time.Hour).Unix(),
			},
			wantErr: "unsupported JWT algorithm",
		},
		{
			name: "conflicting sub and user_id",
			hdr:  map[string]any{"alg": "RS256", "kid": kid},
			claims: map[string]any{
				"iss":     "https://securetoken.google.com/" + projectID,
				"aud":     projectID,
				"sub":     "uid-a",
				"user_id": "uid-b",
				"exp":     baseNow.Add(time.Hour).Unix(),
			},
			wantErr: "conflicting subject and user_id",
		},
		{
			name: "iat before auth_time",
			hdr:  map[string]any{"alg": "RS256", "kid": kid},
			claims: map[string]any{
				"iss":       "https://securetoken.google.com/" + projectID,
				"aud":       projectID,
				"sub":       "uid-r118",
				"iat":       baseNow.Add(-10 * time.Minute).Unix(),
				"auth_time": baseNow.Add(-1 * time.Minute).Unix(),
				"exp":       baseNow.Add(time.Hour).Unix(),
			},
			wantErr: "issued before auth_time",
		},
		{
			name: "uid containing double dot rejected",
			hdr:  map[string]any{"alg": "RS256", "kid": kid},
			claims: map[string]any{
				"iss": "https://securetoken.google.com/" + projectID,
				"aud": projectID,
				"sub": "uid..escape",
				"exp": baseNow.Add(time.Hour).Unix(),
			},
			wantErr: "invalid or missing subject uid",
		},
		{
			name: "invalid audience",
			hdr:  map[string]any{"alg": "RS256", "kid": kid},
			claims: map[string]any{
				"iss": "https://securetoken.google.com/" + projectID,
				"aud": "other-project",
				"sub": "uid-r118",
				"exp": baseNow.Add(time.Hour).Unix(),
			},
			wantErr: "invalid audience",
		},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			tok := signTestJWTR118(t, priv, tc.hdr, tc.claims)
			if _, vErr := v.Verify(context.Background(), tok); vErr == nil || !strings.Contains(vErr.Error(), tc.wantErr) {
				t.Fatalf("Verify() error = %v, want substring %q", vErr, tc.wantErr)
			}
		})
	}

	// Verify panic recovery inside refreshKeysCoalesced.
	panicVerifier := NewFirebaseVerifier(projectID)
	panicVerifier.CertsURL = "https://certs.invalid/panic"
	panicVerifier.Now = func() time.Time { return baseNow }
	panicVerifier.HTTPClient = &http.Client{
		Transport: roundTripFuncR118(func(r *http.Request) (*http.Response, error) {
			panic("boom-r118")
		}),
	}
	if _, pErr := panicVerifier.Verify(context.Background(), validToken); pErr == nil || !strings.Contains(pErr.Error(), "firebase cert refresh panic") {
		t.Fatalf("expected recovered panic error, got: %v", pErr)
	}

	// Verify stale-while-revalidate grace window (<= 1h) vs expired past grace (> 1h).
	nowMu := sync.RWMutex{}
	curNow := baseNow.Add(5 * time.Minute) // past 120s cache, within 1h grace
	v.Now = func() time.Time {
		nowMu.RLock()
		defer nowMu.RUnlock()
		return curNow
	}
	v.HTTPClient = &http.Client{
		Transport: roundTripFuncR118(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusBadGateway,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("down")),
			}, nil
		}),
	}
	if _, gErr := v.Verify(context.Background(), validToken); gErr != nil {
		t.Fatalf("expected stale key to succeed within 1h grace, got: %v", gErr)
	}

	nowMu.Lock()
	curNow = baseNow.Add(2 * time.Hour) // past 1h grace
	nowMu.Unlock()
	if _, gErr := v.Verify(context.Background(), validToken); gErr == nil || !strings.Contains(gErr.Error(), "HTTP 502") {
		t.Fatalf("expected refresh error past 1h grace, got: %v", gErr)
	}

	// parseMaxAge edge cases.
	if got := parseMaxAge("public, MAX-AGE=999999"); got != maxCertCacheAge {
		t.Fatalf("parseMaxAge cap = %v, want %v", got, maxCertCacheAge)
	}
	if got := parseMaxAge("no-store, max-age=-5, max-age=0"); got != 0 {
		t.Fatalf("parseMaxAge invalid = %v, want 0", got)
	}
}

func TestSessionManagerMiddlewareAndHeadersR118Race(t *testing.T) {
	// Nil context helper guards.
	if IsEmailVerified(nil) {
		t.Fatal("IsEmailVerified(nil) must return false")
	}
	if UserFromContext(nil) != nil {
		t.Fatal("UserFromContext(nil) must return nil")
	}
	if _, ok := SessionIssuedAtFromContext(nil); ok {
		t.Fatal("SessionIssuedAtFromContext(nil) must return ok=false")
	}
	if fb, ok := AuthFromBearerFromContext(nil); fb || ok {
		t.Fatalf("AuthFromBearerFromContext(nil) = (%v, %v), want (false, false)", fb, ok)
	}
	if !IsEmailVerified(WithUser(nil, &User{UID: "u-r118", EmailVerified: true})) {
		t.Fatal("WithUser(nil, verified) should attach verified user")
	}
	if ts, ok := SessionIssuedAtFromContext(WithSessionIssuedAt(nil, 12345)); !ok || ts != 12345 {
		t.Fatalf("WithSessionIssuedAt(nil, 12345) = (%d, %v)", ts, ok)
	}
	if fb, ok := AuthFromBearerFromContext(WithAuthFromBearer(nil, true)); !ok || !fb {
		t.Fatalf("WithAuthFromBearer(nil, true) = (%v, %v)", fb, ok)
	}

	// Strict constructor rejects invalid firebase secrets.
	for _, bad := range []string{"", "too-short-r118", strings.Repeat("a", 32) + "\x00", strings.Repeat("a", 32) + "\u00a0", string([]byte{0xff}) + strings.Repeat("a", 32)} {
		if _, err := NewSessionManagerStrict("firebase", bad, nil); !errors.Is(err, ErrInvalidSessionSecret) {
			t.Fatalf("NewSessionManagerStrict(%q) err = %v, want ErrInvalidSessionSecret", bad, err)
		}
	}

	// IsRequestHTTPS edge cases.
	if IsRequestHTTPS(nil) {
		t.Fatal("IsRequestHTTPS(nil) must be false")
	}
	tlsReq := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	tlsReq.TLS = &tls.ConnectionState{}
	if !IsRequestHTTPS(tlsReq) {
		t.Fatal("expected TLS request to be HTTPS")
	}
	fwdOK := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	fwdOK.Header.Set("X-Forwarded-Proto", "https, http")
	if !IsRequestHTTPS(fwdOK) {
		t.Fatal("expected X-Forwarded-Proto 'https, http' to be HTTPS")
	}
	fwdMulti := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	fwdMulti.Header.Add("X-Forwarded-Proto", "https")
	fwdMulti.Header.Add("X-Forwarded-Proto", "https")
	if IsRequestHTTPS(fwdMulti) {
		t.Fatal("expected duplicate X-Forwarded-Proto headers to return false")
	}

	// Set up offline verifier for Bearer fallback and IssuedAt clamping.
	baseNow := time.Now().UTC()
	priv, certPEM := makeTestCertAndKeyR118(t, baseNow)
	projectID := "shelfbox-mw-r118"
	kid := "kid-mw-r118"
	certBody, _ := json.Marshal(map[string]string{kid: certPEM})

	verifier := NewFirebaseVerifier(projectID)
	verifier.CertsURL = "https://certs.invalid/mw-r118"
	verifier.Now = func() time.Time { return baseNow }
	verifier.HTTPClient = &http.Client{
		Transport: roundTripFuncR118(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Cache-Control": []string{"max-age=300"}},
				Body:       io.NopCloser(bytes.NewReader(certBody)),
			}, nil
		}),
	}
	bearerTok := signTestJWTR118(t, priv,
		map[string]any{"alg": "RS256", "kid": kid},
		map[string]any{
			"iss": "https://securetoken.google.com/" + projectID,
			"aud": projectID,
			"sub": "uid-bearer-r118",
			"iat": baseNow.Unix(),
			"exp": baseNow.Add(time.Hour).Unix(),
		},
	)

	secret := "dummy-session-secret-r118-0123456789abcdef"
	mgr, err := NewSessionManagerStrict("firebase", secret, verifier)
	if err != nil {
		t.Fatalf("NewSessionManagerStrict: %v", err)
	}
	mgr.IsSessionRevoked = func(_ context.Context, uid string, _ int64) bool {
		return uid == "uid-revoked-r118"
	}

	tok1, err := mgr.SignToken(User{UID: "uid-cookie-1"})
	if err != nil {
		t.Fatalf("SignToken 1: %v", err)
	}
	tok2, err := mgr.SignToken(User{UID: "uid-cookie-2"})
	if err != nil {
		t.Fatalf("SignToken 2: %v", err)
	}
	revokedTok, err := mgr.SignToken(User{UID: "uid-revoked-r118"})
	if err != nil {
		t.Fatalf("SignToken revoked: %v", err)
	}

	// Conflicting cookies fall through to valid Bearer.
	reqConflict := httptest.NewRequest(http.MethodGet, "https://example.com/api/items", nil)
	reqConflict.AddCookie(&http.Cookie{Name: SessionCookieName, Value: tok1})
	reqConflict.AddCookie(&http.Cookie{Name: SessionCookieName, Value: tok2})
	reqConflict.Header.Set("Authorization", "Bearer "+bearerTok)
	if u, fb, ok := mgr.UserFromRequestWithSource(reqConflict); !ok || !fb || u.UID != "uid-bearer-r118" {
		t.Fatalf("conflicting cookies should fall back to bearer, got u=%v fb=%v ok=%v", u, fb, ok)
	}

	// Revoked cookie falls through to valid Bearer.
	reqRevoked := httptest.NewRequest(http.MethodGet, "https://example.com/api/items", nil)
	reqRevoked.AddCookie(&http.Cookie{Name: SessionCookieName, Value: revokedTok})
	reqRevoked.Header.Set("Authorization", "Bearer "+bearerTok)
	if u, fb, ok := mgr.UserFromRequestWithSource(reqRevoked); !ok || !fb || u.UID != "uid-bearer-r118" {
		t.Fatalf("revoked cookie should fall back to bearer, got u=%v fb=%v ok=%v", u, fb, ok)
	}

	// Duplicate Authorization headers rejected.
	reqDupAuth := httptest.NewRequest(http.MethodGet, "https://example.com/api/items", nil)
	reqDupAuth.Header.Add("Authorization", "Bearer "+bearerTok)
	reqDupAuth.Header.Add("Authorization", "Bearer "+bearerTok)
	if _, ok := mgr.UserFromRequest(reqDupAuth); ok {
		t.Fatal("duplicate Authorization headers should be rejected")
	}

	// Middleware routing & status checks.
	protected := mgr.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uid := db.UserIDFromContext(r.Context())
		w.Header().Set("X-Test-UID", uid)
		w.WriteHeader(http.StatusOK)
	}))

	misconf := NewSessionManager("firebase", "short", nil).Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	rec503 := httptest.NewRecorder()
	misconf.ServeHTTP(rec503, httptest.NewRequest(http.MethodGet, "/api/items", nil))
	if rec503.Code != http.StatusServiceUnavailable {
		t.Fatalf("misconfigured /api/items = %d, want 503", rec503.Code)
	}
	recHealth := httptest.NewRecorder()
	misconf.ServeHTTP(recHealth, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if recHealth.Code != http.StatusOK {
		t.Fatalf("misconfigured /healthz = %d, want 200", recHealth.Code)
	}

	// Verify huge IssuedAt (> maxSafeIatSec) clamps safely to math.MaxInt64 without overflow.
	hugeIat := int64(math.MaxInt64) - 100
	hugeIatTok := signTestJWTR118(t, priv,
		map[string]any{"alg": "RS256", "kid": kid},
		map[string]any{
			"iss": "https://securetoken.google.com/" + projectID,
			"aud": projectID,
			"sub": "uid-huge-iat-r118",
			"iat": hugeIat,
			"exp": int64(math.MaxInt64),
		},
	)
	verifierHuge := NewFirebaseVerifier(projectID)
	verifierHuge.Now = func() time.Time { return time.Unix(hugeIat, 0).UTC() }
	verifierHuge.keys[kid] = &priv.PublicKey
	verifierHuge.expiresAt = time.Unix(hugeIat+50, 0).UTC()
	mgrHuge, err := NewSessionManagerStrict("firebase", secret, verifierHuge)
	if err != nil {
		t.Fatalf("NewSessionManagerStrict huge: %v", err)
	}
	reqHuge := httptest.NewRequest(http.MethodGet, "https://example.com/api/items", nil)
	reqHuge.Header.Set("Authorization", "Bearer "+hugeIatTok)
	uHuge, iatNsHuge, fromBearerHuge, okHuge := mgrHuge.userFromRequestDetailed(reqHuge)
	if !okHuge || !fromBearerHuge || uHuge.UID != "uid-huge-iat-r118" || iatNsHuge != math.MaxInt64 {
		t.Fatalf("huge iat clamp got u=%v iatNs=%d fb=%v ok=%v, want iatNs=%d", uHuge, iatNsHuge, fromBearerHuge, okHuge, int64(math.MaxInt64))
	}

	for _, p := range []string{"/api/items", "/ws/voice", "/api/auth/../items", "/API/AUTH/login", "/api/items\x00"} {
		req := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
		req.URL.Path = p
		rec := httptest.NewRecorder()
		protected.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated %q = %d, want 401", p, rec.Code)
		}
	}

	// Concurrent -race stress over signing, verifying, cookies, and middleware.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				rec := httptest.NewRecorder()
				r := httptest.NewRequest(http.MethodGet, "https://example.com/api/items", nil)
				if sErr := mgr.SetSessionCookie(rec, r, User{UID: "uid-cookie-1", EmailVerified: true}); sErr != nil {
					t.Errorf("SetSessionCookie: %v", sErr)
					return
				}
				for _, c := range rec.Result().Cookies() {
					r.AddCookie(c)
				}
				out := httptest.NewRecorder()
				protected.ServeHTTP(out, r)
				if out.Code != http.StatusOK || out.Header().Get("X-Test-UID") != "uid-cookie-1" {
					t.Errorf("unexpected middleware response: code=%d uid=%q", out.Code, out.Header().Get("X-Test-UID"))
				}
				clearRec := httptest.NewRecorder()
				mgr.ClearSessionCookie(clearRec, r)
				_ = isPublicRoute("/api/auth/session")
			}
		}()
	}
	wg.Wait()
}

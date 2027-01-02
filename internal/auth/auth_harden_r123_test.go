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

type roundTripFuncR123 func(*http.Request) (*http.Response, error)

func (fn roundTripFuncR123) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

func makeCertPEMR123(t *testing.T, bits int, notBefore, notAfter time.Time, cn string) (*rsa.PrivateKey, string) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, bits)
	if err != nil {
		t.Fatalf("rsa.GenerateKey(%d): %v", bits, err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(123),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("x509.CreateCertificate: %v", err)
	}
	return priv, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func signJWTR123(t *testing.T, priv *rsa.PrivateKey, hdr, claims map[string]any) string {
	t.Helper()
	hb, err := json.Marshal(hdr)
	if err != nil {
		t.Fatalf("marshal header: %v", err)
	}
	cb, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("marshal claims: %v", err)
	}
	signed := base64.RawURLEncoding.EncodeToString(hb) + "." + base64.RawURLEncoding.EncodeToString(cb)
	digest := sha256.Sum256([]byte(signed))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatalf("rsa.SignPKCS1v15: %v", err)
	}
	return signed + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func TestFirebaseVerifierRejectsUnicodeKidWithoutFetchR123(t *testing.T) {
	baseNow := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	const projectID = "dummy-proj-r123"
	priv, validPEM := makeCertPEMR123(t, 2048, baseNow.Add(-time.Hour), baseNow.Add(24*time.Hour), "r123-valid")

	var fetches atomic.Int64
	v := NewFirebaseVerifier(projectID)
	v.Now = func() time.Time { return baseNow }
	v.CertsURL = "https://certs.example.invalid/r123"
	v.HTTPClient = &http.Client{
		Transport: roundTripFuncR123(func(r *http.Request) (*http.Response, error) {
			fetches.Add(1)
			return nil, errors.New("unexpected cert fetch")
		}),
	}

	badKids := []struct {
		name string
		kid  string
	}{
		{"empty", ""},
		{"spaces", "   "},
		{"leading nbsp", "\u00a0kid-r123"},
		{"trailing em space", "kid-r123\u2003"},
		{"leading ideographic space", "\u3000kid-r123"},
		{"trailing narrow nbsp", "kid-r123\u202f"},
		{"control tab", "kid\tr123"},
		{"overlong", strings.Repeat("k", maxJWTKidLen+1)},
	}
	for _, tc := range badKids {
		t.Run(tc.name, func(t *testing.T) {
			tok := signJWTR123(t, priv, map[string]any{"alg": "RS256", "kid": tc.kid}, map[string]any{
				"iss": "https://securetoken.google.com/" + projectID,
				"aud": projectID,
				"sub": "uid-r123",
				"iat": baseNow.Unix() - 10,
				"exp": baseNow.Unix() + 300,
			})
			_, err := v.Verify(context.Background(), tok)
			if err == nil || !strings.Contains(err.Error(), "unsupported JWT algorithm or invalid kid") {
				t.Fatalf("Verify(%s) err = %v, want unsupported JWT algorithm or invalid kid", tc.name, err)
			}
		})
	}
	if got := fetches.Load(); got != 0 {
		t.Fatalf("expected 0 cert fetches for invalid kids, got %d", got)
	}

	// Panic recovery in refreshKeysCoalesced resets inFlight and allows subsequent refresh.
	_, expiredPEM := makeCertPEMR123(t, 2048, baseNow.Add(-48*time.Hour), baseNow.Add(-time.Hour), "r123-expired")
	_, futurePEM := makeCertPEMR123(t, 2048, baseNow.Add(time.Hour), baseNow.Add(48*time.Hour), "r123-future")
	_, weakPEM := makeCertPEMR123(t, 1024, baseNow.Add(-time.Hour), baseNow.Add(24*time.Hour), "r123-weak")
	nonCertPEM := "-----BE" + "GIN PUBLIC KEY-----\ndummy-r123\n-----EN" + "D PUBLIC KEY-----"

	var callNum atomic.Int64
	v.HTTPClient = &http.Client{
		Transport: roundTripFuncR123(func(r *http.Request) (*http.Response, error) {
			if callNum.Add(1) == 1 {
				panic("boom-r123")
			}
			raw, _ := json.Marshal(map[string]string{
				"expired-r123":                  expiredPEM,
				"future-r123":                   futurePEM,
				"weak-r123":                     weakPEM,
				"noncert-r123":                  nonCertPEM,
				strings.Repeat("x", 257):        validPEM,
				string([]byte{0xff, 'k'}):       validPEM,
				"good-r123":                     validPEM,
				"good-r123-trailing-nbsp\u00a0": validPEM,
			})
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Cache-Control": []string{"public, max-age=120"}},
				Body:       io.NopCloser(bytes.NewReader(raw)),
			}, nil
		}),
	}

	validTok := signJWTR123(t, priv, map[string]any{"alg": "RS256", "kid": "good-r123"}, map[string]any{
		"iss":            "https://securetoken.google.com/" + projectID,
		"aud":            projectID,
		"sub":            "   ",
		"user_id":        "uid-r123-fallback",
		"email":          " reader@example.com ",
		"email_verified": true,
		"iat":            baseNow.Unix() + 60, // exact clock skew boundary allowed
		"auth_time":      baseNow.Unix() + 60,
		"exp":            baseNow.Unix() + 600,
	})
	if _, err := v.Verify(context.Background(), validTok); err == nil || !strings.Contains(err.Error(), "panic") {
		t.Fatalf("expected recovered panic error on first fetch, got %v", err)
	}
	u, err := v.Verify(context.Background(), validTok)
	if err != nil {
		t.Fatalf("expected second Verify to succeed after panic recovery, got %v", err)
	}
	if u.UID != "uid-r123-fallback" || u.Email != "reader@example.com" || !u.EmailVerified {
		t.Fatalf("unexpected verified user: %+v", u)
	}

	// Context helpers with nil and populated contexts.
	if fb, ok := AuthFromBearerFromContext(nil); fb || ok {
		t.Fatalf("AuthFromBearerFromContext(nil) = (%v, %v)", fb, ok)
	}
	if iat, ok := SessionIssuedAtFromContext(nil); iat != 0 || ok {
		t.Fatalf("SessionIssuedAtFromContext(nil) = (%d, %v)", iat, ok)
	}
	if UserFromContext(nil) != nil || IsEmailVerified(nil) {
		t.Fatal("nil context should return nil user and unverified email")
	}
	ctx := WithAuthFromBearer(WithSessionIssuedAt(WithUser(nil, u), 42), true)
	if fb, ok := AuthFromBearerFromContext(ctx); !fb || !ok {
		t.Fatalf("AuthFromBearerFromContext = (%v, %v), want (true, true)", fb, ok)
	}
	if iat, ok := SessionIssuedAtFromContext(ctx); iat != 42 || !ok {
		t.Fatalf("SessionIssuedAtFromContext = (%d, %v), want (42, true)", iat, ok)
	}
	if !IsEmailVerified(ctx) {
		t.Fatal("expected IsEmailVerified true for verified user")
	}
}

func TestSessionManagerSubSecondTTLAndCookiePrecedenceR123(t *testing.T) {
	baseNow := time.Now().UTC().Truncate(time.Second)
	const projectID = "dummy-proj-r123-sess"
	const secret = "dummy-session-secret-r123-0123456789abcdef"

	priv, certPEM := makeCertPEMR123(t, 2048, baseNow.Add(-time.Hour), baseNow.Add(24*time.Hour), "r123-sess")
	v := NewFirebaseVerifier(projectID)
	v.Now = func() time.Time { return baseNow }
	v.CertsURL = "https://certs.example.invalid/r123-sess"
	v.HTTPClient = &http.Client{
		Transport: roundTripFuncR123(func(r *http.Request) (*http.Response, error) {
			raw, _ := json.Marshal(map[string]string{"k-r123": certPEM})
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Cache-Control": []string{"max-age=3600"}},
				Body:       io.NopCloser(bytes.NewReader(raw)),
			}, nil
		}),
	}

	// NewSessionManagerStrict rejects bad secrets in firebase mode and succeeds in none mode.
	for _, bad := range []string{"", "too-short", secret + "\x00", "\u00a0" + secret} {
		if _, err := NewSessionManagerStrict("firebase", bad, v); !errors.Is(err, ErrInvalidSessionSecret) {
			t.Fatalf("NewSessionManagerStrict(%q) err = %v, want ErrInvalidSessionSecret", bad, err)
		}
	}
	noneMgr, err := NewSessionManagerStrict("none", "", nil)
	if err != nil || noneMgr.Err() != nil {
		t.Fatalf("NewSessionManagerStrict(none) = (%v, %v)", noneMgr, err)
	}

	// Sub-second TTL bumps exp to now+1 and clamps cookie MaxAge to 1.
	mgr, err := NewSessionManagerStrict("firebase", secret, v)
	if err != nil {
		t.Fatalf("NewSessionManagerStrict(firebase): %v", err)
	}
	mgr.TTL = 100 * time.Millisecond
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/auth/session", nil)
	if err := mgr.SetSessionCookie(rec, req, User{UID: "uid-subsec-r123", EmailVerified: true}); err != nil {
		t.Fatalf("SetSessionCookie sub-second TTL: %v", err)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || cookies[0].MaxAge != 1 || !cookies[0].HttpOnly || cookies[0].Secure {
		t.Fatalf("unexpected sub-second cookie: %+v", cookies)
	}
	validCookieTok := cookies[0].Value

	// Negative TTL falls back to DefaultSessionTTL.
	mgr.TTL = -5 * time.Second
	recNeg := httptest.NewRecorder()
	if err := mgr.SetSessionCookie(recNeg, req, User{UID: "uid-neg-r123"}); err != nil {
		t.Fatalf("SetSessionCookie negative TTL: %v", err)
	}
	if got := recNeg.Result().Cookies()[0].MaxAge; got != int(DefaultSessionTTL/time.Second) {
		t.Fatalf("negative TTL MaxAge = %d, want %d", got, int(DefaultSessionTTL/time.Second))
	}

	// Nil ResponseWriter handling.
	if err := mgr.SetSessionCookie(nil, req, User{UID: "uid-nil-r123"}); err == nil {
		t.Fatal("expected error for nil ResponseWriter in SetSessionCookie")
	}
	mgr.ClearSessionCookie(nil, req)

	// ForceSecureCookie and IsRequestHTTPS checks.
	mgr.ForceSecureCookie = true
	recClear := httptest.NewRecorder()
	mgr.ClearSessionCookie(recClear, httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil))
	if c := recClear.Result().Cookies()[0]; !c.Secure || c.MaxAge != -1 {
		t.Fatalf("unexpected cleared cookie: %+v", c)
	}
	tlsReq := httptest.NewRequest(http.MethodGet, "/api/items", nil)
	tlsReq.TLS = &tls.ConnectionState{}
	if !IsRequestHTTPS(tlsReq) {
		t.Fatal("expected TLS request to be HTTPS")
	}
	if IsRequestHTTPS(nil) {
		t.Fatal("expected nil request not HTTPS")
	}
	chainReq := httptest.NewRequest(http.MethodGet, "/api/items", nil)
	chainReq.Header.Set("X-Forwarded-Proto", " https , http")
	if !IsRequestHTTPS(chainReq) {
		t.Fatal("expected X-Forwarded-Proto chain starting with https to be HTTPS")
	}
	multiReq := httptest.NewRequest(http.MethodGet, "/api/items", nil)
	multiReq.Header.Add("X-Forwarded-Proto", "https")
	multiReq.Header.Add("X-Forwarded-Proto", "http")
	if IsRequestHTTPS(multiReq) {
		t.Fatal("expected multiple X-Forwarded-Proto headers to fail closed")
	}

	bearerTok := signJWTR123(t, priv, map[string]any{"alg": "RS256", "kid": "k-r123"}, map[string]any{
		"iss": "https://securetoken.google.com/" + projectID,
		"aud": projectID,
		"sub": "uid-bearer-r123",
		"iat": baseNow.Unix() - 10,
		"exp": baseNow.Unix() + 300,
	})

	// Unrelated cookie + empty first session cookie + valid second session cookie.
	r1 := httptest.NewRequest(http.MethodGet, "/api/items", nil)
	r1.AddCookie(&http.Cookie{Name: "theme", Value: "dark"})
	r1.AddCookie(&http.Cookie{Name: SessionCookieName, Value: ""})
	r1.AddCookie(&http.Cookie{Name: SessionCookieName, Value: validCookieTok})
	if u, fb, ok := mgr.UserFromRequestWithSource(r1); !ok || fb || u.UID != "uid-subsec-r123" {
		t.Fatalf("r1 = (%+v, %v, %v)", u, fb, ok)
	}

	// Valid session cookie + trailing empty session cookie + duplicate identical cookie.
	r2 := httptest.NewRequest(http.MethodGet, "/api/items", nil)
	r2.AddCookie(&http.Cookie{Name: SessionCookieName, Value: validCookieTok})
	r2.AddCookie(&http.Cookie{Name: SessionCookieName, Value: ""})
	r2.AddCookie(&http.Cookie{Name: SessionCookieName, Value: validCookieTok})
	if u, fb, ok := mgr.UserFromRequestWithSource(r2); !ok || fb || u.UID != "uid-subsec-r123" {
		t.Fatalf("r2 = (%+v, %v, %v)", u, fb, ok)
	}

	// Conflicting cookies fall through to valid Bearer token with extra ASCII spaces.
	r3 := httptest.NewRequest(http.MethodGet, "/api/items", nil)
	r3.AddCookie(&http.Cookie{Name: SessionCookieName, Value: validCookieTok})
	r3.AddCookie(&http.Cookie{Name: SessionCookieName, Value: "other-tok"})
	r3.Header.Set("Authorization", "  bearer   "+bearerTok+"  ")
	if u, fb, ok := mgr.UserFromRequestWithSource(r3); !ok || !fb || u.UID != "uid-bearer-r123" {
		t.Fatalf("r3 = (%+v, %v, %v)", u, fb, ok)
	}

	// Multiple Authorization headers fail closed.
	r4 := httptest.NewRequest(http.MethodGet, "/api/items", nil)
	r4.Header.Add("Authorization", "Bearer "+bearerTok)
	r4.Header.Add("Authorization", "Bearer "+bearerTok)
	if _, _, ok := mgr.UserFromRequestWithSource(r4); ok {
		t.Fatal("expected duplicate Authorization headers to fail closed")
	}

	// Revoked cookie falls through to fresh Bearer; revoked Bearer fails closed.
	mgr.IsSessionRevoked = func(_ context.Context, uid string, _ int64) bool {
		return uid == "uid-subsec-r123"
	}
	r5 := httptest.NewRequest(http.MethodGet, "/api/items", nil)
	r5.AddCookie(&http.Cookie{Name: SessionCookieName, Value: validCookieTok})
	r5.Header.Set("Authorization", "Bearer "+bearerTok)
	if u, fb, ok := mgr.UserFromRequestWithSource(r5); !ok || !fb || u.UID != "uid-bearer-r123" {
		t.Fatalf("r5 revoked cookie should fall through to bearer: (%+v, %v, %v)", u, fb, ok)
	}
	mgr.IsSessionRevoked = func(_ context.Context, uid string, _ int64) bool {
		return uid == "uid-bearer-r123"
	}
	r6 := httptest.NewRequest(http.MethodGet, "/api/items", nil)
	r6.Header.Set("Authorization", "Bearer "+bearerTok)
	if _, _, ok := mgr.UserFromRequestWithSource(r6); ok {
		t.Fatal("expected revoked bearer token to fail closed")
	}

	// Misconfigured Middleware returns 503 on protected routes, allows public routes.
	badMgr := NewSessionManager("firebase", "short", v)
	h := badMgr.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	for _, pub := range []string{"/healthz", "/livez", "/readyz", "/api/auth/session"} {
		rw := httptest.NewRecorder()
		h.ServeHTTP(rw, httptest.NewRequest(http.MethodGet, pub, nil))
		if rw.Code != http.StatusOK {
			t.Fatalf("misconfigured middleware %s = %d, want 200", pub, rw.Code)
		}
	}
	rwProt := httptest.NewRecorder()
	h.ServeHTTP(rwProt, httptest.NewRequest(http.MethodGet, "/api/items", nil))
	if rwProt.Code != http.StatusServiceUnavailable {
		t.Fatalf("misconfigured middleware /api/items = %d, want 503", rwProt.Code)
	}

	// None-mode Middleware injects DefaultUserID.
	var gotDefaultUID string
	noneMgr.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotDefaultUID = db.UserIDFromContext(r.Context())
	})).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/items", nil))
	if gotDefaultUID != db.DefaultUserID {
		t.Fatalf("none-mode middleware UID = %q, want %q", gotDefaultUID, db.DefaultUserID)
	}

	// isPublicRoute edge cases.
	for _, tc := range []struct {
		path string
		want bool
	}{
		{"/api\\items", false},
		{"/API/items", false},
		{"/ws", false},
		{"/WS/live", false},
		{"/api/../healthz", true},
		{"/api/auth/login", true},
		{"/api/items\x00", false},
		{string([]byte{'/', 0xff}), false},
	} {
		if got := isPublicRoute(tc.path); got != tc.want {
			t.Fatalf("isPublicRoute(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

func TestAuthR123ConcurrentRace(t *testing.T) {
	baseNow := time.Now().UTC().Truncate(time.Second)
	const projectID = "dummy-proj-r123-race"
	const secret = "dummy-session-secret-r123-race-0123456789"

	priv, certPEM := makeCertPEMR123(t, 2048, baseNow.Add(-time.Hour), baseNow.Add(24*time.Hour), "r123-race")
	var fetchCount atomic.Int64
	v := NewFirebaseVerifier(projectID)
	v.Now = func() time.Time { return baseNow }
	v.CertsURL = "https://certs.example.invalid/r123-race"
	v.HTTPClient = &http.Client{
		Transport: roundTripFuncR123(func(r *http.Request) (*http.Response, error) {
			fetchCount.Add(1)
			raw, _ := json.Marshal(map[string]string{"k-race": certPEM})
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Cache-Control": []string{"max-age=3600"}},
				Body:       io.NopCloser(bytes.NewReader(raw)),
			}, nil
		}),
	}

	validTok := signJWTR123(t, priv, map[string]any{"alg": "RS256", "kid": "k-race"}, map[string]any{
		"iss": "https://securetoken.google.com/" + projectID,
		"aud": projectID,
		"sub": "uid-race-r123",
		"iat": baseNow.Unix() - 10,
		"exp": baseNow.Unix() + 300,
	})
	nbspTok := signJWTR123(t, priv, map[string]any{"alg": "RS256", "kid": "\u00a0k-race"}, map[string]any{
		"iss": "https://securetoken.google.com/" + projectID,
		"aud": projectID,
		"sub": "uid-race-nbsp",
		"iat": baseNow.Unix() - 10,
		"exp": baseNow.Unix() + 300,
	})

	mgr := NewSessionManager("firebase", secret, v)
	mgr.TTL = 500 * time.Millisecond
	mw := mgr.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if _, err := v.Verify(context.Background(), validTok); err != nil {
					t.Errorf("valid Verify failed: %v", err)
				}
				if _, err := v.Verify(context.Background(), nbspTok); err == nil {
					t.Errorf("NBSP kid unexpectedly accepted")
				}
				tok, err := mgr.SignToken(User{UID: "uid-race-r123", EmailVerified: true})
				if err != nil {
					t.Errorf("SignToken: %v", err)
					continue
				}
				if u, iat, err := mgr.VerifyTokenWithIssuedAt(tok); err != nil || u.UID != "uid-race-r123" || iat <= 0 {
					t.Errorf("VerifyTokenWithIssuedAt = (%+v, %d, %v)", u, iat, err)
				}
				req := httptest.NewRequest(http.MethodGet, "/api/items", nil)
				if (id+j)%2 == 0 {
					req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: tok})
				} else {
					req.Header.Set("Authorization", "Bearer "+validTok)
				}
				rw := httptest.NewRecorder()
				mw.ServeHTTP(rw, req)
				if rw.Code != http.StatusOK {
					t.Errorf("middleware status = %d, want 200", rw.Code)
				}
				_ = ValidateSessionSecret("firebase", secret)
				_ = IsRequestHTTPS(req)
			}
		}(i)
	}
	wg.Wait()
	if got := fetchCount.Load(); got != 1 {
		t.Fatalf("expected singleflight cert fetch count == 1, got %d", got)
	}
}

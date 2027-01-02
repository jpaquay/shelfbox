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

type roundTripFuncR133 func(*http.Request) (*http.Response, error)

func (fn roundTripFuncR133) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

func makeRSACertPEMR133(t *testing.T, notBefore, notAfter time.Time, serial int64) (*rsa.PrivateKey, string) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: "dummy-cert-r133"},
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

func signJWTR133(t *testing.T, priv *rsa.PrivateKey, kid string, claims map[string]any) string {
	t.Helper()
	hb, err := json.Marshal(map[string]any{"alg": "RS256", "kid": kid})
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

func TestAuthHardenR133_SessionCookieConflictAndBearerIatClamp(t *testing.T) {
	t.Parallel()

	// Nil and empty context helpers fail closed.
	var nilCtx context.Context
	if fb, ok := AuthFromBearerFromContext(nilCtx); fb || ok {
		t.Fatalf("AuthFromBearerFromContext(nil) = (%v, %v), want (false, false)", fb, ok)
	}
	if fb, ok := AuthFromBearerFromContext(context.Background()); fb || ok {
		t.Fatalf("AuthFromBearerFromContext(bg) = (%v, %v), want (false, false)", fb, ok)
	}
	if iat, ok := SessionIssuedAtFromContext(nilCtx); iat != 0 || ok {
		t.Fatalf("SessionIssuedAtFromContext(nil) = (%d, %v), want (0, false)", iat, ok)
	}
	if IsEmailVerified(nilCtx) {
		t.Fatal("IsEmailVerified(nil) = true, want false")
	}
	if IsEmailVerified(WithUser(context.Background(), &User{UID: "u-r133", EmailVerified: false})) {
		t.Fatal("IsEmailVerified(unverified) = true, want false")
	}
	if !IsEmailVerified(WithUser(context.Background(), &User{UID: "u-r133", EmailVerified: true})) {
		t.Fatal("IsEmailVerified(verified) = false, want true")
	}
	if u := UserFromContext(WithUser(nilCtx, &User{UID: "u-nil-ctx"})); u == nil || u.UID != "u-nil-ctx" {
		t.Fatalf("WithUser(nil) roundtrip = %+v", u)
	}
	if iat, ok := SessionIssuedAtFromContext(WithSessionIssuedAt(nilCtx, 42)); !ok || iat != 42 {
		t.Fatalf("WithSessionIssuedAt(nil) roundtrip = (%d, %v)", iat, ok)
	}
	if fb, ok := AuthFromBearerFromContext(WithAuthFromBearer(nilCtx, true)); !ok || !fb {
		t.Fatalf("WithAuthFromBearer(nil) roundtrip = (%v, %v)", fb, ok)
	}

	const projectID = "dummy-proj-r133"
	const secret = "dummy-session-secret-r133-at-least-32-bytes"
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)

	priv, certPEM := makeRSACertPEMR133(t, now.Add(-time.Hour), now.Add(24*time.Hour), 1331)
	verifier := NewFirebaseVerifier(projectID)
	verifier.CertsURL = "https://certs.invalid/r133"
	verifier.Now = func() time.Time { return now }
	verifier.HTTPClient = &http.Client{
		Transport: roundTripFuncR133(func(_ *http.Request) (*http.Response, error) {
			raw, _ := json.Marshal(map[string]string{"kid-r133": certPEM})
			hdr := make(http.Header)
			hdr.Set("Cache-Control", "public, max-age=3600")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     hdr,
				Body:       io.NopCloser(bytes.NewReader(raw)),
			}, nil
		}),
	}

	mgr, err := NewSessionManagerStrict("firebase", secret, verifier)
	if err != nil {
		t.Fatalf("NewSessionManagerStrict: %v", err)
	}

	tokA, err := mgr.SignToken(User{UID: "user-a-r133", Email: "a@example.test", EmailVerified: true})
	if err != nil {
		t.Fatalf("SignToken A: %v", err)
	}
	tokB, err := mgr.SignToken(User{UID: "user-b-r133", Email: "b@example.test", EmailVerified: false})
	if err != nil {
		t.Fatalf("SignToken B: %v", err)
	}

	bearerTok := signJWTR133(t, priv, "kid-r133", map[string]any{
		"iss":            "https://securetoken.google.com/" + projectID,
		"aud":            projectID,
		"sub":            "bearer-r133",
		"email":          "bearer@example.test",
		"email_verified": true,
		"iat":            now.Unix() - 10,
		"exp":            now.Unix() + 600,
	})

	// Empty first cookie + valid second cookie accepts the valid cookie.
	req := httptest.NewRequest(http.MethodGet, "/api/items", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: ""})
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: tokA})
	if u, fb, ok := mgr.UserFromRequestWithSource(req); !ok || fb || u.UID != "user-a-r133" {
		t.Fatalf("empty+valid cookie = (%+v, %v, %v), want user-a-r133 cookie", u, fb, ok)
	}

	// Valid first cookie + empty second cookie accepts the valid cookie.
	req = httptest.NewRequest(http.MethodGet, "/api/items", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: tokA})
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: ""})
	if u, fb, ok := mgr.UserFromRequestWithSource(req); !ok || fb || u.UID != "user-a-r133" {
		t.Fatalf("valid+empty cookie = (%+v, %v, %v), want user-a-r133 cookie", u, fb, ok)
	}

	// Conflicting cookies without Bearer fail closed.
	req = httptest.NewRequest(http.MethodGet, "/api/items", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: tokA})
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: tokB})
	if _, _, ok := mgr.UserFromRequestWithSource(req); ok {
		t.Fatal("expected conflicting session cookies without Bearer to fail closed")
	}

	// Conflicting cookies with valid Bearer fall through to Bearer.
	req = httptest.NewRequest(http.MethodGet, "/api/items", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: tokA})
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: tokB})
	req.Header.Set("Authorization", "Bearer "+bearerTok)
	if u, fb, ok := mgr.UserFromRequestWithSource(req); !ok || !fb || u.UID != "bearer-r133" {
		t.Fatalf("conflicting cookies + Bearer = (%+v, %v, %v), want bearer-r133 bearer", u, fb, ok)
	}

	// Conflicting cookies with duplicate Authorization headers fail closed.
	req = httptest.NewRequest(http.MethodGet, "/api/items", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: tokA})
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: tokB})
	req.Header.Add("Authorization", "Bearer "+bearerTok)
	req.Header.Add("Authorization", "Bearer "+bearerTok)
	if _, _, ok := mgr.UserFromRequestWithSource(req); ok {
		t.Fatal("expected conflicting cookies + duplicate Authorization headers to fail closed")
	}

	// Revoked cookie falls through to unrevoked Bearer; revoked Bearer fails closed.
	var seenIat []int64
	mgr.IsSessionRevoked = func(_ context.Context, uid string, iatNs int64) bool {
		seenIat = append(seenIat, iatNs)
		return uid == "user-a-r133"
	}
	req = httptest.NewRequest(http.MethodGet, "/api/items", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: tokA})
	req.Header.Set("Authorization", "Bearer "+bearerTok)
	if u, fb, ok := mgr.UserFromRequestWithSource(req); !ok || !fb || u.UID != "bearer-r133" {
		t.Fatalf("revoked cookie + valid Bearer = (%+v, %v, %v)", u, fb, ok)
	}
	if len(seenIat) != 2 || seenIat[1] != (now.Unix()-10)*1_000_000_000+999_999_999 {
		t.Fatalf("unexpected iatNs sequence: %v", seenIat)
	}

	mgr.IsSessionRevoked = func(_ context.Context, uid string, _ int64) bool {
		return uid == "user-a-r133" || uid == "bearer-r133"
	}
	if _, _, ok := mgr.UserFromRequestWithSource(req); ok {
		t.Fatal("expected revoked cookie + revoked Bearer to fail closed")
	}

	// Verify Bearer iatNs saturation boundary without integer overflow.
	const maxSafeIatSec = (math.MaxInt64 - 999_999_999) / 1_000_000_000
	futureNow := time.Unix(maxSafeIatSec+10, 0)
	verifier.Now = func() time.Time { return futureNow }
	verifier.mu.Lock()
	verifier.expiresAt = futureNow.Add(time.Hour)
	verifier.fetchedAt = futureNow
	verifier.mu.Unlock()

	satTok := signJWTR133(t, priv, "kid-r133", map[string]any{
		"iss": "https://securetoken.google.com/" + projectID,
		"aud": projectID,
		"sub": "sat-r133",
		"iat": int64(maxSafeIatSec + 1),
		"exp": int64(maxSafeIatSec + 600),
	})
	var gotSatIat int64
	mgr.IsSessionRevoked = func(_ context.Context, _ string, iatNs int64) bool {
		gotSatIat = iatNs
		return false
	}
	req = httptest.NewRequest(http.MethodGet, "/api/items", nil)
	req.Header.Set("Authorization", "Bearer "+satTok)
	if u, _, ok := mgr.UserFromRequestWithSource(req); !ok || u.UID != "sat-r133" {
		t.Fatalf("saturated iat Bearer failed: (%+v, %v)", u, ok)
	}
	if gotSatIat != math.MaxInt64 {
		t.Fatalf("saturated iatNs = %d, want math.MaxInt64 (%d)", gotSatIat, int64(math.MaxInt64))
	}

	exactTok := signJWTR133(t, priv, "kid-r133", map[string]any{
		"iss": "https://securetoken.google.com/" + projectID,
		"aud": projectID,
		"sub": "exact-r133",
		"iat": int64(maxSafeIatSec),
		"exp": int64(maxSafeIatSec + 600),
	})
	req = httptest.NewRequest(http.MethodGet, "/api/items", nil)
	req.Header.Set("Authorization", "Bearer "+exactTok)
	if u, _, ok := mgr.UserFromRequestWithSource(req); !ok || u.UID != "exact-r133" {
		t.Fatalf("exact maxSafeIatSec Bearer failed: (%+v, %v)", u, ok)
	}
	if gotSatIat != maxSafeIatSec*1_000_000_000+999_999_999 {
		t.Fatalf("exact maxSafeIatSec iatNs = %d, want %d", gotSatIat, int64(maxSafeIatSec*1_000_000_000+999_999_999))
	}

	zeroIatTok := signJWTR133(t, priv, "kid-r133", map[string]any{
		"iss": "https://securetoken.google.com/" + projectID,
		"aud": projectID,
		"sub": "zero-iat-r133",
		"exp": int64(maxSafeIatSec + 600),
	})
	req = httptest.NewRequest(http.MethodGet, "/api/items", nil)
	req.Header.Set("Authorization", "Bearer "+zeroIatTok)
	if u, _, ok := mgr.UserFromRequestWithSource(req); !ok || u.UID != "zero-iat-r133" {
		t.Fatalf("zero iat Bearer failed: (%+v, %v)", u, ok)
	}
	if gotSatIat != 0 {
		t.Fatalf("zero iat iatNs = %d, want 0", gotSatIat)
	}
}

func TestAuthHardenR133_StaleGraceWindowAndPublicRouteBypass(t *testing.T) {
	t.Parallel()

	// ValidateSessionSecret and NewSessionManagerStrict boundary matrix.
	secret31 := strings.Repeat("a", MinSessionSecretBytes-1)
	secret32 := strings.Repeat("a", MinSessionSecretBytes)
	if err := ValidateSessionSecret("  Firebase ", secret31); !errors.Is(err, ErrInvalidSessionSecret) {
		t.Fatalf("31-byte secret err = %v, want ErrInvalidSessionSecret", err)
	}
	if err := ValidateSessionSecret("firebase", "  "+secret32+"  "); err != nil {
		t.Fatalf("padded 32-byte secret err = %v, want nil", err)
	}
	for _, bad := range []string{
		secret32 + "\n",
		"\u00a0" + secret32,
		secret32 + "\x07",
		secret32 + string([]byte{0xff}),
	} {
		if err := ValidateSessionSecret("firebase", bad); !errors.Is(err, ErrInvalidSessionSecret) {
			t.Fatalf("bad secret %q err = %v, want ErrInvalidSessionSecret", bad, err)
		}
		if _, err := NewSessionManagerStrict("firebase", bad, nil); !errors.Is(err, ErrInvalidSessionSecret) {
			t.Fatalf("NewSessionManagerStrict bad secret %q err = %v", bad, err)
		}
	}
	noneMgr, err := NewSessionManagerStrict("none", "short", nil)
	if err != nil || noneMgr.Err() != nil {
		t.Fatalf("none mode NewSessionManagerStrict failed: %v", err)
	}
	if tok, sErr := noneMgr.SignToken(User{UID: "u-none-r133"}); sErr != nil || tok == "" {
		t.Fatalf("none mode SignToken failed: %v", sErr)
	}

	// Stale grace window and empty-refresh preservation on FirebaseVerifier.
	const projectID = "dummy-proj-grace-r133"
	baseNow := time.Date(2027, 1, 2, 13, 0, 0, 0, time.UTC)
	priv, certPEM := makeRSACertPEMR133(t, baseNow.Add(-time.Hour), baseNow.Add(24*time.Hour), 1332)

	var curNow atomic.Int64
	curNow.Store(baseNow.Unix())
	var mode atomic.Int32 // 0=ok, 1=error, 2=empty map
	var fetches atomic.Int64

	v := NewFirebaseVerifier(projectID)
	v.CertsURL = "https://certs.invalid/grace-r133"
	v.Now = func() time.Time { return time.Unix(curNow.Load(), 0) }
	v.HTTPClient = &http.Client{
		Transport: roundTripFuncR133(func(_ *http.Request) (*http.Response, error) {
			fetches.Add(1)
			switch mode.Load() {
			case 1:
				return nil, errors.New("upstream unavailable")
			case 2:
				hdr := make(http.Header)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     hdr,
					Body:       io.NopCloser(strings.NewReader(`{}`)),
				}, nil
			default:
				raw, _ := json.Marshal(map[string]string{"kid-grace": certPEM})
				hdr := make(http.Header)
				hdr.Set("Cache-Control", "public, max-age=60")
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     hdr,
					Body:       io.NopCloser(bytes.NewReader(raw)),
				}, nil
			}
		}),
	}

	makeTok := func(exp int64) string {
		return signJWTR133(t, priv, "kid-grace", map[string]any{
			"iss": "https://securetoken.google.com/" + projectID,
			"aud": projectID,
			"sub": "user-grace-r133",
			"iat": curNow.Load() - 5,
			"exp": exp,
		})
	}

	// Prime cache.
	if _, err := v.Verify(context.Background(), makeTok(baseNow.Unix()+7200)); err != nil {
		t.Fatalf("prime Verify: %v", err)
	}
	if fetches.Load() != 1 {
		t.Fatalf("fetches after prime = %d, want 1", fetches.Load())
	}

	// Advance 30m past expiry (within 1h grace) with canceled ctx: no fetch, stale key succeeds.
	curNow.Store(baseNow.Add(31 * time.Minute).Unix())
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := v.Verify(canceledCtx, makeTok(baseNow.Unix()+7200)); err != nil {
		t.Fatalf("grace window canceled ctx Verify failed: %v", err)
	}
	if fetches.Load() != 1 {
		t.Fatalf("expected no fetch with canceled ctx, got %d", fetches.Load())
	}

	// Empty cert response fails refresh, but stale key still works inside grace window.
	mode.Store(2)
	if _, err := v.Verify(context.Background(), makeTok(baseNow.Unix()+7200)); err != nil {
		t.Fatalf("grace window empty-refresh Verify failed: %v", err)
	}
	if fetches.Load() != 2 {
		t.Fatalf("expected 1 failed empty refresh, got %d fetches", fetches.Load())
	}

	// Advance past 1h grace window (+62m after expiry) with upstream error: must fail closed.
	mode.Store(1)
	curNow.Store(baseNow.Add(63 * time.Minute).Unix())
	if _, err := v.Verify(context.Background(), makeTok(baseNow.Unix()+7200)); err == nil {
		t.Fatal("expected Verify past 1h grace window with failing refresh to fail closed")
	}

	// IsRequestHTTPS edge cases.
	var nilReq *http.Request
	if IsRequestHTTPS(nilReq) {
		t.Fatal("IsRequestHTTPS(nil) = true, want false")
	}
	if IsRequestHTTPS(&http.Request{}) {
		t.Fatal("IsRequestHTTPS(empty struct) = true, want false")
	}
	tlsReq := httptest.NewRequest(http.MethodGet, "/", nil)
	tlsReq.TLS = &tls.ConnectionState{}
	tlsReq.Header.Set("X-Forwarded-Proto", "http")
	if !IsRequestHTTPS(tlsReq) {
		t.Fatal("expected r.TLS != nil to return true regardless of X-Forwarded-Proto")
	}
	protoCases := []struct {
		headers []string
		want    bool
	}{
		{[]string{"  HTTPS , http"}, true},
		{[]string{"http, https"}, false},
		{[]string{"https", "https"}, false},
		{[]string{"https\r"}, false},
		{[]string{"\thttps"}, false},
		{[]string{"httpsx"}, false},
	}
	for _, tc := range protoCases {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		for _, h := range tc.headers {
			r.Header.Add("X-Forwarded-Proto", h)
		}
		if got := IsRequestHTTPS(r); got != tc.want {
			t.Fatalf("IsRequestHTTPS(%v) = %v, want %v", tc.headers, got, tc.want)
		}
	}

	// Middleware route normalization and misconfigured fail-closed checks.
	misMgr := NewSessionManager("firebase", "too-short", nil)
	if !errors.Is(misMgr.Err(), ErrInvalidSessionSecret) {
		t.Fatalf("expected ErrInvalidSessionSecret, got %v", misMgr.Err())
	}
	called := false
	misHandler := misMgr.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		if u := UserFromContext(r.Context()); u != nil {
			t.Errorf("expected nil user on misconfigured public pass-through, got %+v", u)
		}
		w.WriteHeader(http.StatusOK)
	}))
	for _, pub := range []string{"/healthz", "/livez", "/readyz", "/api/auth/session"} {
		called = false
		rec := httptest.NewRecorder()
		misHandler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, pub, nil))
		if rec.Code != http.StatusOK || !called {
			t.Fatalf("misconfigured public route %q = (%d, called=%v), want (200, true)", pub, rec.Code, called)
		}
	}
	for _, prot := range []string{"/api/auth", "/API/AUTH/login", "/api/auth/../items", "/ws/voice"} {
		rec := httptest.NewRecorder()
		misHandler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, prot, nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("misconfigured protected route %q = %d, want 503", prot, rec.Code)
		}
	}

	// Valid manager enforces protected routes including backslash path normalization and attaches user on public route.
	okMgr, _ := NewSessionManagerStrict("firebase", secret32, v)
	validCookieTok, _ := okMgr.SignToken(User{UID: "pub-user-r133", EmailVerified: true})
	var gotUID string
	var gotFromBearer bool
	var gotFlagOK bool
	okHandler := okMgr.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u := UserFromContext(r.Context()); u != nil {
			gotUID = u.UID
		}
		gotFromBearer, gotFlagOK = AuthFromBearerFromContext(r.Context())
		if gotUID != "" && db.UserIDFromContext(r.Context()) != gotUID {
			t.Errorf("db.UserIDFromContext mismatch")
		}
		w.WriteHeader(http.StatusOK)
	}))
	pubReq := httptest.NewRequest(http.MethodGet, "/api/auth/session", nil)
	pubReq.AddCookie(&http.Cookie{Name: SessionCookieName, Value: validCookieTok})
	rec := httptest.NewRecorder()
	okHandler.ServeHTTP(rec, pubReq)
	if rec.Code != http.StatusOK || gotUID != "pub-user-r133" || !gotFlagOK || gotFromBearer {
		t.Fatalf("public route with cookie = (code=%d uid=%q fb=%v ok=%v)", rec.Code, gotUID, gotFromBearer, gotFlagOK)
	}

	backslashReq := &http.Request{Method: http.MethodGet, Header: make(http.Header)}
	backslashReq.URL = httptest.NewRequest(http.MethodGet, "/", nil).URL
	backslashReq.URL.Path = `\api\items`
	rec = httptest.NewRecorder()
	okHandler.ServeHTTP(rec, backslashReq)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("backslash api route = %d, want 401", rec.Code)
	}
}

func TestAuthHardenR133_ConcurrentCookieBearerAndRefreshRace(t *testing.T) {
	t.Parallel()

	const projectID = "dummy-proj-race-r133"
	secret := strings.Repeat("s", MinSessionSecretBytes)
	baseNow := time.Date(2027, 1, 2, 14, 0, 0, 0, time.UTC)
	priv, certPEM := makeRSACertPEMR133(t, baseNow.Add(-time.Hour), baseNow.Add(24*time.Hour), 1333)

	var curNow atomic.Int64
	curNow.Store(baseNow.Unix())

	v := NewFirebaseVerifier(projectID)
	v.CertsURL = "https://certs.invalid/race-r133"
	v.Now = func() time.Time { return time.Unix(curNow.Load(), 0) }
	v.HTTPClient = &http.Client{
		Transport: roundTripFuncR133(func(_ *http.Request) (*http.Response, error) {
			raw, _ := json.Marshal(map[string]string{"kid-race": certPEM})
			hdr := make(http.Header)
			hdr.Set("Cache-Control", "public, max-age=120")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     hdr,
				Body:       io.NopCloser(bytes.NewReader(raw)),
			}, nil
		}),
	}

	mgr, err := NewSessionManagerStrict("firebase", secret, v)
	if err != nil {
		t.Fatalf("NewSessionManagerStrict: %v", err)
	}
	cookieTok, err := mgr.SignToken(User{UID: "race-cookie-r133", EmailVerified: true})
	if err != nil {
		t.Fatalf("SignToken: %v", err)
	}
	bearerTok := signJWTR133(t, priv, "kid-race", map[string]any{
		"iss": "https://securetoken.google.com/" + projectID,
		"aud": projectID,
		"sub": "race-bearer-r133",
		"iat": baseNow.Unix() - 5,
		"exp": baseNow.Unix() + 3600,
	})
	unknownTok := signJWTR133(t, priv, "kid-missing", map[string]any{
		"iss": "https://securetoken.google.com/" + projectID,
		"aud": projectID,
		"sub": "race-miss-r133",
		"iat": baseNow.Unix() - 5,
		"exp": baseNow.Unix() + 3600,
	})

	handler := mgr.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				switch (id + i) % 4 {
				case 0:
					req := httptest.NewRequest(http.MethodGet, "/api/items", nil)
					req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: cookieTok})
					rec := httptest.NewRecorder()
					handler.ServeHTTP(rec, req)
					if rec.Code != http.StatusOK {
						t.Errorf("cookie request got %d, want 200", rec.Code)
					}
				case 1:
					req := httptest.NewRequest(http.MethodGet, "/api/items", nil)
					req.Header.Set("Authorization", "Bearer "+bearerTok)
					rec := httptest.NewRecorder()
					handler.ServeHTTP(rec, req)
					if rec.Code != http.StatusOK {
						t.Errorf("bearer request got %d, want 200", rec.Code)
					}
				case 2:
					if _, vErr := v.Verify(context.Background(), unknownTok); vErr == nil {
						t.Errorf("expected unknown kid Verify error")
					}
				default:
					rec := httptest.NewRecorder()
					req := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
					req.Header.Set("X-Forwarded-Proto", "https")
					_ = mgr.SetSessionCookie(rec, req, User{UID: "set-race-r133"})
					mgr.ClearSessionCookie(rec, req)
					_ = IsRequestHTTPS(req)
				}
			}
		}(g)
	}
	wg.Wait()
}

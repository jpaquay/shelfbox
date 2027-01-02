package auth

import (
	"bytes"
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

type roundTripFuncR130 func(*http.Request) (*http.Response, error)

func (fn roundTripFuncR130) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

func makeRSACertPEMR130(t *testing.T, bits int, notBefore, notAfter time.Time, serial int64) (*rsa.PrivateKey, string) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, bits)
	if err != nil {
		t.Fatalf("rsa.GenerateKey(%d): %v", bits, err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: "dummy-cert-r130"},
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

func signJWTR130(t *testing.T, priv *rsa.PrivateKey, hdr, claims map[string]any) string {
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

func TestAuthHardenR130_CacheControlAndJWTParsing(t *testing.T) {
	t.Parallel()

	// Cache-Control max-age edge cases.
	ccCases := []struct {
		header string
		want   time.Duration
	}{
		{"   \t  ", 0},
		{"max-age=", 0},
		{"max-age=abc, \tMAX-AGE=120\t", 120 * time.Second},
		{"max-age=12 34, max-age=75", 75 * time.Second},
		{"max-age=0000120", 120 * time.Second},
		{"max-age=10.5", 0},
		{"max-age=86399", 86399 * time.Second},
		{"max-age=86400", maxCertCacheAge},
		{"max-age=100000", maxCertCacheAge},
		{"must-revalidate, private", 0},
	}
	for _, tc := range ccCases {
		if got := parseMaxAge(tc.header); got != tc.want {
			t.Fatalf("parseMaxAge(%q) = %v, want %v", tc.header, got, tc.want)
		}
	}

	now := time.Unix(1_800_000_000, 0)
	privGood, pemGood := makeRSACertPEMR130(t, 2048, now.Add(-time.Hour), now.Add(24*time.Hour), 1301)
	_, pemExpired := makeRSACertPEMR130(t, 2048, now.Add(-48*time.Hour), now.Add(-time.Hour), 1302)
	_, pemWeak := makeRSACertPEMR130(t, 1024, now.Add(-time.Hour), now.Add(24*time.Hour), 1303)
	privPadded, pemPadded := makeRSACertPEMR130(t, 2048, now.Add(-time.Hour), now.Add(24*time.Hour), 1304)

	// Nil verifier and blank project ID fail closed.
	var nilV *FirebaseVerifier
	if _, err := nilV.Verify(context.Background(), "a.b.c"); err == nil {
		t.Fatal("expected nil verifier Verify to fail")
	}
	emptyV := NewFirebaseVerifier("   ")
	if _, err := emptyV.Verify(context.Background(), "a.b.c"); err == nil {
		t.Fatal("expected empty projectID Verify to fail")
	}

	// refreshKeys ignores expired, weak (<2048), non-cert PEM, and prefers exact kid over padded kid.
	nonCertPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: []byte("dummy-bytes")}))
	var ccResp atomic.Value
	ccResp.Store("max-age=300")

	v := NewFirebaseVerifier("dummy-proj-r130")
	v.Now = func() time.Time { return now }
	v.CertsURL = "https://certs.example.test/x509"
	v.HTTPClient = &http.Client{
		Transport: roundTripFuncR130(func(r *http.Request) (*http.Response, error) {
			certMap := map[string]string{
				"kid-exact":                         pemGood,
				" kid-exact ":                       pemPadded,
				"kid-expired":                       pemExpired,
				"kid-weak":                          pemWeak,
				"kid-noncert":                       nonCertPEM,
				"\u00a0kid-edge":                    pemGood,
				"kid-ctrl\x07":                      pemGood,
				strings.Repeat("k", maxJWTKidLen+1): pemGood,
			}
			body, _ := json.Marshal(certMap)
			hdr := make(http.Header)
			hdr.Set("Cache-Control", ccResp.Load().(string))
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     hdr,
				Body:       io.NopCloser(bytes.NewReader(body)),
			}, nil
		}),
	}

	if err := v.refreshKeys(context.Background()); err != nil {
		t.Fatalf("refreshKeys: %v", err)
	}
	v.mu.RLock()
	if len(v.keys) != 1 || v.keys["kid-exact"] == nil {
		v.mu.RUnlock()
		t.Fatalf("unexpected cached keys: %d", len(v.keys))
	}
	if !v.expiresAt.Equal(now.Add(300 * time.Second)) {
		got := v.expiresAt
		v.mu.RUnlock()
		t.Fatalf("expiresAt = %v, want %v", got, now.Add(300*time.Second))
	}
	v.mu.RUnlock()

	// Exact kid key must verify; padded kid cert must not overwrite exact kid.
	baseClaims := map[string]any{
		"iss":            "https://securetoken.google.com/dummy-proj-r130",
		"aud":            "dummy-proj-r130",
		"sub":            "uid-r130",
		"exp":            now.Add(10 * time.Minute).Unix(),
		"iat":            now.Unix(),
		"auth_time":      now.Add(-time.Minute).Unix(),
		"email":          "user@example.test",
		"email_verified": true,
	}
	goodTok := signJWTR130(t, privGood, map[string]any{"alg": "RS256", "kid": "kid-exact"}, baseClaims)
	if u, err := v.Verify(context.Background(), " "+goodTok+" "); err != nil || u.UID != "uid-r130" {
		t.Fatalf("Verify good token = (%+v, %v)", u, err)
	}
	paddedTok := signJWTR130(t, privPadded, map[string]any{"alg": "RS256", "kid": "kid-exact"}, baseClaims)
	if _, err := v.Verify(context.Background(), paddedTok); err == nil {
		t.Fatal("expected padded kid cert token to fail signature verification")
	}

	// Cache-Control clamp low (<60s -> 1h) and high (>24h -> 24h).
	ccResp.Store("max-age=10")
	if err := v.refreshKeys(context.Background()); err != nil {
		t.Fatalf("refreshKeys low clamp: %v", err)
	}
	v.mu.RLock()
	if !v.expiresAt.Equal(now.Add(time.Hour)) {
		got := v.expiresAt
		v.mu.RUnlock()
		t.Fatalf("low clamp expiresAt = %v, want %v", got, now.Add(time.Hour))
	}
	v.mu.RUnlock()

	ccResp.Store("max-age=999999")
	if err := v.refreshKeys(context.Background()); err != nil {
		t.Fatalf("refreshKeys high clamp: %v", err)
	}
	v.mu.RLock()
	if !v.expiresAt.Equal(now.Add(maxCertCacheAge)) {
		got := v.expiresAt
		v.mu.RUnlock()
		t.Fatalf("high clamp expiresAt = %v, want %v", got, now.Add(maxCertCacheAge))
	}
	v.mu.RUnlock()

	// Malformed JWT forms and header rejections.
	badTokens := []string{
		strings.Repeat("a", maxIDTokenLen+1),
		"a.b",
		"a..c",
		"a.b.\n",
		base64.StdEncoding.EncodeToString([]byte(`{"alg":"RS256","kid":"kid-exact"}`)) + ".bbb.ccc",
		signJWTR130(t, privGood, map[string]any{"alg": "HS256", "kid": "kid-exact"}, baseClaims),
		signJWTR130(t, privGood, map[string]any{"alg": "none", "kid": "kid-exact"}, baseClaims),
		signJWTR130(t, privGood, map[string]any{"alg": "RS256", "kid": "\u00a0kid-exact"}, baseClaims),
		signJWTR130(t, privGood, map[string]any{"alg": "RS256", "kid": "kid-exact\x00"}, baseClaims),
		signJWTR130(t, privGood, map[string]any{"alg": "RS256", "kid": strings.Repeat("x", maxJWTKidLen+1)}, baseClaims),
	}
	for i, bt := range badTokens {
		if _, err := v.Verify(context.Background(), bt); err == nil {
			t.Fatalf("badTokens[%d] unexpectedly verified", i)
		}
	}

	// Claim boundary rejections.
	cloneClaims := func(overrides map[string]any) map[string]any {
		out := make(map[string]any, len(baseClaims)+len(overrides))
		for k, val := range baseClaims {
			out[k] = val
		}
		for k, val := range overrides {
			out[k] = val
		}
		return out
	}
	badClaimCases := []struct {
		name   string
		claims map[string]any
	}{
		{"exp at clockSkew boundary", cloneClaims(map[string]any{"exp": now.Unix() - 60})},
		{"iat future", cloneClaims(map[string]any{"iat": now.Unix() + 61})},
		{"auth_time future", cloneClaims(map[string]any{"auth_time": now.Unix() + 61})},
		{"exp before auth_time", cloneClaims(map[string]any{"auth_time": now.Unix(), "exp": now.Unix() - 61})},
		{"iat before auth_time", cloneClaims(map[string]any{"auth_time": now.Unix(), "iat": now.Unix() - 61})},
		{"wrong aud", cloneClaims(map[string]any{"aud": "other-proj"})},
		{"wrong iss", cloneClaims(map[string]any{"iss": "https://securetoken.google.com/other-proj"})},
		{"conflicting sub and user_id", cloneClaims(map[string]any{"sub": "u1", "user_id": "u2"})},
		{"empty sub and user_id", cloneClaims(map[string]any{"sub": "", "user_id": ""})},
		{"traversal sub", cloneClaims(map[string]any{"sub": "user..1"})},
		{"slash sub", cloneClaims(map[string]any{"sub": "user/1"})},
		{"percent sub", cloneClaims(map[string]any{"sub": "user%201"})},
		{"control char sub", cloneClaims(map[string]any{"sub": "user\x07"})},
	}
	for _, tc := range badClaimCases {
		tok := signJWTR130(t, privGood, map[string]any{"alg": "RS256", "kid": "kid-exact"}, tc.claims)
		if _, err := v.Verify(context.Background(), tok); err == nil {
			t.Fatalf("claim case %q unexpectedly verified", tc.name)
		}
	}

	// Exact accepted boundary: exp == now - 59.
	edgeClaims := cloneClaims(map[string]any{"exp": now.Unix() - 59, "iat": now.Unix() - 100, "auth_time": now.Unix() - 100})
	edgeTok := signJWTR130(t, privGood, map[string]any{"alg": "RS256", "kid": "kid-exact"}, edgeClaims)
	if _, err := v.Verify(context.Background(), edgeTok); err != nil {
		t.Fatalf("expected exp==now-59 to pass within skew, got: %v", err)
	}
}

func TestAuthHardenR130_SessionAndPublicRouteBoundaries(t *testing.T) {
	t.Parallel()

	// ValidateSessionSecret edges.
	if err := ValidateSessionSecret("firebase", "  "+strings.Repeat("s", MinSessionSecretBytes-1)+"  "); err == nil {
		t.Fatal("expected padded 31-byte secret to fail")
	}
	if err := ValidateSessionSecret("firebase", "s\x00"+strings.Repeat("a", MinSessionSecretBytes)); err == nil {
		t.Fatal("expected control-char secret to fail")
	}
	if err := ValidateSessionSecret("firebase", string([]byte{0xff})+strings.Repeat("a", MinSessionSecretBytes)); err == nil {
		t.Fatal("expected invalid UTF-8 secret to fail")
	}
	if err := ValidateSessionSecret("firebase", "\u00a0"+strings.Repeat("a", MinSessionSecretBytes)); err == nil {
		t.Fatal("expected unicode-edge-space secret to fail")
	}
	if err := ValidateSessionSecret("firebase", strings.Repeat("a", MinSessionSecretBytes)); err != nil {
		t.Fatalf("expected 32-byte secret to pass: %v", err)
	}
	if err := ValidateSessionSecret("none", ""); err != nil {
		t.Fatalf("expected empty secret in none mode to pass: %v", err)
	}

	// isPublicRoute traversal, backslash, control, and case-sensitivity checks.
	routeCases := []struct {
		path string
		want bool
	}{
		{"/healthz", true},
		{"/livez", true},
		{"/readyz", true},
		{"/api/auth/session", true},
		{"/api/../healthz", true},
		{`\api\auth\login`, true},
		{`\api\items`, false},
		{"/healthz/../api/items", false},
		{"/static/../api/secret", false},
		{"/API/items", false},
		{"/WS/live", false},
		{"/api", false},
		{"/ws", false},
		{"/healthz\x00", false},
		{"/healthz" + string([]byte{0xff}), false},
		{"/index.html", true},
	}
	for _, tc := range routeCases {
		if got := isPublicRoute(tc.path); got != tc.want {
			t.Fatalf("isPublicRoute(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}

	// IsRequestHTTPS edges.
	if IsRequestHTTPS(nil) {
		t.Fatal("nil request must not be HTTPS")
	}
	reqMulti := httptest.NewRequest(http.MethodGet, "http://example.test/", nil)
	reqMulti.Header.Add("X-Forwarded-Proto", "https")
	reqMulti.Header.Add("X-Forwarded-Proto", "https")
	if IsRequestHTTPS(reqMulti) {
		t.Fatal("duplicate X-Forwarded-Proto must be rejected")
	}
	reqChain := httptest.NewRequest(http.MethodGet, "http://example.test/", nil)
	reqChain.Header.Set("X-Forwarded-Proto", "HTTPS, http")
	if !IsRequestHTTPS(reqChain) {
		t.Fatal("first proto HTTPS in chain should be accepted")
	}
	reqCtrl := httptest.NewRequest(http.MethodGet, "http://example.test/", nil)
	reqCtrl.Header.Set("X-Forwarded-Proto", "https\x07")
	if IsRequestHTTPS(reqCtrl) {
		t.Fatal("control char in X-Forwarded-Proto must be rejected")
	}

	// Session cookie conflict and revocation fallback to Bearer token.
	now := time.Unix(1_800_000_000, 0)
	priv, certPEM := makeRSACertPEMR130(t, 2048, now.Add(-time.Hour), now.Add(24*time.Hour), 1305)
	v := NewFirebaseVerifier("dummy-proj-r130")
	v.Now = func() time.Time { return now }
	v.mu.Lock()
	v.keys["kid-s"] = &priv.PublicKey
	v.fetchedAt = now
	v.expiresAt = now.Add(time.Hour)
	v.mu.Unlock()
	_ = certPEM

	secret := strings.Repeat("k", MinSessionSecretBytes)
	mgr, err := NewSessionManagerStrict("firebase", secret, v)
	if err != nil {
		t.Fatalf("NewSessionManagerStrict: %v", err)
	}
	if err := mgr.SetSessionCookie(nil, nil, User{UID: "u1"}); err == nil {
		t.Fatal("expected nil ResponseWriter to return error")
	}
	mgr.ClearSessionCookie(nil, nil) // must not panic

	tok1, err := mgr.SignToken(User{UID: "u1"})
	if err != nil {
		t.Fatalf("SignToken 1: %v", err)
	}
	tok2, err := mgr.SignToken(User{UID: "u2"})
	if err != nil {
		t.Fatalf("SignToken 2: %v", err)
	}
	bearerTok := signJWTR130(t, priv, map[string]any{"alg": "RS256", "kid": "kid-s"}, map[string]any{
		"iss": "https://securetoken.google.com/dummy-proj-r130",
		"aud": "dummy-proj-r130",
		"sub": "bearer-uid-r130",
		"exp": now.Add(time.Hour).Unix(),
		"iat": now.Unix(),
	})

	// Conflicting cookies fail cookie auth and fall through to Bearer.
	reqConflict := httptest.NewRequest(http.MethodGet, "http://example.test/api/items", nil)
	reqConflict.AddCookie(&http.Cookie{Name: SessionCookieName, Value: tok1})
	reqConflict.AddCookie(&http.Cookie{Name: SessionCookieName, Value: tok2})
	reqConflict.Header.Set("Authorization", "Bearer "+bearerTok)
	u, fromBearer, ok := mgr.UserFromRequestWithSource(reqConflict)
	if !ok || !fromBearer || u.UID != "bearer-uid-r130" {
		t.Fatalf("conflict fallback = (%+v, bearer=%v, ok=%v)", u, fromBearer, ok)
	}

	// Revoked cookie falls through to Bearer; revoked Bearer is denied.
	mgr.IsSessionRevoked = func(_ context.Context, uid string, _ int64) bool {
		return uid == "u1"
	}
	reqRevokedCookie := httptest.NewRequest(http.MethodGet, "http://example.test/api/items", nil)
	reqRevokedCookie.AddCookie(&http.Cookie{Name: SessionCookieName, Value: tok1})
	reqRevokedCookie.Header.Set("Authorization", "Bearer "+bearerTok)
	if u, fb, ok := mgr.UserFromRequestWithSource(reqRevokedCookie); !ok || !fb || u.UID != "bearer-uid-r130" {
		t.Fatalf("revoked cookie fallback = (%+v, bearer=%v, ok=%v)", u, fb, ok)
	}
	mgr.IsSessionRevoked = func(_ context.Context, uid string, iatNs int64) bool {
		return uid == "u1" || (uid == "bearer-uid-r130" && iatNs == now.Unix()*1_000_000_000+999_999_999)
	}
	if _, _, ok := mgr.UserFromRequestWithSource(reqRevokedCookie); ok {
		t.Fatal("expected revoked bearer token to be rejected")
	}

	// Context helpers tolerate nil context and fail closed.
	if IsEmailVerified(nil) {
		t.Fatal("nil context must not be email verified")
	}
	if _, ok := AuthFromBearerFromContext(nil); ok {
		t.Fatal("nil context must not have auth bearer flag")
	}
	if _, ok := SessionIssuedAtFromContext(nil); ok {
		t.Fatal("nil context must not have session issuedAt")
	}
	if UserFromContext(nil) != nil {
		t.Fatal("nil context must return nil user")
	}
	if got := db.UserIDFromContext(WithUser(nil, &User{UID: "u-only"})); got != "" {
		t.Fatalf("unexpected db user id: %q", got)
	}
}

func TestAuthHardenR130_ConcurrentVerifyAndRefreshRace(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_800_000_000, 0)
	priv, certPEM := makeRSACertPEMR130(t, 2048, now.Add(-time.Hour), now.Add(24*time.Hour), 1306)
	var fetches atomic.Int32

	v := NewFirebaseVerifier("dummy-proj-race-r130")
	v.Now = func() time.Time { return now }
	v.CertsURL = "https://certs.example.test/race"
	v.HTTPClient = &http.Client{
		Transport: roundTripFuncR130(func(r *http.Request) (*http.Response, error) {
			fetches.Add(1)
			time.Sleep(15 * time.Millisecond)
			body, _ := json.Marshal(map[string]string{"kid-race": certPEM})
			hdr := make(http.Header)
			hdr.Set("Cache-Control", "public, max-age=120")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     hdr,
				Body:       io.NopCloser(bytes.NewReader(body)),
			}, nil
		}),
	}

	tok := signJWTR130(t, priv, map[string]any{"alg": "RS256", "kid": "kid-race"}, map[string]any{
		"iss":            "https://securetoken.google.com/dummy-proj-race-r130",
		"aud":            "dummy-proj-race-r130",
		"sub":            "race-user-r130",
		"exp":            now.Add(time.Hour).Unix(),
		"iat":            now.Unix(),
		"email_verified": true,
	})
	mgr, err := NewSessionManagerStrict("firebase", strings.Repeat("r", MinSessionSecretBytes), v)
	if err != nil {
		t.Fatalf("NewSessionManagerStrict: %v", err)
	}
	handler := mgr.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !IsEmailVerified(r.Context()) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))

	const workers = 16
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-start
			req := httptest.NewRequest(http.MethodGet, "http://example.test/api/items", nil)
			req.Header.Set("Authorization", "Bearer "+tok)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Errorf("worker %d status=%d want 200", id, rec.Code)
			}
			st, sErr := mgr.SignToken(User{UID: "race-user-r130", EmailVerified: true})
			if sErr != nil {
				t.Errorf("worker %d SignToken: %v", id, sErr)
				return
			}
			if _, _, vErr := mgr.VerifyTokenWithIssuedAt(st); vErr != nil {
				t.Errorf("worker %d VerifyTokenWithIssuedAt: %v", id, vErr)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if got := fetches.Load(); got != 1 {
		t.Fatalf("expected singleflight cert fetch count == 1, got %d", got)
	}
}

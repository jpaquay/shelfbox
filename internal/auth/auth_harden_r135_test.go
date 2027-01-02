package auth

import (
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
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func r135SelfSignedCertPEM(t *testing.T, priv *rsa.PrivateKey, notBefore, notAfter time.Time) string {
	t.Helper()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(135),
		Subject:      pkix.Name{CommonName: "shelfbox-r135-test"},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func r135SignJWT(t *testing.T, priv *rsa.PrivateKey, header map[string]any, claims map[string]any) string {
	t.Helper()
	hb, err := json.Marshal(header)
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
		t.Fatalf("sign jwt: %v", err)
	}
	return signed + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func TestAuthHardenR135_ParseMaxAgeBoundaries(t *testing.T) {
	cases := []struct {
		name string
		cc   string
		want time.Duration
	}{
		{"empty", "", 0},
		{"no_max_age", "public, must-revalidate", 0},
		{"s_maxage_ignored", "s-maxage=3600, public", 0},
		{"blank_value", "max-age=", 0},
		{"zero", "max-age=0", 0},
		{"negative", "max-age=-120", 0},
		{"plus_prefix", "max-age=+120", 0},
		{"float", "max-age=120.5", 0},
		{"unit_suffix", "max-age=120s", 0},
		{"alpha", "max-age=abc", 0},
		{"overflow", "max-age=9999999999999999999999999999", 0},
		{"mixed_case_valid", "PUBLIC, MAX-AGE=300, must-revalidate", 300 * time.Second},
		{"first_valid_wins", "max-age=120, max-age=600", 120 * time.Second},
		{"skip_invalid_then_valid", "max-age=bad, max-age=180", 180 * time.Second},
		{"clamp_upper_bound", "max-age=999999", maxCertCacheAge},
		{"exact_upper_bound", "max-age=86400", maxCertCacheAge},
		{"tiny_positive", "max-age=1", time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseMaxAge(tc.cc); got != tc.want {
				t.Fatalf("parseMaxAge(%q) = %v, want %v", tc.cc, got, tc.want)
			}
		})
	}
}

func TestAuthHardenR135_JWTHeaderKidAndClaimsInvariants(t *testing.T) {
	now := time.Unix(1_800_000_000, 0).UTC()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	weakPriv, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatalf("generate weak rsa key: %v", err)
	}

	const projectID = "shelfbox-r135-proj"
	const kid = "kid-r135-primary"
	const weakKid = "kid-r135-weak"
	const expiredKid = "kid-r135-expired"
	const invertedKid = "kid-r135-inverted"

	validPEM := r135SelfSignedCertPEM(t, priv, now.Add(-time.Hour), now.Add(24*time.Hour))
	weakPEM := r135SelfSignedCertPEM(t, weakPriv, now.Add(-time.Hour), now.Add(24*time.Hour))
	expiredPEM := r135SelfSignedCertPEM(t, priv, now.Add(-4*time.Hour), now.Add(-time.Hour))
	invertedPEM := r135SelfSignedCertPEM(t, priv, now.Add(time.Hour), now.Add(-time.Hour))

	cacheControl := "public, max-age=10"
	certSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", cacheControl)
		_ = json.NewEncoder(w).Encode(map[string]string{
			kid:             validPEM,
			" " + kid + " ": weakPEM, // exact kid must win over padded duplicate
			weakKid:         weakPEM,
			expiredKid:      expiredPEM,
			invertedKid:     invertedPEM,
		})
	}))
	defer certSrv.Close()

	v := NewFirebaseVerifier(projectID)
	v.CertsURL = certSrv.URL
	v.Now = func() time.Time { return now }
	v.HTTPClient = certSrv.Client()

	if err := v.refreshKeys(context.Background()); err != nil {
		t.Fatalf("refreshKeys: %v", err)
	}
	v.mu.RLock()
	if got := v.expiresAt.Sub(now); got != time.Hour {
		v.mu.RUnlock()
		t.Fatalf("small max-age fallback = %v, want %v", got, time.Hour)
	}
	if _, ok := v.keys[weakKid]; ok {
		v.mu.RUnlock()
		t.Fatal("weak 1024-bit RSA cert must be rejected")
	}
	if _, ok := v.keys[expiredKid]; ok {
		v.mu.RUnlock()
		t.Fatal("expired cert must be rejected")
	}
	if _, ok := v.keys[invertedKid]; ok {
		v.mu.RUnlock()
		t.Fatal("inverted validity cert must be rejected")
	}
	v.mu.RUnlock()

	baseClaims := func() map[string]any {
		return map[string]any{
			"iss":            "https://securetoken.google.com/" + projectID,
			"aud":            projectID,
			"sub":            "user-r135-01",
			"email":          "  reader@example.test  ",
			"email_verified": true,
			"name":           "  Sample Reader  ",
			"picture":        "  https://example.test/pic.png  ",
			"iat":            now.Unix() - 10,
			"auth_time":      now.Unix() - 30,
			"exp":            now.Unix() + 600,
		}
	}

	goodTok := r135SignJWT(t, priv, map[string]any{"alg": "RS256", "kid": kid}, baseClaims())
	u, err := v.Verify(context.Background(), goodTok)
	if err != nil {
		t.Fatalf("Verify valid token: %v", err)
	}
	if u.UID != "user-r135-01" || u.Email != "reader@example.test" || u.Name != "Sample Reader" || u.Picture != "https://example.test/pic.png" {
		t.Fatalf("unexpected user: %+v", u)
	}

	// Reject malformed / oversized / padded / CRLF tokens.
	if _, err := v.Verify(context.Background(), strings.Repeat("a", maxIDTokenLen+1)); err == nil {
		t.Fatal("expected error for oversized JWT")
	}
	if _, err := v.Verify(context.Background(), goodTok+"="); err == nil {
		t.Fatal("expected error for padded JWT signature")
	}
	if _, err := v.Verify(context.Background(), goodTok+"\n"); err == nil {
		t.Fatal("expected error for trailing newline in JWT")
	}

	badHeaders := []map[string]any{
		{"alg": "none", "kid": kid},
		{"alg": "HS256", "kid": kid},
		{"alg": "rs256", "kid": kid},
		{"alg": "RS256", "kid": ""},
		{"alg": "RS256", "kid": strings.Repeat("k", maxJWTKidLen+1)},
		{"alg": "RS256", "kid": kid + "\x00"},
		{"alg": "RS256", "kid": "\u00a0" + kid},
		{"alg": "RS256", "kid": weakKid},
	}
	for i, hdr := range badHeaders {
		tok := r135SignJWT(t, priv, hdr, baseClaims())
		if _, err := v.Verify(context.Background(), tok); err == nil {
			t.Fatalf("badHeaders[%d] (%v) unexpectedly accepted", i, hdr)
		}
	}

	mutateClaims := func(fn func(map[string]any)) string {
		c := baseClaims()
		fn(c)
		return r135SignJWT(t, priv, map[string]any{"alg": "RS256", "kid": kid}, c)
	}
	badClaimsTokens := []struct {
		name string
		tok  string
	}{
		{"conflicting_sub_user_id", mutateClaims(func(c map[string]any) { c["user_id"] = "other-uid" })},
		{"negative_iat", mutateClaims(func(c map[string]any) { c["iat"] = -1 })},
		{"negative_auth_time", mutateClaims(func(c map[string]any) { c["auth_time"] = -1 })},
		{"future_auth_time", mutateClaims(func(c map[string]any) { c["auth_time"] = now.Unix() + 120 })},
		{"iat_before_auth_time", mutateClaims(func(c map[string]any) { c["auth_time"] = now.Unix(); c["iat"] = now.Unix() - 120 })},
		{"exp_before_iat", mutateClaims(func(c map[string]any) {
			c["auth_time"] = now.Unix() - 10
			c["iat"] = now.Unix() + 50
			c["exp"] = now.Unix() - 20
		})},
		{"uid_dotdot", mutateClaims(func(c map[string]any) { c["sub"] = "user..1" })},
		{"uid_slash", mutateClaims(func(c map[string]any) { c["sub"] = "user/1" })},
		{"uid_backslash", mutateClaims(func(c map[string]any) { c["sub"] = `user\1` })},
		{"uid_percent", mutateClaims(func(c map[string]any) { c["sub"] = "user%2f1" })},
		{"uid_query", mutateClaims(func(c map[string]any) { c["sub"] = "user?x" })},
		{"uid_at", mutateClaims(func(c map[string]any) { c["sub"] = "user@example.test" })},
		{"uid_too_long", mutateClaims(func(c map[string]any) { c["sub"] = strings.Repeat("u", 129) })},
		{"uid_control", mutateClaims(func(c map[string]any) { c["sub"] = "user\x07" })},
	}
	for _, tc := range badClaimsTokens {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := v.Verify(context.Background(), tc.tok); err == nil {
				t.Fatalf("%s unexpectedly accepted", tc.name)
			}
		})
	}
}

func TestAuthHardenR135_ProxyHTTPSAndPublicRouteTraversal(t *testing.T) {
	reqTLS := httptest.NewRequest(http.MethodGet, "http://example.test/api/items", nil)
	reqTLS.TLS = &tls.ConnectionState{}
	if !IsRequestHTTPS(reqTLS) {
		t.Fatal("expected TLS request to be HTTPS")
	}

	protoCases := []struct {
		name    string
		headers []string
		want    bool
	}{
		{"single_https", []string{"https"}, true},
		{"padded_mixed_case", []string{"  HtTpS "}, true},
		{"first_hop_https", []string{"https, http"}, true},
		{"first_hop_http", []string{"http, https"}, false},
		{"multiple_headers_rejected", []string{"https", "http"}, false},
		{"control_char_rejected", []string{"https\r"}, false},
		{"suffix_attack", []string{"httpss"}, false},
	}
	for _, tc := range protoCases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://example.test/", nil)
			for _, h := range tc.headers {
				req.Header.Add("X-Forwarded-Proto", h)
			}
			if got := IsRequestHTTPS(req); got != tc.want {
				t.Fatalf("IsRequestHTTPS(%v) = %v, want %v", tc.headers, got, tc.want)
			}
		})
	}

	routeCases := []struct {
		path string
		want bool
	}{
		{"/healthz", true},
		{"/livez", true},
		{"/readyz", true},
		{"/api/auth/login", true},
		{"/api/items", false},
		{"/api/../api/items", false},
		{`\api\items`, false},
		{"/API/items", false},
		{"/WS/live", false},
		{"/api/items\x00", false},
		{"/healthz\x00", false},
		{"/bad\xffpath", false},
	}
	for _, tc := range routeCases {
		if got := isPublicRoute(tc.path); got != tc.want {
			t.Fatalf("isPublicRoute(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

func TestAuthHardenR135_ConcurrentJWTVerifyAndCacheControlRace(t *testing.T) {
	now := time.Unix(1_800_000_000, 0).UTC()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	const projectID = "shelfbox-r135-race"
	const kid = "kid-r135-race"
	certPEM := r135SelfSignedCertPEM(t, priv, now.Add(-time.Hour), now.Add(24*time.Hour))

	certSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		_ = json.NewEncoder(w).Encode(map[string]string{kid: certPEM})
	}))
	defer certSrv.Close()

	v := NewFirebaseVerifier(projectID)
	v.CertsURL = certSrv.URL
	v.Now = func() time.Time { return now }
	v.HTTPClient = certSrv.Client()

	tok := r135SignJWT(t, priv,
		map[string]any{"alg": "RS256", "kid": kid},
		map[string]any{
			"iss": "https://securetoken.google.com/" + projectID,
			"aud": projectID,
			"sub": "user-r135-race",
			"iat": now.Unix() - 5,
			"exp": now.Unix() + 300,
		},
	)

	secret := strings.Repeat("s", MinSessionSecretBytes+8)
	mgr, err := NewSessionManagerStrict("firebase", secret, v)
	if err != nil {
		t.Fatalf("NewSessionManagerStrict: %v", err)
	}
	handler := mgr.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if UserFromContext(r.Context()) == nil {
			http.Error(w, "missing user", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))

	var wg sync.WaitGroup
	const workers = 12
	const iters = 20
	for g := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range iters {
				_ = parseMaxAge("public, max-age=300, s-maxage=900")
				_ = isPublicRoute("/api/items")
				req := httptest.NewRequest(http.MethodGet, "http://example.test/api/items", nil)
				if (id+i)%2 == 0 {
					req.Header.Set("Authorization", "Bearer "+tok)
					req.Header.Set("X-Forwarded-Proto", "https, http")
				} else {
					st, signErr := mgr.SignToken(User{UID: "user-r135-cookie"})
					if signErr != nil {
						t.Errorf("SignToken: %v", signErr)
						return
					}
					req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: st})
				}
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Errorf("unexpected status %d on iter %d", rec.Code, i)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

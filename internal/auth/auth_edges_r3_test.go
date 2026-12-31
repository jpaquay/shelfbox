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
)

type r3RoundTripFunc func(*http.Request) (*http.Response, error)

func (f r3RoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type r3ErrReader struct{}

func (r3ErrReader) Read([]byte) (int, error) { return 0, errors.New("read failed") }
func (r3ErrReader) Close() error             { return nil }

var (
	r3KeyOnce sync.Once
	r3Key2048 *rsa.PrivateKey
	r3KeyErr  error
)

func r3TestPrivateKey(tb testing.TB) *rsa.PrivateKey {
	tb.Helper()
	r3KeyOnce.Do(func() {
		r3Key2048, r3KeyErr = rsa.GenerateKey(rand.Reader, 2048)
	})
	if r3KeyErr != nil {
		tb.Fatalf("rsa.GenerateKey(2048): %v", r3KeyErr)
	}
	return r3Key2048
}

func r3SignJWT(tb testing.TB, priv *rsa.PrivateKey, hdr map[string]string, claims map[string]any) string {
	tb.Helper()
	hdrRaw, err := json.Marshal(hdr)
	if err != nil {
		tb.Fatalf("marshal header: %v", err)
	}
	claimsRaw, err := json.Marshal(claims)
	if err != nil {
		tb.Fatalf("marshal claims: %v", err)
	}
	unsigned := base64.RawURLEncoding.EncodeToString(hdrRaw) + "." + base64.RawURLEncoding.EncodeToString(claimsRaw)
	digest := sha256.Sum256([]byte(unsigned))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, digest[:])
	if err != nil {
		tb.Fatalf("sign jwt: %v", err)
	}
	return unsigned + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func r3SelfSignedPEM(tb testing.TB, priv *rsa.PrivateKey, notBefore, notAfter time.Time) string {
	tb.Helper()
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(42),
		Subject:      pkix.Name{CommonName: "r3-test"},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)
	if err != nil {
		tb.Fatalf("CreateCertificate: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func r3NewVerifierWithKey(tb testing.TB, projectID, kid string, now time.Time) (*FirebaseVerifier, *rsa.PrivateKey) {
	tb.Helper()
	priv := r3TestPrivateKey(tb)
	v := NewFirebaseVerifier(projectID)
	v.Now = func() time.Time { return now }
	v.keys = map[string]*rsa.PublicKey{kid: &priv.PublicKey}
	v.fetchedAt = now
	v.expiresAt = now.Add(time.Hour)
	return v, priv
}

func r3ValidClaims(projectID string, now time.Time) map[string]any {
	ts := now.Unix()
	return map[string]any{
		"iss":            "https://securetoken.google.com/" + projectID,
		"aud":            projectID,
		"sub":            "user-r3-1",
		"email":          "r3@example.test",
		"email_verified": true,
		"iat":            ts - 10,
		"exp":            ts + 3600,
		"auth_time":      ts - 10,
	}
}

func r3JSONResponse(status int, body, cacheControl string) *http.Response {
	h := make(http.Header)
	h.Set("Content-Type", "application/json")
	if cacheControl != "" {
		h.Set("Cache-Control", cacheControl)
	}
	return &http.Response{
		StatusCode: status,
		Header:     h,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func BenchmarkMiddlewareCookieAuthR3(b *testing.B) {
	mgr := NewSessionManager("firebase", strings.Repeat("s", 32), nil)
	tok, err := mgr.SignToken(User{UID: "user-bench-r3", EmailVerified: true})
	if err != nil {
		b.Fatalf("SignToken: %v", err)
	}
	handler := mgr.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodGet, "/api/items", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: tok})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			b.Fatalf("unexpected status %d", rr.Code)
		}
	}
}

func BenchmarkUserFromRequestBearerR3(b *testing.B) {
	const proj = "bench-r3"
	now := time.Unix(1_750_000_000, 0).UTC()
	v, priv := r3NewVerifierWithKey(b, proj, "kid-r3", now)
	jwtStr := r3SignJWT(b, priv, map[string]string{"alg": "RS256", "kid": "kid-r3"}, r3ValidClaims(proj, now))
	mgr := NewSessionManager("firebase", strings.Repeat("s", 32), v)

	req := httptest.NewRequest(http.MethodGet, "/api/items", nil)
	req.Header.Set("Authorization", "Bearer "+jwtStr)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		u, fromBearer, ok := mgr.UserFromRequestWithSource(req)
		if !ok || !fromBearer || u == nil {
			b.Fatalf("expected valid bearer user, got ok=%v fromBearer=%v u=%v", ok, fromBearer, u)
		}
	}
}

func BenchmarkFirebaseVerifierVerifyErrorPathR3(b *testing.B) {
	now := time.Unix(1_750_000_000, 0).UTC()
	v, _ := r3NewVerifierWithKey(b, "bench-r3", "kid-r3", now)
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","kid":"kid-r3"}`))
	badTok := hdr + ".e30.sig"
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := v.Verify(ctx, badTok); err == nil {
			b.Fatal("expected error")
		}
	}
}

func BenchmarkValidateUIDR3(b *testing.B) {
	inputs := []string{
		"user-1234567890",
		"abc_def.ghi",
		"..",
		"bad/uid",
		strings.Repeat("u", 129),
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = validateUID(inputs[i%len(inputs)])
	}
}

func BenchmarkIsPublicRouteR3(b *testing.B) {
	routes := []string{
		"/healthz",
		"/api/auth/session",
		"/api/items",
		"/ws/updates",
		"/api\\..\\api/items",
		"/static/app.js",
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = isPublicRoute(routes[i%len(routes)])
	}
}

func BenchmarkParseMaxAgeR3(b *testing.B) {
	headers := []string{
		"public, max-age=18000, must-revalidate",
		"no-cache, max-age=999999",
		"private, no-store",
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = parseMaxAge(headers[i%len(headers)])
	}
}

func TestAuthErrorPathsR3(t *testing.T) {
	const proj = "r3-project"
	now := time.Unix(1_750_000_000, 0).UTC()
	ctx := context.Background()

	t.Run("firebase verifier guards and jwt errors", func(t *testing.T) {
		var nilV *FirebaseVerifier
		if _, err := nilV.Verify(ctx, "a.b.c"); err == nil {
			t.Fatal("expected error for nil verifier")
		}
		emptyProj := NewFirebaseVerifier("   ")
		if _, err := emptyProj.Verify(ctx, "a.b.c"); err == nil {
			t.Fatal("expected error for blank project id")
		}

		v, priv := r3NewVerifierWithKey(t, proj, "kid-1", now)

		// Malformed shapes.
		malformed := []string{
			strings.Repeat("a", maxIDTokenLen+1),
			"a.b",
			"a.b.c.d",
			"a..c",
			"a.b\nc.d",
			"a.b\rc.d",
			"!!!.b.c",
			base64.RawURLEncoding.EncodeToString([]byte("{bad-json")) + ".b.c",
			base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","kid":"kid-1"}`)) + ".b.c",
			base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","kid":"kid-1"}`)) + ".b.c",
			base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","kid":""}`)) + ".b.c",
			base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","kid":"`+strings.Repeat("k", maxJWTKidLen+1)+`"}`)) + ".b.c",
			base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","kid":"bad\x7fkid"}`)) + ".b.c",
		}
		for _, tok := range malformed {
			if _, err := v.Verify(ctx, tok); err == nil {
				t.Fatalf("expected error for malformed token (len=%d)", len(tok))
			}
		}

		// Invalid signature encoding and invalid signature bytes.
		hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","kid":"kid-1"}`))
		pld := base64.RawURLEncoding.EncodeToString([]byte(`{}`))
		if _, err := v.Verify(ctx, hdr+"."+pld+".***invalid***"); err == nil {
			t.Fatal("expected error for invalid signature base64")
		}
		if _, err := v.Verify(ctx, hdr+"."+pld+"."+base64.RawURLEncoding.EncodeToString([]byte("wrong-sig"))); err == nil {
			t.Fatal("expected error for invalid RSA signature")
		}

		// Properly signed invalid payload JSON.
		badJSONUnsigned := hdr + "." + base64.RawURLEncoding.EncodeToString([]byte("{not-json"))
		d := sha256.Sum256([]byte(badJSONUnsigned))
		s, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, d[:])
		if err != nil {
			t.Fatalf("sign: %v", err)
		}
		if _, err := v.Verify(ctx, badJSONUnsigned+"."+base64.RawURLEncoding.EncodeToString(s)); err == nil {
			t.Fatal("expected error for invalid payload JSON")
		}

		// Claim-level failures.
		badClaims := []struct {
			name   string
			mutate func(map[string]any)
		}{
			{"exp_at_skew_boundary", func(c map[string]any) { c["exp"] = now.Unix() - 60 }},
			{"iat_negative", func(c map[string]any) { c["iat"] = int64(-1) }},
			{"iat_future", func(c map[string]any) { c["iat"] = now.Unix() + 61 }},
			{"auth_time_negative", func(c map[string]any) { c["auth_time"] = int64(-1) }},
			{"auth_time_future", func(c map[string]any) { c["auth_time"] = now.Unix() + 61 }},
			{"wrong_aud", func(c map[string]any) { c["aud"] = "other-proj" }},
			{"wrong_iss", func(c map[string]any) { c["iss"] = "https://securetoken.google.com/other-proj" }},
			{"conflicting_sub_user_id", func(c map[string]any) { c["sub"] = "u1"; c["user_id"] = "u2" }},
			{"missing_uid", func(c map[string]any) { c["sub"] = ""; c["user_id"] = "" }},
			{"dotdot_uid", func(c map[string]any) { c["sub"] = "a..b" }},
			{"slash_uid", func(c map[string]any) { c["sub"] = "a/b" }},
			{"percent_uid", func(c map[string]any) { c["sub"] = "a%20b" }},
			{"ctrl_uid", func(c map[string]any) { c["sub"] = "a\x01b" }},
			{"too_long_uid", func(c map[string]any) { c["sub"] = strings.Repeat("u", 129) }},
		}
		for _, tc := range badClaims {
			t.Run(tc.name, func(t *testing.T) {
				claims := r3ValidClaims(proj, now)
				tc.mutate(claims)
				tok := r3SignJWT(t, priv, map[string]string{"alg": "RS256", "kid": "kid-1"}, claims)
				if _, err := v.Verify(ctx, tok); err == nil {
					t.Fatalf("expected error for %s", tc.name)
				}
			})
		}

		// user_id fallback when sub is empty.
		claims := r3ValidClaims(proj, now)
		claims["sub"] = ""
		claims["user_id"] = "fallback-uid-42"
		tok := r3SignJWT(t, priv, map[string]string{"alg": "RS256", "kid": "kid-1"}, claims)
		u, err := v.Verify(ctx, tok)
		if err != nil || u == nil || u.UID != "fallback-uid-42" {
			t.Fatalf("expected fallback-uid-42, got u=%+v err=%v", u, err)
		}

		// Default clock path when Now is nil.
		realNowV := NewFirebaseVerifier(proj)
		realNowV.keys = map[string]*rsa.PublicKey{"kid-1": &priv.PublicKey}
		realNowV.fetchedAt = time.Now()
		realNowV.expiresAt = time.Now().Add(time.Hour)
		expClaims := r3ValidClaims(proj, time.Now().Add(-2*time.Hour))
		expTok := r3SignJWT(t, priv, map[string]string{"alg": "RS256", "kid": "kid-1"}, expClaims)
		if _, err := realNowV.Verify(ctx, expTok); err == nil {
			t.Fatal("expected expired error with default clock")
		}
	})

	t.Run("session manager nil and config errors", func(t *testing.T) {
		var nilMgr *SessionManager
		if err := nilMgr.Err(); err != nil {
			t.Fatalf("nil Err() = %v, want nil", err)
		}
		if _, err := nilMgr.SignToken(User{UID: "u1"}); err == nil {
			t.Fatal("expected error from nil SignToken")
		}
		if _, err := nilMgr.VerifyToken("a.b"); err == nil {
			t.Fatal("expected error from nil VerifyToken")
		}
		if _, _, err := nilMgr.VerifyTokenWithIssuedAt("a.b"); err == nil {
			t.Fatal("expected error from nil VerifyTokenWithIssuedAt")
		}
		if err := nilMgr.SetSessionCookie(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil), User{UID: "u1"}); err == nil {
			t.Fatal("expected error from nil SetSessionCookie")
		}
		if u, fb, ok := nilMgr.UserFromRequestWithSource(httptest.NewRequest(http.MethodGet, "/", nil)); ok || fb || u != nil {
			t.Fatalf("expected false/false/nil, got u=%v fb=%v ok=%v", u, fb, ok)
		}

		if err := ValidateSessionSecret(" FIREBASE ", strings.Repeat("x", 31)); !errors.Is(err, ErrInvalidSessionSecret) {
			t.Fatalf("expected ErrInvalidSessionSecret, got %v", err)
		}
		if _, err := NewSessionManagerStrict("FIREBASE", "   "+strings.Repeat("x", 31)+"   ", nil); !errors.Is(err, ErrInvalidSessionSecret) {
			t.Fatalf("expected ErrInvalidSessionSecret for trimmed short secret, got %v", err)
		}
		if err := ValidateSessionSecret("none", ""); err != nil {
			t.Fatalf("expected nil error in none mode, got %v", err)
		}

		// Manually constructed SessionManager with missing secret.
		noSecret := &SessionManager{AuthMode: "firebase"}
		if _, err := noSecret.SignToken(User{UID: "u1"}); !errors.Is(err, ErrInvalidSessionSecret) {
			t.Fatalf("expected ErrInvalidSessionSecret on SignToken, got %v", err)
		}
		if _, _, err := noSecret.VerifyTokenWithIssuedAt("a.b"); !errors.Is(err, ErrInvalidSessionSecret) {
			t.Fatalf("expected ErrInvalidSessionSecret on VerifyTokenWithIssuedAt, got %v", err)
		}

		// Signed payload validation failures (valid HMAC, invalid payload semantics).
		mgr := NewSessionManager("firebase", strings.Repeat("z", 32), nil)
		mgr.TTL = 0 // exercises default TTL fallback
		tok, err := mgr.SignToken(User{UID: "ok-user"})
		if err != nil {
			t.Fatalf("SignToken with TTL=0: %v", err)
		}
		if u, iat, err := mgr.VerifyTokenWithIssuedAt(tok); err != nil || u.UID != "ok-user" || iat <= 0 {
			t.Fatalf("VerifyTokenWithIssuedAt failed: u=%+v iat=%d err=%v", u, iat, err)
		}

		signRaw := func(raw string) string {
			enc := base64.RawURLEncoding.EncodeToString([]byte(raw))
			return enc + "." + mgr.signString(enc)
		}
		badSigned := []string{
			signRaw("{not-json"),
			signRaw(`{"uid":"../evil","exp":9999999999,"iat_ns":1}`),
			signRaw(`{"uid":"ok-user","exp":0,"iat_ns":1}`),
			signRaw(`{"uid":"ok-user","exp":9999999999,"iat_ns":-1}`),
			signRaw(`{"uid":"ok-user","exp":1,"iat_ns":1}`),
		}
		for _, bt := range badSigned {
			if _, err := mgr.VerifyToken(bt); err == nil {
				t.Fatalf("expected error for invalid signed session payload")
			}
		}
		if _, err := mgr.VerifyToken(strings.Repeat("a", maxSessionTokenLen+1)); err == nil {
			t.Fatal("expected error for oversized session token")
		}
		if _, err := mgr.VerifyToken("ab\ncd.ef"); err == nil {
			t.Fatal("expected error for newline in session token")
		}
	})

	t.Run("https detection and middleware edge paths", func(t *testing.T) {
		if IsRequestHTTPS(nil) {
			t.Fatal("expected false for nil request")
		}
		tlsReq := httptest.NewRequest(http.MethodGet, "http://example.test", nil)
		tlsReq.TLS = &tls.ConnectionState{}
		if !IsRequestHTTPS(tlsReq) {
			t.Fatal("expected true when TLS is non-nil")
		}
		fwd := httptest.NewRequest(http.MethodGet, "http://example.test", nil)
		fwd.Header.Set("X-Forwarded-Proto", "HTTPS, http")
		if !IsRequestHTTPS(fwd) {
			t.Fatal("expected true for multi-hop X-Forwarded-Proto starting with HTTPS")
		}
		fwdHTTP := httptest.NewRequest(http.MethodGet, "http://example.test", nil)
		fwdHTTP.Header.Set("X-Forwarded-Proto", "http, https")
		if IsRequestHTTPS(fwdHTTP) {
			t.Fatal("expected false when first hop is http")
		}

		// Misconfigured firebase SessionManager returns 503 on protected routes, passes public routes.
		badMgr := NewSessionManager("firebase", "too-short", nil)
		nextOK := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		})
		mwBad := badMgr.Middleware(nextOK)
		for _, p := range []string{"/api/items", "/ws/events", "/api\\..\\api/items", "/api/auth/../items"} {
			rr := httptest.NewRecorder()
			mwBad.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "http://example.test"+p, nil))
			if rr.Code != http.StatusServiceUnavailable {
				t.Fatalf("path %q: got %d, want 503", p, rr.Code)
			}
		}
		for _, p := range []string{"/healthz", "/livez", "/readyz", "/api/auth/login", "/index.html"} {
			rr := httptest.NewRecorder()
			mwBad.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, p, nil))
			if rr.Code != http.StatusNoContent {
				t.Fatalf("public path %q: got %d, want 204", p, rr.Code)
			}
		}

		// Revoked cookie falls through to valid Bearer token; revoked Bearer token returns 401.
		v, priv := r3NewVerifierWithKey(t, proj, "kid-1", now)
		revoked := false
		mgr := NewSessionManager("firebase", strings.Repeat("m", 32), v)
		mgr.IsSessionRevoked = func(_ context.Context, uid string, _ int64) bool {
			return revoked && uid == "cookie-user"
		}
		cookieTok, err := mgr.SignToken(User{UID: "cookie-user"})
		if err != nil {
			t.Fatalf("SignToken: %v", err)
		}
		bearerClaims := r3ValidClaims(proj, now)
		bearerClaims["sub"] = "bearer-user"
		bearerClaims["iat"] = int64(0) // covers iatNs == 0 branch
		bearerTok := r3SignJWT(t, priv, map[string]string{"alg": "RS256", "kid": "kid-1"}, bearerClaims)

		revoked = true
		var gotUID string
		var gotFromBearer bool
		var gotIat int64
		mw := mgr.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if u := UserFromContext(r.Context()); u != nil {
				gotUID = u.UID
			}
			gotFromBearer, _ = AuthFromBearerFromContext(r.Context())
			gotIat, _ = SessionIssuedAtFromContext(r.Context())
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest(http.MethodGet, "/api/items", nil)
		req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: cookieTok})
		req.Header.Set("Authorization", "Bearer "+bearerTok)
		rr := httptest.NewRecorder()
		mw.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK || gotUID != "bearer-user" || !gotFromBearer || gotIat != 0 {
			t.Fatalf("unexpected fallthrough result: code=%d uid=%q fromBearer=%v iat=%d", rr.Code, gotUID, gotFromBearer, gotIat)
		}

		// Duplicate Authorization headers must be rejected.
		dupReq := httptest.NewRequest(http.MethodGet, "/api/items", nil)
		dupReq.Header.Add("Authorization", "Bearer "+bearerTok)
		dupReq.Header.Add("Authorization", "Bearer "+bearerTok)
		dupRR := httptest.NewRecorder()
		mw.ServeHTTP(dupRR, dupReq)
		if dupRR.Code != http.StatusUnauthorized {
			t.Fatalf("duplicate Authorization header: got %d, want 401", dupRR.Code)
		}

		// Revoked bearer token returns 401.
		mgr.IsSessionRevoked = func(_ context.Context, uid string, _ int64) bool {
			return uid == "bearer-user"
		}
		revReq := httptest.NewRequest(http.MethodGet, "/api/items", nil)
		revReq.Header.Set("Authorization", "Bearer "+bearerTok)
		revRR := httptest.NewRecorder()
		mw.ServeHTTP(revRR, revReq)
		if revRR.Code != http.StatusUnauthorized {
			t.Fatalf("revoked bearer token: got %d, want 401", revRR.Code)
		}
	})

	t.Run("refreshKeys error and cert filtering branches", func(t *testing.T) {
		goodKey := r3TestPrivateKey(t)
		weakKey, err := rsa.GenerateKey(rand.Reader, 1024)
		if err != nil {
			t.Fatalf("rsa.GenerateKey(1024): %v", err)
		}
		goodPEM := r3SelfSignedPEM(t, goodKey, now.Add(-time.Hour), now.Add(time.Hour))
		expiredPEM := r3SelfSignedPEM(t, goodKey, now.Add(-2*time.Hour), now.Add(-time.Minute))
		futurePEM := r3SelfSignedPEM(t, goodKey, now.Add(time.Minute), now.Add(time.Hour))
		invertedPEM := r3SelfSignedPEM(t, goodKey, now.Add(-time.Hour), now.Add(-time.Hour))
		weakPEM := r3SelfSignedPEM(t, weakKey, now.Add(-time.Hour), now.Add(time.Hour))
		badCertPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("not-der")}))

		errCases := []struct {
			name string
			rt   r3RoundTripFunc
		}{
			{"transport_error", func(*http.Request) (*http.Response, error) { return nil, errors.New("boom") }},
			{"http_500", func(*http.Request) (*http.Response, error) {
				return r3JSONResponse(http.StatusInternalServerError, "err", ""), nil
			}},
			{"body_read_error", func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: r3ErrReader{}}, nil
			}},
			{"invalid_json", func(*http.Request) (*http.Response, error) { return r3JSONResponse(http.StatusOK, "{bad", ""), nil }},
			{"only_invalid_certs", func(*http.Request) (*http.Response, error) {
				m := map[string]string{
					"   ":                               goodPEM,
					strings.Repeat("x", maxJWTKidLen+1): goodPEM,
					"bad\nkid":                          goodPEM,
					"not-pem":                           "garbage",
					"bad-der":                           badCertPEM,
					"expired":                           expiredPEM,
					"future":                            futurePEM,
					"inverted":                          invertedPEM,
					"weak-rsa":                          weakPEM,
				}
				raw, _ := json.Marshal(m)
				return r3JSONResponse(http.StatusOK, string(raw), ""), nil
			}},
		}
		for _, tc := range errCases {
			t.Run(tc.name, func(t *testing.T) {
				v := NewFirebaseVerifier(proj)
				v.Now = func() time.Time { return now }
				v.CertsURL = "https://certs.example.test/x509"
				v.HTTPClient = &http.Client{Transport: tc.rt}
				if err := v.refreshKeys(ctx); err == nil {
					t.Fatalf("expected error for %s", tc.name)
				}
			})
		}

		// Valid cert with Cache-Control clamping (<60s -> 1h, >24h -> 24h).
		for _, tc := range []struct {
			cc   string
			want time.Duration
		}{
			{"max-age=5", time.Hour},
			{"max-age=999999", maxCertCacheAge},
		} {
			v := NewFirebaseVerifier(proj)
			v.Now = func() time.Time { return now }
			v.CertsURL = "https://certs.example.test/x509"
			raw, _ := json.Marshal(map[string]string{"good": goodPEM, "weak": weakPEM})
			v.HTTPClient = &http.Client{Transport: r3RoundTripFunc(func(*http.Request) (*http.Response, error) {
				return r3JSONResponse(http.StatusOK, string(raw), tc.cc), nil
			})}
			if err := v.refreshKeys(ctx); err != nil {
				t.Fatalf("refreshKeys(%s): %v", tc.cc, err)
			}
			if got := v.expiresAt.Sub(now); got != tc.want {
				t.Fatalf("maxAge for %q = %v, want %v", tc.cc, got, tc.want)
			}
			if len(v.keys) != 1 || v.keys["good"] == nil {
				t.Fatalf("expected only valid 2048-bit key retained, got %d keys", len(v.keys))
			}
		}

		// Invalid URL returns NewRequest error.
		badURLV := NewFirebaseVerifier(proj)
		badURLV.CertsURL = "://invalid-url"
		if err := badURLV.refreshKeys(ctx); err == nil {
			t.Fatal("expected error for invalid certs URL")
		}
	})
}

func TestAuthRefreshCoalescingAndGraceRaceR3(t *testing.T) {
	const proj = "r3-coalesce"
	now := time.Unix(1_750_000_000, 0).UTC()
	priv := r3TestPrivateKey(t)
	goodPEM := r3SelfSignedPEM(t, priv, now.Add(-time.Hour), now.Add(2*time.Hour))
	bodyBytes, err := json.Marshal(map[string]string{"kid-new": goodPEM})
	if err != nil {
		t.Fatalf("marshal certs: %v", err)
	}

	var fetchCalls atomic.Int64
	started := make(chan struct{}, 1)
	release := make(chan struct{})

	v := NewFirebaseVerifier(proj)
	v.Now = func() time.Time { return now }
	v.CertsURL = "https://certs.example.test/x509"
	v.HTTPClient = &http.Client{
		Transport: r3RoundTripFunc(func(*http.Request) (*http.Response, error) {
			fetchCalls.Add(1)
			select {
			case started <- struct{}{}:
			default:
			}
			<-release
			return r3JSONResponse(http.StatusOK, string(bodyBytes), "max-age=600"), nil
		}),
	}

	const waiters = 16
	errs := make([]error, waiters)
	var wg sync.WaitGroup
	for i := 0; i < waiters; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, errs[idx] = v.getPublicKey(context.Background(), "kid-new")
		}(i)
	}

	<-started

	// Cancelled waiter must exit promptly without breaking coalesced call.
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := v.getPublicKey(cancelledCtx, "kid-new"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	close(release)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("waiter %d failed: %v", i, err)
		}
	}
	if got := fetchCalls.Load(); got != 1 {
		t.Fatalf("expected 1 coalesced cert fetch, got %d", got)
	}

	// Unknown kid within 30s negative-cache window must NOT trigger another fetch.
	if _, err := v.getPublicKey(context.Background(), "kid-missing"); err == nil {
		t.Fatal("expected error for unknown kid")
	}
	if got := fetchCalls.Load(); got != 1 {
		t.Fatalf("expected negative cache hit (1 fetch), got %d", got)
	}

	// Stale key grace period (<= 1h expired) serves cached key when refresh fails.
	v.HTTPClient = &http.Client{
		Transport: r3RoundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("upstream unavailable")
		}),
	}
	v.mu.Lock()
	v.expiresAt = now.Add(-30 * time.Minute)
	v.fetchedAt = now.Add(-90 * time.Minute)
	v.mu.Unlock()

	var graceWG sync.WaitGroup
	var graceFail atomic.Int64
	for i := 0; i < 8; i++ {
		graceWG.Add(1)
		go func() {
			defer graceWG.Done()
			if k, err := v.getPublicKey(context.Background(), "kid-new"); err != nil || k == nil {
				graceFail.Add(1)
			}
		}()
	}
	graceWG.Wait()
	if graceFail.Load() != 0 {
		t.Fatalf("expected grace-period stale key fallback, got %d failures", graceFail.Load())
	}

	// Past 1h grace window, failed refresh returns error.
	v.mu.Lock()
	v.expiresAt = now.Add(-61 * time.Minute)
	v.mu.Unlock()
	if _, err := v.getPublicKey(context.Background(), "kid-new"); err == nil {
		t.Fatal("expected error once key is past 1h grace window")
	}
}

func TestAuthSessionAndMiddlewareRaceR3(t *testing.T) {
	const proj = "r3-race"
	now := time.Unix(1_750_000_000, 0).UTC()
	v, priv := r3NewVerifierWithKey(t, proj, "kid-race", now)
	bearerJWT := r3SignJWT(t, priv, map[string]string{"alg": "RS256", "kid": "kid-race"}, r3ValidClaims(proj, now))

	mgr := NewSessionManager("firebase", strings.Repeat("r", 32), v)
	mgr.IsSessionRevoked = func(_ context.Context, _ string, _ int64) bool { return false }

	mw := mgr.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !IsEmailVerified(r.Context()) || UserFromContext(r.Context()) == nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if _, ok := SessionIssuedAtFromContext(r.Context()); !ok {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if _, ok := AuthFromBearerFromContext(r.Context()); !ok {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))

	var wg sync.WaitGroup
	var fail atomic.Int64
	const workers = 12
	const iters = 25
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			user := User{UID: "user-r3-1", EmailVerified: true}
			for j := 0; j < iters; j++ {
				if (id+j)%2 == 0 {
					w := httptest.NewRecorder()
					r := httptest.NewRequest(http.MethodPost, "/api/auth/session", nil)
					if err := mgr.SetSessionCookie(w, r, user); err != nil {
						fail.Add(1)
						continue
					}
					cookies := w.Result().Cookies()
					if len(cookies) != 1 {
						fail.Add(1)
						continue
					}
					apiReq := httptest.NewRequest(http.MethodGet, "/api/items", nil)
					apiReq.AddCookie(cookies[0])
					rr := httptest.NewRecorder()
					mw.ServeHTTP(rr, apiReq)
					if rr.Code != http.StatusOK {
						fail.Add(1)
					}
					mgr.ClearSessionCookie(httptest.NewRecorder(), r)
				} else {
					apiReq := httptest.NewRequest(http.MethodGet, "/api/items", nil)
					apiReq.Header.Set("Authorization", "Bearer "+bearerJWT)
					rr := httptest.NewRecorder()
					mw.ServeHTTP(rr, apiReq)
					if rr.Code != http.StatusOK {
						fail.Add(1)
					}
				}
			}
		}(i)
	}
	wg.Wait()
	if fail.Load() != 0 {
		t.Fatalf("encountered %d failures in concurrent auth race test", fail.Load())
	}
}

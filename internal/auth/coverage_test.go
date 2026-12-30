package auth

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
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
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/db"
)

func TestContextAndCookieHelpers(t *testing.T) {
	// Nil context safety
	if v, ok := SessionIssuedAtFromContext(nil); ok || v != 0 {
		t.Fatalf("expected (0, false) for nil ctx, got (%d, %v)", v, ok)
	}
	if u := UserFromContext(nil); u != nil {
		t.Fatalf("expected nil user for nil ctx, got %+v", u)
	}

	// Empty context
	if v, ok := SessionIssuedAtFromContext(context.Background()); ok || v != 0 {
		t.Fatalf("expected (0, false) for empty ctx, got (%d, %v)", v, ok)
	}
	if u := UserFromContext(context.Background()); u != nil {
		t.Fatalf("expected nil user for empty ctx, got %+v", u)
	}

	// Populated context
	ctx := WithSessionIssuedAt(WithUser(context.Background(), &User{UID: "u1"}), 123456)
	if v, ok := SessionIssuedAtFromContext(ctx); !ok || v != 123456 {
		t.Fatalf("expected (123456, true), got (%d, %v)", v, ok)
	}
	if u := UserFromContext(ctx); u == nil || u.UID != "u1" {
		t.Fatalf("expected u1, got %+v", u)
	}

	// IsRequestHTTPS / cookieSecure / ClearSessionCookie / UserFromRequest
	tlsReq := httptest.NewRequest(http.MethodGet, "/", nil)
	tlsReq.TLS = &tls.ConnectionState{}
	if !IsRequestHTTPS(tlsReq) {
		t.Fatal("expected TLS request to be HTTPS")
	}

	var nilMgr *SessionManager
	if nilMgr.Err() != nil {
		t.Fatal("expected nil error for nil manager")
	}
	if nilMgr.cookieSecure(tlsReq) != true {
		t.Fatal("expected nil manager cookieSecure to follow request TLS")
	}
	if _, err := nilMgr.SignToken(User{UID: "u1"}); err == nil {
		t.Fatal("expected error from nil SignToken")
	}
	if _, _, err := nilMgr.VerifyTokenWithIssuedAt("a.b"); err == nil {
		t.Fatal("expected error from nil VerifyTokenWithIssuedAt")
	}
	if u, ok := nilMgr.UserFromRequest(tlsReq); ok || u != nil {
		t.Fatal("expected false from nil UserFromRequest")
	}

	mgr := NewSessionManager("none", "short", nil)
	if mgr.Err() != nil {
		t.Fatalf("expected nil Err for none mode, got %v", mgr.Err())
	}
	// ClearSessionCookie
	rec := httptest.NewRecorder()
	mgr.ForceSecureCookie = true
	mgr.ClearSessionCookie(rec, httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil))
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != SessionCookieName || cookies[0].MaxAge != -1 || !cookies[0].Secure || !cookies[0].HttpOnly {
		t.Fatalf("unexpected cleared cookie: %+v", cookies)
	}

	// SetSessionCookie with TTL <= 0 fallback
	mgr.TTL = 0
	recSet := httptest.NewRecorder()
	if err := mgr.SetSessionCookie(recSet, httptest.NewRequest(http.MethodPost, "/api/auth/session", nil), User{UID: "user-1"}); err != nil {
		t.Fatalf("SetSessionCookie: %v", err)
	}
	setCookies := recSet.Result().Cookies()
	if len(setCookies) != 1 {
		t.Fatalf("expected 1 cookie, got %d", len(setCookies))
	}
	reqWithCookie := httptest.NewRequest(http.MethodGet, "/api/items", nil)
	reqWithCookie.AddCookie(setCookies[0])
	if u, ok := mgr.UserFromRequest(reqWithCookie); !ok || u.UID != "user-1" {
		t.Fatalf("expected user-1 from cookie via UserFromRequest, got u=%+v ok=%v", u, ok)
	}

	// Middleware in none mode injects db.DefaultUserID
	var gotUID string
	mgr.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUID = db.UserIDFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	})).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/items", nil))
	if gotUID != db.DefaultUserID {
		t.Fatalf("expected DefaultUserID in none mode, got %q", gotUID)
	}
}

func TestSessionTokenErrorBranches(t *testing.T) {
	mgr := NewSessionManager("firebase", strings.Repeat("s", MinSessionSecretBytes), nil)

	// Zero-value TTL & malformed tokens
	for _, tok := range []string{"", "onlyone", "a.b.c", ".sig", "payload."} {
		if _, _, err := mgr.VerifyTokenWithIssuedAt(tok); err == nil {
			t.Fatalf("expected malformed token %q to fail", tok)
		}
	}

	// Valid signature over invalid base64 payload
	badB64 := "!!!bad!!!"
	if _, _, err := mgr.VerifyTokenWithIssuedAt(badB64 + "." + mgr.signString(badB64)); err == nil {
		t.Fatal("expected invalid base64 payload to fail")
	}

	// Valid signature over invalid JSON payload
	badJSON := base64.RawURLEncoding.EncodeToString([]byte("{not-json"))
	if _, _, err := mgr.VerifyTokenWithIssuedAt(badJSON + "." + mgr.signString(badJSON)); err == nil {
		t.Fatal("expected invalid JSON payload to fail")
	}

	// Valid signature over expired payload
	expRaw, _ := json.Marshal(sessionPayload{User: User{UID: "u1"}, Exp: time.Now().Add(-time.Hour).Unix(), IatNano: 1})
	expEnc := base64.RawURLEncoding.EncodeToString(expRaw)
	if _, _, err := mgr.VerifyTokenWithIssuedAt(expEnc + "." + mgr.signString(expEnc)); err == nil {
		t.Fatal("expected expired session payload to fail")
	}

	// Valid signature mismatch
	if _, _, err := mgr.VerifyTokenWithIssuedAt(expEnc + ".wrongsig"); err == nil {
		t.Fatal("expected wrong signature to fail")
	}

	// Misconfigured SetSessionCookie
	badMgr := NewSessionManager("firebase", "short", nil)
	if err := badMgr.SetSessionCookie(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/", nil), User{UID: "u1"}); err == nil {
		t.Fatal("expected SetSessionCookie to fail on misconfigured manager")
	}
}

func TestFirebaseVerifierErrorAndCertEdgeBranches(t *testing.T) {
	if !hasControlChar("abc\x00") || !hasControlChar("abc\x7f") || hasControlChar("abc-123") {
		t.Fatal("unexpected hasControlChar result")
	}
	if parseMaxAge("") != 0 || parseMaxAge("no-cache") != 0 || parseMaxAge("max-age=bad") != 0 || parseMaxAge("max-age=-5") != 0 {
		t.Fatal("unexpected parseMaxAge fallback")
	}

	var nilV *FirebaseVerifier
	if _, err := nilV.Verify(context.Background(), "a.b.c"); err == nil {
		t.Fatal("expected nil verifier to fail")
	}

	v := NewFirebaseVerifier("proj-err")
	v.Now = nil
	if v.now().IsZero() {
		t.Fatal("expected fallback time.Now()")
	}

	for _, tok := range []string{
		strings.Repeat("a", maxIDTokenLen+1),
		"a.b",
		"a..c",
		"!!!.b.c",
		base64.RawURLEncoding.EncodeToString([]byte("{")) + ".b.c",
		base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","kid":"k1"}`)) + ".b.c",
		base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","kid":"bad\nkid"}`)) + ".b.c",
	} {
		if _, err := v.Verify(context.Background(), tok); err == nil {
			t.Fatalf("expected Verify to reject malformed token %q", tok[:min(20, len(tok))])
		}
	}

	// Build a valid cert server for claim-level error tests
	const proj = "proj-claims"
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	now := time.Now()
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "test"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(time.Hour),
	}
	der, _ := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)
	certPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))

	mode := "valid"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode {
		case "status500":
			w.WriteHeader(http.StatusInternalServerError)
		case "badjson":
			_, _ = w.Write([]byte("{bad"))
		case "nocerts":
			ecKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			ecDER, _ := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &ecKey.PublicKey, ecKey)
			ecPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ecDER}))
			expTmpl := tmpl
			expTmpl.NotBefore = now.Add(-2 * time.Hour)
			expTmpl.NotAfter = now.Add(-time.Hour)
			expDER, _ := x509.CreateCertificate(rand.Reader, &expTmpl, &expTmpl, &priv.PublicKey, priv)
			expPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: expDER}))
			_ = json.NewEncoder(w).Encode(map[string]string{
				"notpem":  "garbage",
				"badx509": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("bad")})),
				"ec":      ecPEM,
				"expired": expPEM,
			})
		default:
			w.Header().Set("Cache-Control", "public, max-age=10")
			_ = json.NewEncoder(w).Encode(map[string]string{"kid-c": certPEM})
		}
	}))
	defer srv.Close()

	vc := NewFirebaseVerifier(proj)
	vc.CertsURL = srv.URL
	vc.HTTPClient = srv.Client()

	// Exercise refreshKeys failure paths
	mode = "status500"
	if err := vc.refreshKeys(context.Background()); err == nil {
		t.Fatal("expected error for HTTP 500")
	}
	mode = "badjson"
	if err := vc.refreshKeys(context.Background()); err == nil {
		t.Fatal("expected error for invalid cert JSON")
	}
	mode = "nocerts"
	if err := vc.refreshKeys(context.Background()); err == nil {
		t.Fatal("expected error for no valid RSA certs")
	}

	// Valid refresh with short max-age (<60s -> defaults to 1h)
	mode = "valid"
	if err := vc.refreshKeys(context.Background()); err != nil {
		t.Fatalf("refreshKeys valid: %v", err)
	}
	// Unknown kid while recently fetched returns immediately without error from refresh
	if _, err := vc.getPublicKey(context.Background(), "missing-kid"); err == nil {
		t.Fatal("expected error for unknown kid")
	}

	baseClaims := func() map[string]any {
		return map[string]any{
			"iss":       "https://securetoken.google.com/" + proj,
			"aud":       proj,
			"user_id":   "uid-from-user-id",
			"iat":       now.Unix() - 5,
			"exp":       now.Unix() + 3600,
			"auth_time": now.Unix() - 5,
		}
	}
	hdr := map[string]any{"alg": "RS256", "kid": "kid-c"}

	// user_id fallback when sub is omitted
	u, err := vc.Verify(context.Background(), signCustomJWT(t, priv, hdr, baseClaims()))
	if err != nil || u.UID != "uid-from-user-id" {
		t.Fatalf("expected user_id fallback, got u=%+v err=%v", u, err)
	}

	// Invalid signature encoding & bad signature
	hdrEnc := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","kid":"kid-c"}`))
	if _, err := vc.Verify(context.Background(), hdrEnc+".abc.!!!"); err == nil {
		t.Fatal("expected invalid sig encoding error")
	}
	if _, err := vc.Verify(context.Background(), hdrEnc+".abc.YWJj"); err == nil {
		t.Fatal("expected invalid sig error")
	}

	// Future iat, future auth_time, bad aud, bad iss
	cBad := baseClaims()
	cBad["iat"] = now.Unix() + 600
	if _, err := vc.Verify(context.Background(), signCustomJWT(t, priv, hdr, cBad)); err == nil {
		t.Fatal("expected future iat error")
	}
	cBad = baseClaims()
	cBad["auth_time"] = now.Unix() + 600
	if _, err := vc.Verify(context.Background(), signCustomJWT(t, priv, hdr, cBad)); err == nil {
		t.Fatal("expected future auth_time error")
	}
	cBad = baseClaims()
	cBad["aud"] = "wrong-aud"
	if _, err := vc.Verify(context.Background(), signCustomJWT(t, priv, hdr, cBad)); err == nil {
		t.Fatal("expected bad aud error")
	}
	cBad = baseClaims()
	cBad["iss"] = "https://evil.example.com"
	if _, err := vc.Verify(context.Background(), signCustomJWT(t, priv, hdr, cBad)); err == nil {
		t.Fatal("expected bad iss error")
	}

	// Stale cached key grace period when refresh fails within 1h of expiry
	mode = "status500"
	vc.mu.Lock()
	vc.expiresAt = now.Add(-10 * time.Minute)
	vc.fetchedAt = now.Add(-2 * time.Hour)
	vc.mu.Unlock()
	if key, err := vc.getPublicKey(context.Background(), "kid-c"); err != nil || key == nil {
		t.Fatalf("expected stale key grace return, got err=%v", err)
	}

	// Beyond 1h grace period returns refresh error
	vc.mu.Lock()
	vc.expiresAt = now.Add(-2 * time.Hour)
	vc.mu.Unlock()
	if _, err := vc.getPublicKey(context.Background(), "kid-c"); err == nil {
		t.Fatal("expected error beyond stale key grace period")
	}

	// Route classification coverage
	for _, pub := range []string{"/", "/index.html", "/readyz", "/api/auth/session"} {
		if !isPublicRoute(pub) {
			t.Fatalf("expected %q to be public", pub)
		}
	}
	for _, privPath := range []string{"/api", "/api/items", "/ws", "/ws/voice"} {
		if isPublicRoute(privPath) {
			t.Fatalf("expected %q to be protected", privPath)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type errReadCloser struct{}

func (errReadCloser) Read([]byte) (int, error) { return 0, errors.New("read failed") }
func (errReadCloser) Close() error             { return nil }

func signRawJWT(t *testing.T, priv *rsa.PrivateKey, hdrSegment, payloadSegment string) string {
	t.Helper()
	unsigned := hdrSegment + "." + payloadSegment
	digest := sha256.Sum256([]byte(unsigned))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatalf("SignPKCS1v15: %v", err)
	}
	return unsigned + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func makeTestRSACert(t *testing.T, now time.Time) (*rsa.PrivateKey, string) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(42),
		Subject:      pkix.Name{CommonName: "firebase-edge"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	return priv, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func TestFirebaseVerifyPayloadAndBoundaryEdgeCases(t *testing.T) {
	const proj = "proj-boundaries"
	fixedNow := time.Unix(1_700_000_000, 0)
	priv, certPEM := makeTestRSACert(t, fixedNow)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=300")
		_ = json.NewEncoder(w).Encode(map[string]string{"kid-b": certPEM})
	}))
	defer srv.Close()

	v := NewFirebaseVerifier(proj)
	v.CertsURL = srv.URL
	v.HTTPClient = srv.Client()
	v.Now = func() time.Time { return fixedNow }

	// Empty ProjectID rejected
	if _, err := (&FirebaseVerifier{}).Verify(context.Background(), "a.b.c"); err == nil {
		t.Fatal("expected empty ProjectID error")
	}

	// Whitespace-only and oversized kid rejected
	for _, hdr := range []string{
		`{"alg":"RS256","kid":"   "}`,
		`{"alg":"RS256","kid":"` + strings.Repeat("k", maxJWTKidLen+1) + `"}`,
	} {
		tok := base64.RawURLEncoding.EncodeToString([]byte(hdr)) + ".abc.def"
		if _, err := v.Verify(context.Background(), tok); err == nil {
			t.Fatalf("expected invalid kid header %s to fail", hdr)
		}
	}

	hdrEnc := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","kid":"kid-b"}`))

	// Valid signature over invalid base64 payload
	if _, err := v.Verify(context.Background(), signRawJWT(t, priv, hdrEnc, "!!!not-base64!!!")); err == nil || !strings.Contains(err.Error(), "payload encoding") {
		t.Fatalf("expected payload encoding error, got %v", err)
	}

	// Valid signature over invalid JSON payload
	badJSONEnc := base64.RawURLEncoding.EncodeToString([]byte("{not-json"))
	if _, err := v.Verify(context.Background(), signRawJWT(t, priv, hdrEnc, badJSONEnc)); err == nil || !strings.Contains(err.Error(), "payload JSON") {
		t.Fatalf("expected payload JSON error, got %v", err)
	}

	// Unknown kid triggers refresh then still fails with "unknown signing key id"
	v.mu.Lock()
	v.fetchedAt = fixedNow.Add(-2 * time.Minute)
	v.expiresAt = fixedNow.Add(-time.Minute)
	v.mu.Unlock()
	unkHdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","kid":"kid-absent"}`))
	if _, err := v.Verify(context.Background(), unkHdr+".abc.def"); err == nil || !strings.Contains(err.Error(), "unknown signing key id") {
		t.Fatalf("expected unknown signing key id after refresh, got %v", err)
	}

	// Clock-skew exact boundary tests (clockSkew = 60s)
	now := fixedNow.Unix()
	hdr := map[string]any{"alg": "RS256", "kid": "kid-b"}
	base := func() map[string]any {
		return map[string]any{
			"iss":       "https://securetoken.google.com/" + proj,
			"aud":       proj,
			"sub":       strings.Repeat("u", 128),
			"email":     "  reader@example.com  ",
			"name":      "  Reader  ",
			"picture":   "  https://example.com/p.png  ",
			"iat":       now,
			"exp":       now + 300,
			"auth_time": now,
		}
	}

	// exp == now-60 fails with "token expired"; exp == now-59 passes
	c := base()
	c["exp"] = now - 60
	if _, err := v.Verify(context.Background(), signCustomJWT(t, priv, hdr, c)); err == nil || !strings.Contains(err.Error(), "token expired") {
		t.Fatalf("expected token expired at exp==now-60, got %v", err)
	}
	c["exp"] = now - 59
	u, err := v.Verify(context.Background(), "  "+signCustomJWT(t, priv, hdr, c)+"  ")
	if err != nil {
		t.Fatalf("expected valid token at exp==now-59, got %v", err)
	}
	if len(u.UID) != 128 || u.Email != "reader@example.com" || u.Name != "Reader" || u.Picture != "https://example.com/p.png" {
		t.Fatalf("unexpected trimmed user fields: %+v", u)
	}

	// iat == now+60 passes; iat == now+61 fails
	c = base()
	c["iat"] = now + 60
	if _, err := v.Verify(context.Background(), signCustomJWT(t, priv, hdr, c)); err != nil {
		t.Fatalf("expected valid token at iat==now+60, got %v", err)
	}
	c["iat"] = now + 61
	if _, err := v.Verify(context.Background(), signCustomJWT(t, priv, hdr, c)); err == nil {
		t.Fatal("expected future iat error at iat==now+61")
	}

	// auth_time == now+60 passes; auth_time == now+61 fails
	c = base()
	c["auth_time"] = now + 60
	if _, err := v.Verify(context.Background(), signCustomJWT(t, priv, hdr, c)); err != nil {
		t.Fatalf("expected valid token at auth_time==now+60, got %v", err)
	}
	c["auth_time"] = now + 61
	if _, err := v.Verify(context.Background(), signCustomJWT(t, priv, hdr, c)); err == nil {
		t.Fatal("expected invalid auth_time error at auth_time==now+61")
	}

	// Empty sub with invalid user_id fails
	c = base()
	delete(c, "sub")
	c["user_id"] = "../escape"
	if _, err := v.Verify(context.Background(), signCustomJWT(t, priv, hdr, c)); err == nil {
		t.Fatal("expected invalid user_id to fail")
	}
}

func TestFirebaseRefreshKeysAndCoalescingErrors(t *testing.T) {
	now := time.Now()
	_, certPEM := makeTestRSACert(t, now)

	// 1. Empty CertsURL defaults to DefaultFirebaseCertsURL (intercepted offline)
	var seenURL string
	v := NewFirebaseVerifier("proj-refresh")
	v.CertsURL = ""
	v.HTTPClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			seenURL = r.URL.String()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Cache-Control": []string{"public, max-age=120"}},
				Body:       io.NopCloser(strings.NewReader(`{"kid-d":` + mustJSONString(certPEM) + `}`)),
			}, nil
		}),
	}
	if err := v.refreshKeys(context.Background()); err != nil {
		t.Fatalf("refreshKeys default URL: %v", err)
	}
	if seenURL != DefaultFirebaseCertsURL {
		t.Fatalf("expected DefaultFirebaseCertsURL, got %q", seenURL)
	}

	// 2. Malformed CertsURL fails in NewRequestWithContext
	v.CertsURL = "://invalid-url"
	if err := v.refreshKeys(context.Background()); err == nil {
		t.Fatal("expected error for malformed CertsURL")
	}

	// 3. Transport error wrapped
	v.CertsURL = "http://127.0.0.1:0/certs"
	v.HTTPClient = &http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("dial boom")
		}),
	}
	if err := v.refreshKeys(context.Background()); err == nil || !strings.Contains(err.Error(), "fetch firebase certs") {
		t.Fatalf("expected wrapped transport error, got %v", err)
	}

	// 4. Response body read error
	v.HTTPClient = &http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       errReadCloser{},
			}, nil
		}),
	}
	if err := v.refreshKeys(context.Background()); err == nil {
		t.Fatal("expected body read error")
	}

	// 5. Nil HTTPClient falls back to http.DefaultClient (against local httptest.Server)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=120")
		_ = json.NewEncoder(w).Encode(map[string]string{"kid-default-client": certPEM})
	}))
	defer srv.Close()
	v.CertsURL = srv.URL
	v.HTTPClient = nil
	if err := v.refreshKeys(context.Background()); err != nil {
		t.Fatalf("refreshKeys with nil HTTPClient: %v", err)
	}

	// 6. refreshKeysCoalesced returns nil immediately when already refreshed
	v.mu.Lock()
	v.fetchedAt = now
	v.mu.Unlock()
	if err := v.refreshKeysCoalesced(context.Background(), now.Add(-time.Minute)); err != nil {
		t.Fatalf("expected alreadyRefreshed shortcut to return nil, got %v", err)
	}

	// 7. Initiator and waiter context cancellation while fetch is blocked
	started := make(chan struct{})
	release := make(chan struct{})
	vc := NewFirebaseVerifier("proj-cancel")
	vc.CertsURL = "http://example.invalid/certs"
	vc.HTTPClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			select {
			case <-started:
			default:
				close(started)
			}
			<-release
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"kid-c":` + mustJSONString(certPEM) + `}`)),
			}, nil
		}),
	}

	initCtx, initCancel := context.WithCancel(context.Background())
	initErrCh := make(chan error, 1)
	go func() {
		initErrCh <- vc.refreshKeysCoalesced(initCtx, time.Time{})
	}()

	<-started

	waitCtx, waitCancel := context.WithCancel(context.Background())
	waitErrCh := make(chan error, 1)
	go func() {
		waitErrCh <- vc.refreshKeysCoalesced(waitCtx, time.Time{})
	}()

	waitCancel()
	if err := <-waitErrCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected waiter context.Canceled, got %v", err)
	}

	initCancel()
	if err := <-initErrCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected initiator context.Canceled, got %v", err)
	}
	close(release)
}

func mustJSONString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestSessionManagerEdgeBranches(t *testing.T) {
	// SignToken rejects firebase mode with short secret even when configErr == nil
	shortMgr := &SessionManager{AuthMode: "firebase", secret: []byte("too-short")}
	if _, err := shortMgr.SignToken(User{UID: "u1"}); !errors.Is(err, ErrInvalidSessionSecret) {
		t.Fatalf("expected ErrInvalidSessionSecret, got %v", err)
	}

	// VerifyTokenWithIssuedAt rejects invalid exp / negative iat_ns / exp == now
	mgr := NewSessionManager("firebase", strings.Repeat("m", MinSessionSecretBytes), nil)
	for _, sp := range []sessionPayload{
		{User: User{UID: "u1"}, Exp: 0, IatNano: 1},
		{User: User{UID: "u1"}, Exp: time.Now().Add(time.Hour).Unix(), IatNano: -1},
		{User: User{UID: "u1"}, Exp: time.Now().Unix(), IatNano: 1},
		{User: User{UID: "../bad"}, Exp: time.Now().Add(time.Hour).Unix(), IatNano: 1},
	} {
		raw, _ := json.Marshal(sp)
		enc := base64.RawURLEncoding.EncodeToString(raw)
		if _, _, err := mgr.VerifyTokenWithIssuedAt(enc + "." + mgr.signString(enc)); err == nil {
			t.Fatalf("expected VerifyTokenWithIssuedAt to reject %+v", sp)
		}
	}

	// Bearer token with missing/zero iat sets issuedAtNano = 0, and revoked cookie falls through to valid Bearer token.
	const proj = "proj-iat"
	now := time.Now()
	priv, certPEM := makeTestRSACert(t, now)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=300")
		_ = json.NewEncoder(w).Encode(map[string]string{"kid-i": certPEM})
	}))
	defer srv.Close()

	verifier := NewFirebaseVerifier(proj)
	verifier.CertsURL = srv.URL
	verifier.HTTPClient = srv.Client()

	mgr = NewSessionManager("firebase", strings.Repeat("z", MinSessionSecretBytes), verifier)
	cookieTok, err := mgr.SignToken(User{UID: "cookie-user"})
	if err != nil {
		t.Fatalf("SignToken: %v", err)
	}
	bearerJWT := signCustomJWT(t, priv, map[string]any{"alg": "RS256", "kid": "kid-i"}, map[string]any{
		"iss": "https://securetoken.google.com/" + proj,
		"aud": proj,
		"sub": "bearer-user",
		"iat": 0,
		"exp": now.Unix() + 3600,
	})

	var sawBearerCheck bool
	mgr.IsSessionRevoked = func(_ context.Context, uid string, iatNano int64) bool {
		if uid == "cookie-user" {
			return true // revoke cookie to force fallthrough
		}
		if uid == "bearer-user" && iatNano == 0 {
			sawBearerCheck = true
		}
		return false
	}

	req := httptest.NewRequest(http.MethodGet, "/api/items", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: cookieTok})
	req.Header.Set("Authorization", "bEaReR "+bearerJWT)

	u, iatNs, fromBearer, ok := mgr.userFromRequestDetailed(req)
	if !ok || !fromBearer || u.UID != "bearer-user" || iatNs != 0 || !sawBearerCheck {
		t.Fatalf("expected fallthrough to bearer-user with iatNs=0, got u=%+v iatNs=%d fromBearer=%v ok=%v checked=%v", u, iatNs, fromBearer, ok, sawBearerCheck)
	}

	// Empty bearer token rejected
	emptyBearerReq := httptest.NewRequest(http.MethodGet, "/api/items", nil)
	emptyBearerReq.Header.Set("Authorization", "Bearer   ")
	if _, ok := mgr.UserFromRequest(emptyBearerReq); ok {
		t.Fatal("expected empty Bearer header to fail")
	}

	// Middleware on public route when misconfigured still calls next
	badMgr := NewSessionManager("firebase", "short", verifier)
	var pubCalled bool
	rec := httptest.NewRecorder()
	badMgr.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pubCalled = true
		w.WriteHeader(http.StatusOK)
	})).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if !pubCalled || rec.Code != http.StatusOK {
		t.Fatalf("expected public route to pass when misconfigured, called=%v code=%d", pubCalled, rec.Code)
	}
}

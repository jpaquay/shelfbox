package auth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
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

package auth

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

func generateTestCertAndJWT(t *testing.T, projectID, kid, sub string, expOffset time.Duration) (string, string) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "firebase-test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})

	hdrRaw, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": kid, "typ": "JWT"})
	now := time.Now().Unix()
	claimsRaw, _ := json.Marshal(map[string]any{
		"iss":            "https://securetoken.google.com/" + projectID,
		"aud":            projectID,
		"sub":            sub,
		"email":          "reader@example.com",
		"email_verified": true,
		"name":           "Test Reader",
		"picture":        "https://example.com/avatar.png",
		"iat":            now - 10,
		"exp":            now + int64(expOffset.Seconds()),
	})
	unsigned := base64.RawURLEncoding.EncodeToString(hdrRaw) + "." + base64.RawURLEncoding.EncodeToString(claimsRaw)
	digest := sha256.Sum256([]byte(unsigned))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatalf("SignPKCS1v15: %v", err)
	}
	return string(pemBytes), unsigned + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func TestFirebaseVerifierAndSessionMiddleware(t *testing.T) {
	const projectID = "shelfbox-test-proj"
	certPEM, validJWT := generateTestCertAndJWT(t, projectID, "kid-1", "uid-abc", time.Hour)
	_, expiredJWT := generateTestCertAndJWT(t, projectID, "kid-1", "uid-abc", -10*time.Minute)

	certsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=300")
		_ = json.NewEncoder(w).Encode(map[string]string{"kid-1": certPEM})
	}))
	defer certsSrv.Close()

	verifier := NewFirebaseVerifier(projectID)
	verifier.CertsURL = certsSrv.URL
	verifier.HTTPClient = certsSrv.Client()

	u, err := verifier.Verify(t.Context(), validJWT)
	if err != nil {
		t.Fatalf("expected valid JWT to verify, got: %v", err)
	}
	if u.UID != "uid-abc" || u.Email != "reader@example.com" || u.IssuedAt <= 0 {
		t.Fatalf("unexpected user: %+v", u)
	}

	if _, err := verifier.Verify(t.Context(), expiredJWT); err == nil {
		t.Fatal("expected expired JWT to fail")
	}

	mgr := NewSessionManager("firebase", "super-secret-signing-key-1234567890", verifier)

	var seenUID string
	protected := mgr.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenUID = db.UserIDFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	}))

	// 1. Unauthenticated /api/items -> 401
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/items", nil)
	protected.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated /api/items, got %d", rec.Code)
	}

	// 2. Public routes /healthz & /livez allowed
	for _, pub := range []string{"/healthz", "/livez"} {
		rec = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodGet, pub, nil)
		protected.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 for %s, got %d", pub, rec.Code)
		}
	}

	// IsEmailVerified must fail closed when no user is in context.
	if IsEmailVerified(t.Context()) {
		t.Fatal("expected IsEmailVerified(empty ctx) to fail closed (false)")
	}
	if !IsEmailVerified(WithUser(t.Context(), &User{UID: "u1", EmailVerified: true})) {
		t.Fatal("expected IsEmailVerified to return true for verified user")
	}

	// 3. Bearer token -> 200 + tenant UID injected + fromBearer=true
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/items", nil)
	req.Header.Set("Authorization", "Bearer "+validJWT)
	if gotU, fromBearer, ok := mgr.UserFromRequestWithSource(req); !ok || !fromBearer || gotU.UID != "uid-abc" {
		t.Fatalf("expected fromBearer=true & uid-abc, got u=%+v fromBearer=%v ok=%v", gotU, fromBearer, ok)
	}
	protected.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || seenUID != "uid-abc" {
		t.Fatalf("expected 200 & uid-abc, got code=%d uid=%q", rec.Code, seenUID)
	}

	// 4. Signed session cookie -> 200 + tenant UID injected + fromBearer=false
	tok, err := mgr.SignToken(*u)
	if err != nil {
		t.Fatalf("SignToken: %v", err)
	}
	seenUID = ""
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/items", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: tok})
	if gotU, fromBearer, ok := mgr.UserFromRequestWithSource(req); !ok || fromBearer || gotU.UID != "uid-abc" {
		t.Fatalf("expected fromBearer=false & uid-abc, got u=%+v fromBearer=%v ok=%v", gotU, fromBearer, ok)
	}
	protected.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || seenUID != "uid-abc" {
		t.Fatalf("expected 200 & uid-abc via cookie, got code=%d uid=%q", rec.Code, seenUID)
	}

	// 4b. Session revocation rejects tokens issued before cutoff while accepting newer tokens.
	revokedCutoff := time.Now().Add(time.Millisecond).UnixNano()
	mgr.IsSessionRevoked = func(_ context.Context, uid string, iatNano int64) bool {
		return uid == "uid-abc" && iatNano < revokedCutoff
	}
	if _, _, ok := mgr.UserFromRequestWithSource(req); ok {
		t.Fatal("expected revoked cookie to be rejected")
	}
	mgr.IsSessionRevoked = nil

	// 4c. ForceSecureCookie sets Secure=true even on non-TLS HTTP requests.
	mgr.ForceSecureCookie = true
	cookieRec := httptest.NewRecorder()
	if err := mgr.SetSessionCookie(cookieRec, httptest.NewRequest(http.MethodPost, "/api/auth/session", nil), *u); err != nil {
		t.Fatalf("SetSessionCookie: %v", err)
	}
	cookies := cookieRec.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].Secure || !cookies[0].HttpOnly {
		t.Fatalf("expected Secure+HttpOnly cookie, got %+v", cookies)
	}
	mgr.ForceSecureCookie = false

	// 5. Path traversal / double-slash normalization cannot bypass auth on /api or /ws.
	for _, tricky := range []string{"/api//items", "/x/../api/items", "/ws/../ws/voice"} {
		if isPublicRoute(tricky) {
			t.Fatalf("expected isPublicRoute(%q) == false", tricky)
		}
	}

	// 6. Comma-separated X-Forwarded-Proto header detected as HTTPS.
	httpsReq := httptest.NewRequest(http.MethodGet, "/", nil)
	httpsReq.Header.Set("X-Forwarded-Proto", "https, http")
	if !isHTTPS(httpsReq) {
		t.Fatal("expected comma-separated X-Forwarded-Proto 'https, http' to be detected as HTTPS")
	}
}

func TestSessionManagerFailClosedWhenSecretMissingOrShort(t *testing.T) {
	const projectID = "shelfbox-failclosed-proj"
	certPEM, validJWT := generateTestCertAndJWT(t, projectID, "kid-fc", "uid-fc", time.Hour)

	certsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=300")
		_ = json.NewEncoder(w).Encode(map[string]string{"kid-fc": certPEM})
	}))
	defer certsSrv.Close()

	verifier := NewFirebaseVerifier(projectID)
	verifier.CertsURL = certsSrv.URL
	verifier.HTTPClient = certsSrv.Client()

	for _, badSecret := range []string{"", "   ", "too-short-secret", strings.Repeat("a", MinSessionSecretBytes-1)} {
		if err := ValidateSessionSecret("firebase", badSecret); err == nil {
			t.Fatalf("expected ValidateSessionSecret to reject secret of len %d", len(badSecret))
		}
		if _, err := NewSessionManagerStrict("firebase", badSecret, verifier); err == nil {
			t.Fatalf("expected NewSessionManagerStrict to fail for secret of len %d", len(badSecret))
		}

		mgr := NewSessionManager("firebase", badSecret, verifier)
		if mgr.Err() == nil {
			t.Fatalf("expected non-nil Err() for secret of len %d", len(badSecret))
		}
		if _, err := mgr.SignToken(User{UID: "uid-fc"}); err == nil {
			t.Fatalf("expected SignToken to fail closed for secret of len %d", len(badSecret))
		}
		if _, err := mgr.VerifyToken("abc.def"); err == nil {
			t.Fatalf("expected VerifyToken to fail closed for secret of len %d", len(badSecret))
		}

		nextCalled := false
		protected := mgr.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			nextCalled = true
			w.WriteHeader(http.StatusOK)
		}))

		// Even with a valid Bearer JWT, protected route MUST fail closed when SESSION_SECRET is misconfigured.
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/items", nil)
		req.Header.Set("Authorization", "Bearer "+validJWT)
		protected.ServeHTTP(rec, req)
		if nextCalled || rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("expected fail-closed 503 without calling next, got code=%d nextCalled=%v", rec.Code, nextCalled)
		}

		// Public health check still responds.
		recHealth := httptest.NewRecorder()
		reqHealth := httptest.NewRequest(http.MethodGet, "/healthz", nil)
		protected.ServeHTTP(recHealth, reqHealth)
		if recHealth.Code != http.StatusOK {
			t.Fatalf("expected 200 on /healthz, got %d", recHealth.Code)
		}
	}

	// Exact 32-byte secret succeeds.
	validSecret := strings.Repeat("s", MinSessionSecretBytes)
	mgr, err := NewSessionManagerStrict("firebase", validSecret, verifier)
	if err != nil || mgr.Err() != nil {
		t.Fatalf("expected 32-byte secret to succeed, got err=%v", err)
	}
	tok, err := mgr.SignToken(User{UID: "uid-32"})
	if err != nil {
		t.Fatalf("SignToken with 32-byte secret: %v", err)
	}
	u, err := mgr.VerifyToken(tok)
	if err != nil || u.UID != "uid-32" {
		t.Fatalf("VerifyToken with 32-byte secret: u=%+v err=%v", u, err)
	}

	// Non-firebase ("none") mode does not require SESSION_SECRET.
	if err := ValidateSessionSecret("none", ""); err != nil {
		t.Fatalf("expected empty secret to be allowed in none mode, got %v", err)
	}
}

func TestFirebaseCertRefreshCoalescing(t *testing.T) {
	const projectID = "shelfbox-coalesce-proj"
	certPEM, validJWT := generateTestCertAndJWT(t, projectID, "kid-sf", "uid-sf", time.Hour)

	var fetchCount atomic.Int32
	gate := make(chan struct{})
	firstStarted := make(chan struct{}, 1)

	certsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := fetchCount.Add(1)
		if n == 1 {
			select {
			case firstStarted <- struct{}{}:
			default:
			}
			<-gate
		}
		w.Header().Set("Cache-Control", "public, max-age=300")
		_ = json.NewEncoder(w).Encode(map[string]string{"kid-sf": certPEM})
	}))
	defer certsSrv.Close()

	verifier := NewFirebaseVerifier(projectID)
	verifier.CertsURL = certsSrv.URL
	verifier.HTTPClient = certsSrv.Client()

	const workers = 20
	var wg sync.WaitGroup
	errs := make(chan error, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			u, err := verifier.Verify(t.Context(), validJWT)
			if err != nil {
				errs <- err
				return
			}
			if u.UID != "uid-sf" {
				errs <- err
			}
		}()
	}

	<-firstStarted
	// Give sibling goroutines time to pile onto the singleflight call before releasing the HTTP response.
	time.Sleep(40 * time.Millisecond)
	close(gate)

	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Verify failed: %v", err)
		}
	}
	if got := fetchCount.Load(); got != 1 {
		t.Fatalf("expected exactly 1 coalesced cert fetch for %d concurrent verifications, got %d", workers, got)
	}
}

func signCustomJWT(t *testing.T, priv *rsa.PrivateKey, hdr map[string]any, claims map[string]any) string {
	t.Helper()
	hdrRaw, _ := json.Marshal(hdr)
	claimsRaw, _ := json.Marshal(claims)
	unsigned := base64.RawURLEncoding.EncodeToString(hdrRaw) + "." + base64.RawURLEncoding.EncodeToString(claimsRaw)
	digest := sha256.Sum256([]byte(unsigned))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatalf("SignPKCS1v15: %v", err)
	}
	return unsigned + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func TestFirebaseAuthHardeningRegressions(t *testing.T) {
	const projectID = "shelfbox-harden-proj"
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "firebase-harden"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	certPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))

	certsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=99999999")
		_ = json.NewEncoder(w).Encode(map[string]string{"kid-h": certPEM})
	}))
	defer certsSrv.Close()

	verifier := NewFirebaseVerifier(projectID)
	verifier.CertsURL = certsSrv.URL
	verifier.HTTPClient = certsSrv.Client()

	now := time.Now().Unix()
	baseClaims := func() map[string]any {
		return map[string]any{
			"iss":       "https://securetoken.google.com/" + projectID,
			"aud":       projectID,
			"sub":       "uid-ok",
			"iat":       now - 10,
			"exp":       now + 3600,
			"auth_time": now - 10,
		}
	}

	validJWT := signCustomJWT(t, priv, map[string]any{"alg": "RS256", "kid": "kid-h"}, baseClaims())
	if _, err := verifier.Verify(t.Context(), validJWT); err != nil {
		t.Fatalf("expected valid JWT to pass, got %v", err)
	}

	// 1. max-age capped to maxCertCacheAge.
	if got := parseMaxAge("public, max-age=999999999999"); got != maxCertCacheAge {
		t.Fatalf("expected capped max-age %v, got %v", maxCertCacheAge, got)
	}

	// 2. Embedded newline malleability rejected.
	parts := strings.Split(validJWT, ".")
	if _, err := verifier.Verify(t.Context(), parts[0]+"."+parts[1][:4]+"\n"+parts[1][4:]+"."+parts[2]); err == nil {
		t.Fatal("expected JWT with embedded newline to fail")
	}

	// 3. Conflicting sub and user_id rejected.
	cConflict := baseClaims()
	cConflict["user_id"] = "uid-other"
	if _, err := verifier.Verify(t.Context(), signCustomJWT(t, priv, map[string]any{"alg": "RS256", "kid": "kid-h"}, cConflict)); err == nil {
		t.Fatal("expected conflicting sub/user_id to fail")
	}

	// 4. Traversal / special char UIDs rejected.
	for _, badUID := range []string{"../admin", "a/b", "uid%2f", "uid\x00x", "..", strings.Repeat("x", 129)} {
		cBad := baseClaims()
		cBad["sub"] = badUID
		if _, err := verifier.Verify(t.Context(), signCustomJWT(t, priv, map[string]any{"alg": "RS256", "kid": "kid-h"}, cBad)); err == nil {
			t.Fatalf("expected bad sub %q to fail", badUID)
		}
	}

	// 5. Negative auth_time rejected.
	cNegAuth := baseClaims()
	cNegAuth["auth_time"] = -5
	if _, err := verifier.Verify(t.Context(), signCustomJWT(t, priv, map[string]any{"alg": "RS256", "kid": "kid-h"}, cNegAuth)); err == nil {
		t.Fatal("expected negative auth_time to fail")
	}

	// 6. Bearer token revocation is enforced via IsSessionRevoked.
	mgr := NewSessionManager("firebase", strings.Repeat("k", MinSessionSecretBytes), verifier)
	mgr.IsSessionRevoked = func(_ context.Context, uid string, iatNano int64) bool {
		return uid == "uid-ok" && iatNano < (now+10)*1_000_000_000
	}
	req := httptest.NewRequest(http.MethodGet, "/api/items", nil)
	req.Header.Set("Authorization", "Bearer "+validJWT)
	if _, _, ok := mgr.UserFromRequestWithSource(req); ok {
		t.Fatal("expected revoked Bearer token to be rejected")
	}

	// 7. Zero-value SessionManager in firebase mode fails closed with 503.
	zeroMgr := &SessionManager{AuthMode: "firebase", Verifier: verifier}
	rec := httptest.NewRecorder()
	zeroMgr.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})).ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 for zero-value firebase SessionManager, got %d", rec.Code)
	}
	if _, err := zeroMgr.VerifyToken("a.b"); err == nil {
		t.Fatal("expected VerifyToken to fail closed with empty secret")
	}

	// 8. Backslash paths cannot bypass auth check.
	for _, tricky := range []string{`/api\items`, `/api/auth/..\items`, `/ws\voice`} {
		if isPublicRoute(tricky) {
			t.Fatalf("expected isPublicRoute(%q) == false", tricky)
		}
	}

	// 9. Session token with embedded newline rejected.
	validSessTok, err := mgr.SignToken(User{UID: "uid-ok"})
	if err != nil {
		t.Fatalf("SignToken: %v", err)
	}
	sparts := strings.Split(validSessTok, ".")
	if _, err := mgr.VerifyToken(sparts[0][:4] + "\n" + sparts[0][4:] + "." + sparts[1]); err == nil {
		t.Fatal("expected session token with embedded newline to fail")
	}
}

package auth

import (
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
	if u.UID != "uid-abc" || u.Email != "reader@example.com" {
		t.Fatalf("unexpected user: %+v", u)
	}

	if _, err := verifier.Verify(t.Context(), expiredJWT); err == nil {
		t.Fatal("expected expired JWT to fail")
	}

	mgr := NewSessionManager("firebase", "super-secret-signing-key-123456", verifier)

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

	// 2. Public route /healthz allowed
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/healthz", nil)
	protected.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for /healthz, got %d", rec.Code)
	}

	// 3. Bearer token -> 200 + tenant UID injected
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/items", nil)
	req.Header.Set("Authorization", "Bearer "+validJWT)
	protected.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || seenUID != "uid-abc" {
		t.Fatalf("expected 200 & uid-abc, got code=%d uid=%q", rec.Code, seenUID)
	}

	// 4. Signed session cookie -> 200 + tenant UID injected
	tok, err := mgr.SignToken(*u)
	if err != nil {
		t.Fatalf("SignToken: %v", err)
	}
	seenUID = ""
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/items", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: tok})
	protected.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || seenUID != "uid-abc" {
		t.Fatalf("expected 200 & uid-abc via cookie, got code=%d uid=%q", rec.Code, seenUID)
	}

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

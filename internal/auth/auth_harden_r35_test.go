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
	"math"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestFirebaseVerifierNilContextAndNilReceiverR35(t *testing.T) {
	var nilVerifier *FirebaseVerifier
	if nilVerifier.now().IsZero() {
		t.Fatalf("expected non-zero time from nil verifier now()")
	}

	const projectID = "shelfbox-r35-proj"
	certPEM, validJWT := generateTestCertAndJWT(t, projectID, "kid-r35", "uid-r35", time.Hour)
	certsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=300")
		_ = json.NewEncoder(w).Encode(map[string]string{"kid-r35": certPEM})
	}))
	defer certsSrv.Close()

	verifier := NewFirebaseVerifier(projectID)
	verifier.CertsURL = certsSrv.URL
	verifier.HTTPClient = certsSrv.Client()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Pass nil context intentionally to exercise nil-ctx guard under -race.
			u, err := verifier.Verify(nil, validJWT) //nolint:staticcheck
			if err != nil {
				t.Errorf("Verify(nil) unexpected error: %v", err)
				return
			}
			if u == nil || u.UID != "uid-r35" {
				t.Errorf("Verify(nil) unexpected user: %+v", u)
			}
		}()
	}
	wg.Wait()

	// Exercise refreshKeysCoalesced(nil, ...) and refreshKeys(nil) directly.
	if err := verifier.refreshKeys(nil); err != nil { //nolint:staticcheck
		t.Fatalf("refreshKeys(nil): %v", err)
	}
	if err := verifier.refreshKeysCoalesced(nil, time.Time{}); err != nil { //nolint:staticcheck
		t.Fatalf("refreshKeysCoalesced(nil): %v", err)
	}
}

func TestSessionManagerBearerIssuedAtSaturationR35(t *testing.T) {
	const projectID = "shelfbox-r35-sat"
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	hugeIat := int64(math.MaxInt64/1_000_000_000) + 10
	hugeTime := time.Unix(hugeIat, 0)
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "firebase-r35"},
		NotBefore:    hugeTime.Add(-time.Hour),
		NotAfter:     hugeTime.Add(2 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	certPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))

	hdrRaw, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": "kid-sat", "typ": "JWT"})
	claimsRaw, _ := json.Marshal(map[string]any{
		"iss":            "https://securetoken.google.com/" + projectID,
		"aud":            projectID,
		"sub":            "uid-sat",
		"email":          "sat@example.com",
		"email_verified": true,
		"iat":            hugeIat,
		"exp":            hugeIat + 3600,
	})
	unsigned := base64.RawURLEncoding.EncodeToString(hdrRaw) + "." + base64.RawURLEncoding.EncodeToString(claimsRaw)
	digest := sha256.Sum256([]byte(unsigned))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatalf("SignPKCS1v15: %v", err)
	}
	tok := unsigned + "." + base64.RawURLEncoding.EncodeToString(sig)

	certsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=300")
		_ = json.NewEncoder(w).Encode(map[string]string{"kid-sat": certPEM})
	}))
	defer certsSrv.Close()

	verifier := NewFirebaseVerifier(projectID)
	verifier.CertsURL = certsSrv.URL
	verifier.HTTPClient = certsSrv.Client()
	verifier.Now = func() time.Time { return time.Unix(hugeIat+1, 0) }

	mgr := NewSessionManager("firebase", "dummy-session-secret-placeholder-0123456789", verifier)
	var gotIatNs int64
	mgr.IsSessionRevoked = func(_ context.Context, _ string, issuedAtNano int64) bool {
		gotIatNs = issuedAtNano
		return false
	}
	req := httptest.NewRequest(http.MethodGet, "/api/items", nil)
	req.Header.Set("Authorization", "Bearer "+tok)

	u, iatNs, fromBearer, ok := mgr.userFromRequestDetailed(req)
	if !ok || !fromBearer || u == nil || u.UID != "uid-sat" {
		t.Fatalf("userFromRequestDetailed failed: u=%+v fromBearer=%v ok=%v", u, fromBearer, ok)
	}
	if iatNs != math.MaxInt64 || gotIatNs != math.MaxInt64 {
		t.Fatalf("iatNs=%d gotIatNs=%d, want %d (saturated)", iatNs, gotIatNs, math.MaxInt64)
	}
}

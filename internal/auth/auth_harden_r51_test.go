package auth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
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
)

const r51Base64URLAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"

type r51PanicThenOKTransport struct {
	calls atomic.Int32
	base  http.RoundTripper
}

func (rt *r51PanicThenOKTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if rt.calls.Add(1) == 1 {
		panic("dummy-transport-panic-r51")
	}
	return rt.base.RoundTrip(req)
}

func TestAuthHardenR51_StrictBase64RejectsMalleatedJWTAndSessionToken(t *testing.T) {
	const projectID = "shelfbox-r51-proj"
	certPEM, validJWT := generateTestCertAndJWT(t, projectID, "kid-r51", "uid-r51", time.Hour)

	certsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=300")
		_ = json.NewEncoder(w).Encode(map[string]string{"kid-r51": certPEM})
	}))
	defer certsSrv.Close()

	verifier := NewFirebaseVerifier(projectID)
	verifier.CertsURL = certsSrv.URL
	verifier.HTTPClient = certsSrv.Client()

	// Canonical token succeeds.
	if u, err := verifier.Verify(context.Background(), validJWT); err != nil || u == nil || u.UID != "uid-r51" {
		t.Fatalf("expected canonical JWT to verify, got u=%+v err=%v", u, err)
	}

	// Flip an unused trailing bit in the RSA-2048 signature (2048 % 6 == 2, so lowest bit is unused).
	parts := strings.Split(validJWT, ".")
	if len(parts) != 3 {
		t.Fatalf("expected 3 JWT parts, got %d", len(parts))
	}
	sig := parts[2]
	lastIdx := strings.IndexByte(r51Base64URLAlphabet, sig[len(sig)-1])
	if lastIdx < 0 {
		t.Fatalf("unexpected base64url char %q", sig[len(sig)-1])
	}
	malleatedSig := sig[:len(sig)-1] + string(r51Base64URLAlphabet[lastIdx^1])
	malleatedJWT := parts[0] + "." + parts[1] + "." + malleatedSig
	if _, err := verifier.Verify(context.Background(), malleatedJWT); err == nil {
		t.Fatal("expected strict base64url decoder to reject malleated JWT signature")
	}

	// Verify session token rejects non-canonical payload encoding even with a valid HMAC signature.
	mgr := NewSessionManager("firebase", "dummy-key-r51-session-secret-0123456789", verifier)
	validTok, err := mgr.SignToken(User{UID: "uid-r51", EmailVerified: true})
	if err != nil {
		t.Fatalf("SignToken: %v", err)
	}
	tokParts := strings.Split(validTok, ".")
	payload := tokParts[0]
	// Only flip when payload length mod 4 != 0 (i.e. has unused trailing bits).
	if len(payload)%4 != 0 {
		pIdx := strings.IndexByte(r51Base64URLAlphabet, payload[len(payload)-1])
		if pIdx >= 0 {
			badPayload := payload[:len(payload)-1] + string(r51Base64URLAlphabet[pIdx^1])
			badTok := badPayload + "." + mgr.signString(badPayload)
			if _, _, err := mgr.VerifyTokenWithIssuedAt(badTok); err == nil {
				t.Fatal("expected strict base64url decoder to reject non-canonical session payload")
			}
		}
	}
}

func TestAuthHardenR51_PreCanceledContextSkipsCertFetch(t *testing.T) {
	const projectID = "shelfbox-r51-cancel"
	certPEM, validJWT := generateTestCertAndJWT(t, projectID, "kid-r51-c", "uid-r51-c", time.Hour)

	var hits atomic.Int32
	certsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Cache-Control", "public, max-age=300")
		_ = json.NewEncoder(w).Encode(map[string]string{"kid-r51-c": certPEM})
	}))
	defer certsSrv.Close()

	verifier := NewFirebaseVerifier(projectID)
	verifier.CertsURL = certsSrv.URL
	verifier.HTTPClient = certsSrv.Client()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := verifier.Verify(ctx, validJWT); err != context.Canceled {
		t.Fatalf("Verify(canceled) err = %v, want context.Canceled", err)
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("expected 0 cert HTTP fetches for pre-canceled context, got %d", got)
	}

	var nilVerifier *FirebaseVerifier
	if err := nilVerifier.refreshKeysCoalesced(ctx, time.Time{}); err == nil {
		t.Fatal("expected error from nil verifier refreshKeysCoalesced")
	}
}

func TestAuthHardenR51_SingleflightPanicRecoveryAndNonCertPEM(t *testing.T) {
	const projectID = "shelfbox-r51-panic"
	certPEM, validJWT := generateTestCertAndJWT(t, projectID, "kid-r51-p", "uid-r51-p", time.Hour)

	// Also serve a non-CERTIFICATE PEM block alongside the real certificate.
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	fakeCertTmpl := x509.Certificate{
		SerialNumber: big.NewInt(99),
		Subject:      pkix.Name{CommonName: "r51-noncert"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	fakeDER, err := x509.CreateCertificate(rand.Reader, &fakeCertTmpl, &fakeCertTmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	nonCertPEM := string(pem.EncodeToMemory(&pem.Block{Type: "TRUSTED CERTIFICATE", Bytes: fakeDER}))

	certsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=300")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"kid-r51-noncert": nonCertPEM,
			"kid-r51-p":       certPEM,
		})
	}))
	defer certsSrv.Close()

	rt := &r51PanicThenOKTransport{base: certsSrv.Client().Transport}
	verifier := NewFirebaseVerifier(projectID)
	verifier.CertsURL = certsSrv.URL
	verifier.HTTPClient = &http.Client{Transport: rt, Timeout: 5 * time.Second}

	// First call triggers transport panic; verifier must recover cleanly and return an error instead of wedging.
	if _, err := verifier.Verify(context.Background(), validJWT); err == nil || !strings.Contains(err.Error(), "panic") {
		t.Fatalf("expected recovered panic error on first Verify, got %v", err)
	}

	// Subsequent concurrent callers must succeed without wedging.
	var wg sync.WaitGroup
	errCh := make(chan error, 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			u, verifyErr := verifier.Verify(context.Background(), validJWT)
			if verifyErr != nil {
				errCh <- verifyErr
				return
			}
			if u == nil || u.UID != "uid-r51-p" {
				errCh <- context.DeadlineExceeded
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatalf("concurrent Verify after panic recovery failed: %v", e)
	}

	// Ensure non-CERTIFICATE PEM block was not cached.
	verifier.mu.RLock()
	_, hasNonCert := verifier.keys["kid-r51-noncert"]
	verifier.mu.RUnlock()
	if hasNonCert {
		t.Fatal("expected non-CERTIFICATE PEM block to be ignored")
	}
}

func TestAuthHardenR51_NilWriterAndNilURLGuards(t *testing.T) {
	mgr := NewSessionManager("firebase", "dummy-key-r51-session-secret-0123456789", nil)
	req := httptest.NewRequest(http.MethodGet, "/api/items", nil)

	if err := mgr.SetSessionCookie(nil, req, User{UID: "uid-r51"}); err == nil {
		t.Fatal("expected error from SetSessionCookie with nil ResponseWriter")
	}
	// ClearSessionCookie must not panic with nil ResponseWriter.
	mgr.ClearSessionCookie(nil, req)

	// Middleware with nil r.URL must fail closed (401) in firebase mode instead of panicking.
	nilURLReq := &http.Request{Method: http.MethodGet, Header: make(http.Header)}
	rec := httptest.NewRecorder()
	handler := mgr.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	handler.ServeHTTP(rec, nilURLReq)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("Middleware with nil URL got status %d, want %d", rec.Code, http.StatusUnauthorized)
	}

	// Misconfigured manager with nil r.URL must fail closed (503) instead of panicking.
	badMgr := NewSessionManager("firebase", "short", nil)
	recBad := httptest.NewRecorder()
	badMgr.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})).ServeHTTP(recBad, nilURLReq)
	if recBad.Code != http.StatusServiceUnavailable {
		t.Fatalf("misconfigured Middleware with nil URL got status %d, want %d", recBad.Code, http.StatusServiceUnavailable)
	}
}

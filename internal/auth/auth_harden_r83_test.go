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
	"sync"
	"testing"
	"time"
)

func testCertForR83(t *testing.T, now time.Time) (*rsa.PrivateKey, string) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "dummy-cert-r83"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("x509.CreateCertificate: %v", err)
	}
	return priv, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func TestIsPublicRouteRejectsControlCharsR83(t *testing.T) {
	badPaths := []string{
		"/api\x00/items",
		"/ws\x00/live",
		"/api\n/items",
		"/healthz\r\n",
		"/livez\t",
		"/readyz\x7f",
		"/api/auth/session\n",
	}
	for _, p := range badPaths {
		if isPublicRoute(p) {
			t.Fatalf("expected isPublicRoute(%q) == false", p)
		}
	}

	// Middleware must fail closed (401) for paths containing control characters.
	mgr := NewSessionManager("firebase", "dummy-session-secret-r83-0123456789", nil)
	handler := mgr.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	for _, p := range badPaths {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.URL.Path = p
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("Middleware(%q) status = %d, want 401", p, rec.Code)
		}
	}
}

func TestFirebaseVerifierRejectsIatBeforeAuthTimeR83(t *testing.T) {
	nowTime := time.Unix(1_700_000_000, 0)
	now := nowTime.Unix()
	const projectID = "dummy-proj-r83"

	priv, certPEM := testCertForR83(t, nowTime)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "max-age=3600")
		_ = json.NewEncoder(w).Encode(map[string]string{"kid-r83": certPEM})
	}))
	defer srv.Close()

	v := NewFirebaseVerifier(projectID)
	v.CertsURL = srv.URL
	v.Now = func() time.Time { return nowTime }

	// Valid token: iat slightly before auth_time within 60s skew window.
	validSkewTok := signCustomJWT(t, priv, map[string]any{"alg": "RS256", "kid": "kid-r83"}, map[string]any{
		"iss":       "https://securetoken.google.com/" + projectID,
		"aud":       projectID,
		"sub":       "uid-r83-ok",
		"iat":       now - 50,
		"auth_time": now + 10,
		"exp":       now + 300,
	})
	if u, err := v.Verify(context.Background(), validSkewTok); err != nil || u == nil || u.UID != "uid-r83-ok" {
		t.Fatalf("expected valid token within skew window, got u=%+v err=%v", u, err)
	}

	// Invalid token: iat precedes auth_time by more than 60s skew window.
	invertedTok := signCustomJWT(t, priv, map[string]any{"alg": "RS256", "kid": "kid-r83"}, map[string]any{
		"iss":       "https://securetoken.google.com/" + projectID,
		"aud":       projectID,
		"sub":       "uid-r83-bad",
		"iat":       now - 100,
		"auth_time": now - 39,
		"exp":       now + 300,
	})
	if _, err := v.Verify(context.Background(), invertedTok); err == nil {
		t.Fatal("expected Verify to reject token with iat < auth_time - clockSkew")
	}

	// Concurrent -race check covering Verify and isPublicRoute.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if isPublicRoute("/api\x00/items") || isPublicRoute("/healthz\r\n") {
					t.Errorf("control-char route unexpectedly public")
				}
				if _, err := v.Verify(context.Background(), validSkewTok); err != nil {
					t.Errorf("valid token failed: %v", err)
				}
				if _, err := v.Verify(context.Background(), invertedTok); err == nil {
					t.Errorf("inverted token unexpectedly accepted")
				}
			}
		}()
	}
	wg.Wait()
}

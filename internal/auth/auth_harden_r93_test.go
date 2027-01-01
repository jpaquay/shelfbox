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

func testCertForR93(t *testing.T, now time.Time) (*rsa.PrivateKey, string) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "dummy-cert-r93"},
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

func TestIsPublicRouteAndControlsRejectC1R93(t *testing.T) {
	badPaths := []string{
		"/api\u009b/items",
		"/ws\u0085/live",
		"/\u0080healthz",
		"/api/auth/session\u009f",
	}
	for _, p := range badPaths {
		if isPublicRoute(p) {
			t.Fatalf("expected isPublicRoute(%q) == false", p)
		}
	}

	// Session secret containing C1 control must fail closed in firebase mode.
	badSecret := "dummy-session-secret-r93-012345\u009b"
	if err := ValidateSessionSecret("firebase", badSecret); err == nil {
		t.Fatal("expected ValidateSessionSecret to reject C1 control character")
	}
	if _, err := NewSessionManagerStrict("firebase", badSecret, nil); err == nil {
		t.Fatal("expected NewSessionManagerStrict to reject C1 control character")
	}

	// Middleware must fail closed (401) for C1 control paths.
	mgr := NewSessionManager("firebase", "dummy-session-secret-r93-0123456789", nil)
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

func TestIsRequestHTTPSRejectsC1AndUnicodePaddingR93(t *testing.T) {
	cases := []struct {
		name  string
		proto string
		want  bool
	}{
		{"valid https", "https", true},
		{"ascii space padded https", " https , http ", true},
		{"leading nbsp rejected", "\u00a0https", false},
		{"trailing em space rejected", "https\u2003", false},
		{"c1 csi control rejected", "\u009bhttps", false},
		{"c1 nel control rejected", "https\u0085", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://example.com/api/items", nil)
			req.Header["X-Forwarded-Proto"] = []string{tc.proto}
			if got := IsRequestHTTPS(req); got != tc.want {
				t.Fatalf("IsRequestHTTPS(%q) = %v, want %v", tc.proto, got, tc.want)
			}
		})
	}
}

func TestAuthR93RejectsC1KidAndConcurrentRace(t *testing.T) {
	nowTime := time.Unix(1_700_000_000, 0)
	now := nowTime.Unix()
	const projectID = "dummy-proj-r93"

	priv, certPEM := testCertForR93(t, nowTime)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "max-age=3600")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"kid-r93":       certPEM,
			"kid\u009b-bad": certPEM,
		})
	}))
	defer srv.Close()

	v := NewFirebaseVerifier(projectID)
	v.CertsURL = srv.URL
	v.Now = func() time.Time { return nowTime }

	badKidTok := signCustomJWT(t, priv, map[string]any{"alg": "RS256", "kid": "kid\u009b-bad"}, map[string]any{
		"iss": "https://securetoken.google.com/" + projectID,
		"aud": projectID,
		"sub": "uid-r93-badkid",
		"iat": now - 10,
		"exp": now + 300,
	})
	if _, err := v.Verify(context.Background(), badKidTok); err == nil {
		t.Fatal("expected Verify to reject kid with C1 control character")
	}

	validTok := signCustomJWT(t, priv, map[string]any{"alg": "RS256", "kid": "kid-r93"}, map[string]any{
		"iss": "https://securetoken.google.com/" + projectID,
		"aud": projectID,
		"sub": "uid-r93-ok",
		"iat": now - 10,
		"exp": now + 300,
	})

	mgr := NewSessionManager("firebase", "dummy-session-secret-r93-0123456789", v)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if isPublicRoute("/api\u009b/items") || isPublicRoute("/ws\u0085/live") {
					t.Errorf("C1 control route unexpectedly public")
				}
				if _, err := v.Verify(context.Background(), badKidTok); err == nil {
					t.Errorf("C1 kid unexpectedly accepted")
				}
				if u, err := v.Verify(context.Background(), validTok); err != nil || u == nil || u.UID != "uid-r93-ok" {
					t.Errorf("valid token failed: u=%+v err=%v", u, err)
				}
				req := httptest.NewRequest(http.MethodGet, "http://example.com/api/items", nil)
				req.Header["X-Forwarded-Proto"] = []string{"https\u00a0"}
				if IsRequestHTTPS(req) {
					t.Errorf("unicode-padded X-Forwarded-Proto unexpectedly accepted")
				}
				reqAuth := httptest.NewRequest(http.MethodGet, "/api/items", nil)
				reqAuth.Header["Authorization"] = []string{"Bearer \u009b" + validTok}
				if _, ok := mgr.UserFromRequest(reqAuth); ok {
					t.Errorf("C1 control Authorization unexpectedly accepted")
				}
			}
		}()
	}
	wg.Wait()
}

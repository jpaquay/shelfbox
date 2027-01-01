package auth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func testCertForR103(t *testing.T, now time.Time) (*rsa.PrivateKey, string) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "dummy-cert-r103"},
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

func TestAuthR103RejectsInvalidUTF8AndUnicodeEdgeSpaces(t *testing.T) {
	baseSecret := "dummy-session-secret-r103-0123456789"
	badSecrets := []string{
		"\u00a0" + baseSecret,
		baseSecret + "\u2003",
		baseSecret + "\xff",
		" \u00a0" + baseSecret + " ",
	}
	for _, s := range badSecrets {
		if err := ValidateSessionSecret("firebase", s); !errors.Is(err, ErrInvalidSessionSecret) {
			t.Fatalf("ValidateSessionSecret(%q) = %v, want ErrInvalidSessionSecret", s, err)
		}
		if _, err := NewSessionManagerStrict("firebase", s, nil); !errors.Is(err, ErrInvalidSessionSecret) {
			t.Fatalf("NewSessionManagerStrict(%q) = %v, want ErrInvalidSessionSecret", s, err)
		}
	}

	if err := ValidateSessionSecret("firebase", " "+baseSecret+" "); err != nil {
		t.Fatalf("expected ASCII space-padded secret accepted, got %v", err)
	}

	if validateUID("uid-r103\xff") {
		t.Fatal("expected validateUID to reject invalid UTF-8")
	}

	mgr := NewSessionManager("firebase", baseSecret, nil)
	if _, err := mgr.SignToken(User{UID: "uid-r103\xff"}); err == nil {
		t.Fatal("expected SignToken to reject invalid UTF-8 UID")
	}
	tok, err := mgr.SignToken(User{UID: "uid-r103-ok", EmailVerified: true})
	if err != nil {
		t.Fatalf("SignToken: %v", err)
	}
	if _, _, err := mgr.VerifyTokenWithIssuedAt(tok + "\xff"); err == nil {
		t.Fatal("expected VerifyTokenWithIssuedAt to reject invalid UTF-8 token")
	}

	if isPublicRoute("/healthz\xff") {
		t.Fatal("expected isPublicRoute to fail closed on invalid UTF-8")
	}
	if isPublicRoute("/assets/app.js\xfe") {
		t.Fatal("expected isPublicRoute to fail closed on invalid UTF-8 asset path")
	}
}

func TestIsRequestHTTPSR103RejectsUnicodeFoldSpoof(t *testing.T) {
	cases := []struct {
		name  string
		proto string
		want  bool
	}{
		{"lowercase https", "https", true},
		{"uppercase HTTPS", "HTTPS", true},
		{"mixed case first hop", "HtTpS, http", true},
		{"unicode long-s spoof", "http\u017f", false},
		{"uppercase unicode long-s spoof", "HTTP\u017f", false},
		{"invalid utf8", "https\xff", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
			req.Header["X-Forwarded-Proto"] = []string{tc.proto}
			if got := IsRequestHTTPS(req); got != tc.want {
				t.Fatalf("IsRequestHTTPS(%q) = %v, want %v", tc.proto, got, tc.want)
			}
		})
	}
}

func TestFirebaseVerifierR103SkipsUnicodePaddedCertKidAndRace(t *testing.T) {
	nowTime := time.Unix(1_700_000_000, 0)
	now := nowTime.Unix()
	const projectID = "dummy-proj-r103"

	priv, certPEM := testCertForR103(t, nowTime)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "max-age=3600")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"kid-r103":        certPEM,
			"\u00a0kid-bad":   certPEM,
			"kid-bad2\u2003":  certPEM,
			" \u00a0kid-bad3": certPEM,
		})
	}))
	defer srv.Close()

	v := NewFirebaseVerifier(projectID)
	v.CertsURL = srv.URL
	v.Now = func() time.Time { return nowTime }

	validTok := signCustomJWT(t, priv, map[string]any{"alg": "RS256", "kid": "kid-r103"}, map[string]any{
		"iss": "https://securetoken.google.com/" + projectID,
		"aud": projectID,
		"sub": "uid-r103-ok",
		"iat": now - 10,
		"exp": now + 300,
	})
	badKidTok := signCustomJWT(t, priv, map[string]any{"alg": "RS256", "kid": "\u00a0kid-bad"}, map[string]any{
		"iss": "https://securetoken.google.com/" + projectID,
		"aud": projectID,
		"sub": "uid-r103-bad",
		"iat": now - 10,
		"exp": now + 300,
	})
	if u, err := v.Verify(context.Background(), validTok); err != nil || u == nil || u.UID != "uid-r103-ok" {
		t.Fatalf("expected valid token accepted, got u=%+v err=%v", u, err)
	}
	if _, err := v.Verify(context.Background(), badKidTok); err == nil {
		t.Fatal("expected unicode-padded cert kid entry to be skipped")
	}

	mgr := NewSessionManager("firebase", "dummy-session-secret-r103-0123456789", v)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				req := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
				req.Header["X-Forwarded-Proto"] = []string{"http\u017f"}
				if IsRequestHTTPS(req) {
					t.Errorf("IsRequestHTTPS unexpectedly accepted long-s spoof")
				}
				if err := ValidateSessionSecret("firebase", "dummy-session-secret-r103-0123456789\xff"); err == nil {
					t.Errorf("ValidateSessionSecret unexpectedly accepted invalid UTF-8")
				}
				if _, err := mgr.Verifier.Verify(context.Background(), badKidTok); err == nil {
					t.Errorf("Verify unexpectedly accepted unicode-padded kid")
				}
				if _, err := mgr.Verifier.Verify(context.Background(), validTok); err != nil {
					t.Errorf("Verify rejected valid token: %v", err)
				}
			}
		}()
	}
	wg.Wait()
}

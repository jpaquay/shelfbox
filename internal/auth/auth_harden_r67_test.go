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

func generateCertPEMR67(t *testing.T, priv *rsa.PrivateKey, cn string) string {
	t.Helper()
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(67),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func TestFirebaseVerifierRejectsInvertedTokenLifetimesR67(t *testing.T) {
	const projectID = "shelfbox-r67-proj"
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	certPEM := generateCertPEMR67(t, priv, "r67-cert")

	certsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=300")
		_ = json.NewEncoder(w).Encode(map[string]string{"kid-r67": certPEM})
	}))
	defer certsSrv.Close()

	now := time.Now().Unix()
	v := NewFirebaseVerifier(projectID)
	v.CertsURL = certsSrv.URL
	v.HTTPClient = certsSrv.Client()
	v.Now = func() time.Time { return time.Unix(now, 0) }

	cases := []struct {
		name   string
		claims map[string]any
	}{
		{
			name: "exp before iat within clock skew window",
			claims: map[string]any{
				"iss": "https://securetoken.google.com/" + projectID,
				"aud": projectID,
				"sub": "uid-r67-ok",
				"iat": now + 50,
				"exp": now - 50,
			},
		},
		{
			name: "exp before auth_time within clock skew window",
			claims: map[string]any{
				"iss":       "https://securetoken.google.com/" + projectID,
				"aud":       projectID,
				"sub":       "uid-r67-ok",
				"iat":       now - 55,
				"auth_time": now + 40,
				"exp":       now - 30,
			},
		},
	}

	validTok := signCustomJWT(t, priv, map[string]any{"alg": "RS256", "kid": "kid-r67"}, map[string]any{
		"iss":       "https://securetoken.google.com/" + projectID,
		"aud":       projectID,
		"sub":       "uid-r67-ok",
		"iat":       now - 10,
		"auth_time": now - 20,
		"exp":       now + 300,
	})
	if u, err := v.Verify(context.Background(), validTok); err != nil || u == nil || u.UID != "uid-r67-ok" {
		t.Fatalf("expected valid JWT accepted, got u=%+v err=%v", u, err)
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tok := signCustomJWT(t, priv, map[string]any{"alg": "RS256", "kid": "kid-r67"}, tc.claims)
			if _, err := v.Verify(context.Background(), tok); err == nil {
				t.Fatalf("expected Verify to reject %s", tc.name)
			}
		})
	}
}

func TestSessionSecretEdgeControlCharsRejectedR67(t *testing.T) {
	base := "dummy-session-secret-r67-0123456789"
	for _, secret := range []string{
		base + "\n",
		base + "\r\n",
		"\t" + base,
		base + "\x0b",
	} {
		if err := ValidateSessionSecret("firebase", secret); !errors.Is(err, ErrInvalidSessionSecret) {
			t.Fatalf("ValidateSessionSecret(%q) = %v, want ErrInvalidSessionSecret", secret, err)
		}
		if _, err := NewSessionManagerStrict("firebase", secret, nil); !errors.Is(err, ErrInvalidSessionSecret) {
			t.Fatalf("NewSessionManagerStrict(%q) = %v, want ErrInvalidSessionSecret", secret, err)
		}
		mgr := NewSessionManager("firebase", secret, nil)
		if !errors.Is(mgr.Err(), ErrInvalidSessionSecret) {
			t.Fatalf("NewSessionManager(%q).Err() = %v, want ErrInvalidSessionSecret", secret, mgr.Err())
		}
	}

	// Plain ASCII space padding without control chars remains allowed.
	if err := ValidateSessionSecret("firebase", "  "+base+"  "); err != nil {
		t.Fatalf("expected space-padded secret accepted, got %v", err)
	}
}

func TestIsPublicRouteCaseInsensitiveProtectedPrefixesR67(t *testing.T) {
	protected := []string{
		"/API/items",
		"/Api/books",
		"/API",
		"/API/AUTH/login",
		"/WS/live",
		"/Ws",
		"/api/auth/../items",
	}
	for _, p := range protected {
		if isPublicRoute(p) {
			t.Fatalf("expected isPublicRoute(%q) == false", p)
		}
	}

	public := []string{"/healthz", "/livez", "/readyz", "/api/auth/config", "/index.html"}
	for _, p := range public {
		if !isPublicRoute(p) {
			t.Fatalf("expected isPublicRoute(%q) == true", p)
		}
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				if isPublicRoute("/API/items") || isPublicRoute("/WS/live") {
					t.Errorf("protected mixed-case route unexpectedly public")
				}
				if !isPublicRoute("/api/auth/session") {
					t.Errorf("public auth route unexpectedly protected")
				}
			}
		}()
	}
	wg.Wait()
}

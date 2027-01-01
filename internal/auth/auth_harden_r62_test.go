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
	"testing"
	"time"
)

func generateCertPEMR62(t *testing.T, priv *rsa.PrivateKey, cn string) string {
	t.Helper()
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(62),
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

func TestFirebaseVerifierRejectsRawKidAndSubControlCharsR62(t *testing.T) {
	const projectID = "shelfbox-r62-proj"
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	certPEM := generateCertPEMR62(t, priv, "r62-cert")

	certsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=300")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"kid-r62":       certPEM,
			"kid-r62-bad\n": certPEM,
			" " + strings.Repeat(" ", maxJWTKidLen) + "kid-r62-pad": certPEM,
		})
	}))
	defer certsSrv.Close()

	now := time.Now().Unix()
	v := NewFirebaseVerifier(projectID)
	v.CertsURL = certsSrv.URL
	v.HTTPClient = certsSrv.Client()
	v.Now = func() time.Time { return time.Unix(now, 0) }

	baseClaims := func() map[string]any {
		return map[string]any{
			"iss": "https://securetoken.google.com/" + projectID,
			"aud": projectID,
			"sub": "uid-r62-ok",
			"iat": now - 10,
			"exp": now + 300,
		}
	}

	// Valid baseline token triggers cert refresh and succeeds.
	validTok := signCustomJWT(t, priv, map[string]any{"alg": "RS256", "kid": "kid-r62"}, baseClaims())
	if u, err := v.Verify(context.Background(), validTok); err != nil || u == nil || u.UID != "uid-r62-ok" {
		t.Fatalf("expected baseline JWT valid, got u=%+v err=%v", u, err)
	}

	// Ensure refreshKeys skipped trailing-newline kid and oversized whitespace-padded kid.
	v.mu.RLock()
	if len(v.keys) != 1 || v.keys["kid-r62"] == nil {
		v.mu.RUnlock()
		t.Fatalf("expected only kid-r62 cached, got %d keys", len(v.keys))
	}
	v.mu.RUnlock()

	cases := []struct {
		name   string
		hdr    map[string]any
		claims map[string]any
	}{
		{
			name:   "header kid trailing newline",
			hdr:    map[string]any{"alg": "RS256", "kid": "kid-r62\n"},
			claims: baseClaims(),
		},
		{
			name:   "header kid leading tab",
			hdr:    map[string]any{"alg": "RS256", "kid": "\tkid-r62"},
			claims: baseClaims(),
		},
		{
			name:   "header kid oversized whitespace padding",
			hdr:    map[string]any{"alg": "RS256", "kid": strings.Repeat(" ", maxJWTKidLen) + "kid-r62"},
			claims: baseClaims(),
		},
		{
			name: "sub trailing crlf",
			hdr:  map[string]any{"alg": "RS256", "kid": "kid-r62"},
			claims: map[string]any{
				"iss": "https://securetoken.google.com/" + projectID,
				"aud": projectID,
				"sub": "uid-r62-ok\r\n",
				"iat": now - 10,
				"exp": now + 300,
			},
		},
		{
			name: "user_id leading tab",
			hdr:  map[string]any{"alg": "RS256", "kid": "kid-r62"},
			claims: map[string]any{
				"iss":     "https://securetoken.google.com/" + projectID,
				"aud":     projectID,
				"user_id": "\tuid-r62-ok",
				"iat":     now - 10,
				"exp":     now + 300,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tok := signCustomJWT(t, priv, tc.hdr, tc.claims)
			if _, err := v.Verify(context.Background(), tok); err == nil {
				t.Fatalf("expected Verify to reject %s", tc.name)
			}
		})
	}

	// Concurrent verification of valid vs invalid tokens must be race-free.
	badTok := signCustomJWT(t, priv, map[string]any{"alg": "RS256", "kid": "kid-r62\n"}, baseClaims())
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if _, err := v.Verify(context.Background(), validTok); err != nil {
					t.Errorf("valid Verify failed: %v", err)
				}
				if _, err := v.Verify(context.Background(), badTok); err == nil {
					t.Errorf("bad kid Verify unexpectedly succeeded")
				}
			}
		}()
	}
	wg.Wait()
}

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

func testCertForR98(t *testing.T, now time.Time) (*rsa.PrivateKey, string) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "dummy-cert-r98"},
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

func TestVerifyTokenRejectsControlAndUnicodeWhitespaceR98(t *testing.T) {
	mgr := NewSessionManager("firebase", "dummy-session-secret-r98-0123456789", nil)
	tok, err := mgr.SignToken(User{UID: "uid-r98-session", EmailVerified: true})
	if err != nil {
		t.Fatalf("SignToken: %v", err)
	}

	if u, _, err := mgr.VerifyTokenWithIssuedAt(" " + tok + " "); err != nil || u == nil || u.UID != "uid-r98-session" {
		t.Fatalf("expected ASCII space-padded token accepted, got u=%+v err=%v", u, err)
	}

	badTokens := []struct {
		name string
		tok  string
	}{
		{"leading newline", "\n" + tok},
		{"trailing crlf", tok + "\r\n"},
		{"leading tab", "\t" + tok},
		{"leading c1 nel", "\u0085" + tok},
		{"trailing c1 csi", tok + "\u009b"},
		{"leading nbsp", "\u00a0" + tok},
		{"trailing em space", tok + "\u2003"},
		{"embedded nul", tok[:5] + "\x00" + tok[5:]},
	}
	for _, tc := range badTokens {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := mgr.VerifyTokenWithIssuedAt(tc.tok); err == nil {
				t.Fatalf("expected VerifyTokenWithIssuedAt to reject %s", tc.name)
			}
		})
	}
}

func TestFirebaseVerifierRejectsUnicodePaddedKidAndRaceR98(t *testing.T) {
	nowTime := time.Unix(1_700_000_000, 0)
	now := nowTime.Unix()
	const projectID = "dummy-proj-r98"

	priv, certPEM := testCertForR98(t, nowTime)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "max-age=3600")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"kid-r98": certPEM,
		})
	}))
	defer srv.Close()

	v := NewFirebaseVerifier(projectID)
	v.CertsURL = srv.URL
	v.Now = func() time.Time { return nowTime }

	validTok := signCustomJWT(t, priv, map[string]any{"alg": "RS256", "kid": "kid-r98"}, map[string]any{
		"iss": "https://securetoken.google.com/" + projectID,
		"aud": projectID,
		"sub": "uid-r98-ok",
		"iat": now - 10,
		"exp": now + 300,
	})
	nbspKidTok := signCustomJWT(t, priv, map[string]any{"alg": "RS256", "kid": "\u00a0kid-r98"}, map[string]any{
		"iss": "https://securetoken.google.com/" + projectID,
		"aud": projectID,
		"sub": "uid-r98-nbsp",
		"iat": now - 10,
		"exp": now + 300,
	})
	emSpaceKidTok := signCustomJWT(t, priv, map[string]any{"alg": "RS256", "kid": "kid-r98\u2003"}, map[string]any{
		"iss": "https://securetoken.google.com/" + projectID,
		"aud": projectID,
		"sub": "uid-r98-em",
		"iat": now - 10,
		"exp": now + 300,
	})

	if u, err := v.Verify(context.Background(), validTok); err != nil || u == nil || u.UID != "uid-r98-ok" {
		t.Fatalf("expected valid token accepted, got u=%+v err=%v", u, err)
	}
	if _, err := v.Verify(context.Background(), nbspKidTok); err == nil {
		t.Fatal("expected NBSP-padded kid rejected")
	}
	if _, err := v.Verify(context.Background(), emSpaceKidTok); err == nil {
		t.Fatal("expected em-space-padded kid rejected")
	}

	mgr := NewSessionManager("firebase", "dummy-session-secret-r98-0123456789", v)
	sessTok, err := mgr.SignToken(User{UID: "uid-r98-race", EmailVerified: true})
	if err != nil {
		t.Fatalf("SignToken: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if _, _, err := mgr.VerifyTokenWithIssuedAt("\u0085" + sessTok); err == nil {
					t.Errorf("C1 NEL-padded session token unexpectedly accepted")
				}
				if _, _, err := mgr.VerifyTokenWithIssuedAt(sessTok + "\u00a0"); err == nil {
					t.Errorf("NBSP-padded session token unexpectedly accepted")
				}
				if _, _, err := mgr.VerifyTokenWithIssuedAt(sessTok); err != nil {
					t.Errorf("valid session token rejected: %v", err)
				}
				if _, err := v.Verify(context.Background(), nbspKidTok); err == nil {
					t.Errorf("NBSP-padded kid unexpectedly accepted")
				}
				if _, err := v.Verify(context.Background(), validTok); err != nil {
					t.Errorf("valid JWT rejected: %v", err)
				}
			}
		}()
	}
	wg.Wait()
}

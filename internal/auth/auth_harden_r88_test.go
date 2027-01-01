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

func testCertForR88(t *testing.T, now time.Time) (*rsa.PrivateKey, string) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "dummy-cert-r88"},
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

func TestValidateUIDRejectsC1ControlsR88(t *testing.T) {
	mgr := NewSessionManager("firebase", "dummy-session-secret-r88-0123456789", nil)
	badUIDs := []string{
		"uid\u0080r88",
		"uid\u009br88",
		"uid\u009fr88",
		"\u009buid-r88",
	}
	for _, uid := range badUIDs {
		if validateUID(uid) {
			t.Fatalf("expected validateUID(%q) == false", uid)
		}
		if _, err := mgr.SignToken(User{UID: uid, EmailVerified: true}); err == nil {
			t.Fatalf("expected SignToken(%q) to fail", uid)
		}
	}
}

func TestFirebaseVerifierRejectsZeroExpAndUnicodePaddedSubR88(t *testing.T) {
	epochTime := time.Unix(0, 0)
	nowTime := time.Unix(1_700_000_000, 0)
	now := nowTime.Unix()
	const projectID = "dummy-proj-r88"

	priv, certPEM := testCertForR88(t, nowTime)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "max-age=3600")
		_ = json.NewEncoder(w).Encode(map[string]string{"kid-r88": certPEM})
	}))
	defer srv.Close()

	// Zero exp must fail even if verifier clock is at Unix epoch 0.
	vEpoch := NewFirebaseVerifier(projectID)
	vEpoch.CertsURL = srv.URL
	vEpoch.Now = func() time.Time { return epochTime }
	// Refresh using valid cert time first so cached key exists.
	vEpoch.Now = func() time.Time { return nowTime }
	if err := vEpoch.refreshKeys(context.Background()); err != nil {
		t.Fatalf("refreshKeys: %v", err)
	}
	vEpoch.Now = func() time.Time { return epochTime }

	zeroExpTok := signCustomJWT(t, priv, map[string]any{"alg": "RS256", "kid": "kid-r88"}, map[string]any{
		"iss": "https://securetoken.google.com/" + projectID,
		"aud": projectID,
		"sub": "uid-r88-zeroexp",
		"iat": 0,
		"exp": 0,
	})
	if _, err := vEpoch.Verify(context.Background(), zeroExpTok); err == nil {
		t.Fatal("expected Verify to reject zero exp even at Unix epoch 0")
	}

	// Leading/trailing Unicode whitespace on sub/user_id must be rejected instead of trimmed.
	v := NewFirebaseVerifier(projectID)
	v.CertsURL = srv.URL
	v.Now = func() time.Time { return nowTime }

	for _, tc := range []struct {
		name   string
		claims map[string]any
	}{
		{
			name: "leading nbsp in sub",
			claims: map[string]any{
				"iss": "https://securetoken.google.com/" + projectID,
				"aud": projectID,
				"sub": "\u00a0uid-r88",
				"iat": now - 10,
				"exp": now + 300,
			},
		},
		{
			name: "trailing em space in user_id",
			claims: map[string]any{
				"iss":     "https://securetoken.google.com/" + projectID,
				"aud":     projectID,
				"user_id": "uid-r88\u2003",
				"iat":     now - 10,
				"exp":     now + 300,
			},
		},
		{
			name: "C1 control in sub",
			claims: map[string]any{
				"iss": "https://securetoken.google.com/" + projectID,
				"aud": projectID,
				"sub": "uid\u009br88",
				"iat": now - 10,
				"exp": now + 300,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tok := signCustomJWT(t, priv, map[string]any{"alg": "RS256", "kid": "kid-r88"}, tc.claims)
			if _, err := v.Verify(context.Background(), tok); err == nil {
				t.Fatalf("expected Verify to reject %s", tc.name)
			}
		})
	}

	validTok := signCustomJWT(t, priv, map[string]any{"alg": "RS256", "kid": "kid-r88"}, map[string]any{
		"iss": "https://securetoken.google.com/" + projectID,
		"aud": projectID,
		"sub": "uid-r88-ok",
		"iat": now - 10,
		"exp": now + 300,
	})
	mgr := NewSessionManager("firebase", "dummy-session-secret-r88-0123456789", v)
	for _, hdr := range []string{
		"\u00a0Bearer " + validTok,
		"Bearer \u00a0" + validTok,
		"Bearer " + validTok + "\u2003",
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/items", nil)
		req.Header["Authorization"] = []string{hdr}
		if u, ok := mgr.UserFromRequest(req); ok || u != nil {
			t.Fatalf("expected Unicode-padded Authorization %q to fail closed, got u=%+v ok=%v", hdr, u, ok)
		}
	}

	// Concurrent -race check across Verify, validateUID, and Authorization handling.
	badSubTok := signCustomJWT(t, priv, map[string]any{"alg": "RS256", "kid": "kid-r88"}, map[string]any{
		"iss": "https://securetoken.google.com/" + projectID,
		"aud": projectID,
		"sub": "\u00a0uid-r88",
		"iat": now - 10,
		"exp": now + 300,
	})
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if validateUID("uid\u009br88") {
					t.Errorf("C1 control uid unexpectedly accepted")
				}
				if _, err := v.Verify(context.Background(), badSubTok); err == nil {
					t.Errorf("nbsp-padded sub unexpectedly accepted")
				}
				if u, err := v.Verify(context.Background(), validTok); err != nil || u == nil || u.UID != "uid-r88-ok" {
					t.Errorf("valid token failed: u=%+v err=%v", u, err)
				}
				req := httptest.NewRequest(http.MethodGet, "/api/items", nil)
				req.Header["Authorization"] = []string{"\u00a0Bearer " + validTok}
				if _, ok := mgr.UserFromRequest(req); ok {
					t.Errorf("nbsp-padded Authorization unexpectedly accepted")
				}
			}
		}()
	}
	wg.Wait()
}

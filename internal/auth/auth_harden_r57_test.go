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
	"sync/atomic"
	"testing"
	"time"
)

func generateCertPEMForKeyR57(t *testing.T, priv *rsa.PrivateKey, cn string) string {
	t.Helper()
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(57),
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

func TestFirebaseVerifierRejectsConflictingClaimsAndFutureAuthTimeR57(t *testing.T) {
	const projectID = "shelfbox-r57-proj"
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	certPEM := generateCertPEMForKeyR57(t, priv, "r57-claims")

	certsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=300")
		_ = json.NewEncoder(w).Encode(map[string]string{"kid-r57": certPEM})
	}))
	defer certsSrv.Close()

	now := time.Now().Unix()
	cases := []struct {
		name   string
		claims map[string]any
	}{
		{
			name: "conflicting sub and user_id",
			claims: map[string]any{
				"iss":     "https://securetoken.google.com/" + projectID,
				"aud":     projectID,
				"sub":     "uid-r57-a",
				"user_id": "uid-r57-b",
				"iat":     now - 10,
				"exp":     now + 300,
			},
		},
		{
			name: "auth_time exceeds clock skew",
			claims: map[string]any{
				"iss":       "https://securetoken.google.com/" + projectID,
				"aud":       projectID,
				"sub":       "uid-r57-a",
				"iat":       now - 10,
				"auth_time": now + 61,
				"exp":       now + 300,
			},
		},
		{
			name: "negative auth_time rejected",
			claims: map[string]any{
				"iss":       "https://securetoken.google.com/" + projectID,
				"aud":       projectID,
				"sub":       "uid-r57-a",
				"iat":       now - 10,
				"auth_time": -1,
				"exp":       now + 300,
			},
		},
	}

	verifier := NewFirebaseVerifier(projectID)
	verifier.CertsURL = certsSrv.URL
	verifier.HTTPClient = certsSrv.Client()
	verifier.Now = func() time.Time { return time.Unix(now, 0) }

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tok := signCustomJWT(t, priv, map[string]any{"alg": "RS256", "kid": "kid-r57"}, tc.claims)
			if _, err := verifier.Verify(context.Background(), tok); err == nil {
				t.Fatalf("expected Verify to reject %s", tc.name)
			}
		})
	}
}

func TestFirebaseVerifierBackwardClockJumpAllowsKeyRefreshR57(t *testing.T) {
	const projectID = "shelfbox-r57-clock"
	privA, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey A: %v", err)
	}
	privB, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey B: %v", err)
	}
	certA := generateCertPEMForKeyR57(t, privA, "r57-kid-a")
	certB := generateCertPEMForKeyR57(t, privB, "r57-kid-b")

	var serveBoth atomic.Bool
	var fetches atomic.Int32
	certsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fetches.Add(1)
		w.Header().Set("Cache-Control", "public, max-age=3600")
		m := map[string]string{"kid-a": certA}
		if serveBoth.Load() {
			m["kid-b"] = certB
		}
		_ = json.NewEncoder(w).Encode(m)
	}))
	defer certsSrv.Close()

	baseNow := time.Now().Truncate(time.Second)
	var nowNano atomic.Int64
	nowNano.Store(baseNow.UnixNano())

	verifier := NewFirebaseVerifier(projectID)
	verifier.CertsURL = certsSrv.URL
	verifier.HTTPClient = certsSrv.Client()
	verifier.Now = func() time.Time { return time.Unix(0, nowNano.Load()) }

	tokA := signCustomJWT(t, privA, map[string]any{"alg": "RS256", "kid": "kid-a"}, map[string]any{
		"iss": "https://securetoken.google.com/" + projectID,
		"aud": projectID,
		"sub": "uid-r57-a",
		"iat": baseNow.Unix() - 10,
		"exp": baseNow.Unix() + 3600,
	})
	if _, err := verifier.Verify(context.Background(), tokA); err != nil {
		t.Fatalf("initial Verify(kid-a) failed: %v", err)
	}

	// Simulate a backward clock jump of 5 minutes while a new signing key appears.
	serveBoth.Store(true)
	jumped := baseNow.Add(-5 * time.Minute)
	nowNano.Store(jumped.UnixNano())

	tokB := signCustomJWT(t, privB, map[string]any{"alg": "RS256", "kid": "kid-b"}, map[string]any{
		"iss": "https://securetoken.google.com/" + projectID,
		"aud": projectID,
		"sub": "uid-r57-b",
		"iat": jumped.Unix() - 10,
		"exp": jumped.Unix() + 3600,
	})
	u, err := verifier.Verify(context.Background(), tokB)
	if err != nil || u == nil || u.UID != "uid-r57-b" {
		t.Fatalf("expected backward clock jump to trigger refresh for kid-b, got u=%+v err=%v", u, err)
	}
	if fetches.Load() < 2 {
		t.Fatalf("expected at least 2 cert fetches, got %d", fetches.Load())
	}
}

func TestSessionSecretControlCharsAndSignTokenValidationR57(t *testing.T) {
	badSecret := "dummy-session\r\nsecret-r57-01234567890"
	if err := ValidateSessionSecret("firebase", badSecret); !errors.Is(err, ErrInvalidSessionSecret) {
		t.Fatalf("ValidateSessionSecret got %v, want ErrInvalidSessionSecret", err)
	}
	if err := ValidateSessionSecret("firebase", "dummy-session\x00secret-r57-01234567890"); !errors.Is(err, ErrInvalidSessionSecret) {
		t.Fatalf("ValidateSessionSecret with NUL expected ErrInvalidSessionSecret")
	}
	badMgr := NewSessionManager("firebase", badSecret, nil)
	if !errors.Is(badMgr.Err(), ErrInvalidSessionSecret) {
		t.Fatalf("NewSessionManager.Err() = %v, want ErrInvalidSessionSecret", badMgr.Err())
	}

	mgr := NewSessionManager("firebase", "dummy-session-secret-r57-0123456789", nil)
	for _, invalidUID := range []string{"", ".", "..", "../escape", "uid/slash", "uid space", "uid\nctrl"} {
		if _, err := mgr.SignToken(User{UID: invalidUID}); err == nil {
			t.Fatalf("expected SignToken to reject invalid UID %q", invalidUID)
		}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/auth/session", nil)
		if err := mgr.SetSessionCookie(rec, req, User{UID: invalidUID}); err == nil {
			t.Fatalf("expected SetSessionCookie to reject invalid UID %q", invalidUID)
		}
		if len(rec.Result().Cookies()) != 0 {
			t.Fatalf("expected no session cookie written for invalid UID %q", invalidUID)
		}
	}

	// Sub-second positive TTL must still produce an immediately valid token and MaxAge >= 1 cookie.
	mgr.TTL = 500 * time.Millisecond
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/auth/session", nil)
	if err := mgr.SetSessionCookie(rec, req, User{UID: "uid-r57-subsec"}); err != nil {
		t.Fatalf("SetSessionCookie(500ms): %v", err)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || cookies[0].MaxAge < 1 {
		t.Fatalf("expected 1 cookie with MaxAge >= 1, got %+v", cookies)
	}
	u, err := mgr.VerifyToken(cookies[0].Value)
	if err != nil || u == nil || u.UID != "uid-r57-subsec" {
		t.Fatalf("expected sub-second TTL token to verify immediately, got u=%+v err=%v", u, err)
	}

	// Concurrent sign/verify with valid secret must be race-free.
	mgr.TTL = DefaultSessionTTL
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				tok, err := mgr.SignToken(User{UID: "uid-r57-race", EmailVerified: true})
				if err != nil {
					t.Errorf("SignToken: %v", err)
					return
				}
				if u, err := mgr.VerifyToken(tok); err != nil || u == nil || u.UID != "uid-r57-race" {
					t.Errorf("VerifyToken: u=%+v err=%v", u, err)
					return
				}
			}
		}()
	}
	wg.Wait()
}

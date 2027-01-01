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

func testSelfSignedCertPEMR78(t *testing.T, now time.Time) (*rsa.PrivateKey, string) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "dummy-cert-r78"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("x509.CreateCertificate: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	return priv, string(pemBytes)
}

func TestValidateUIDRejectsUnicodeWhitespaceR78(t *testing.T) {
	mgr := NewSessionManager("firebase", "dummy-session-secret-r78-0123456789", nil)
	badUIDs := []string{
		"uid\u00a0r78",
		"uid\u2003r78",
		"uid\u3000r78",
		"uid\u0085r78",
		"\u00a0uid-r78",
		"uid-r78\u00a0",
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

func TestRefreshKeysPrefersExactKidOverPaddedDuplicateR78(t *testing.T) {
	now := time.Now()
	exactKey, exactPEM := testSelfSignedCertPEMR78(t, now)
	_, paddedPEM := testSelfSignedCertPEMR78(t, now)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "max-age=3600")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"kid-r78":   exactPEM,
			" kid-r78 ": paddedPEM,
		})
	}))
	defer srv.Close()

	// Run multiple refreshes so randomized Go map iteration order exercises both orders.
	for i := 0; i < 20; i++ {
		v := NewFirebaseVerifier("dummy-proj-r78")
		v.CertsURL = srv.URL
		v.Now = func() time.Time { return now }
		if err := v.refreshKeys(context.Background()); err != nil {
			t.Fatalf("refreshKeys iter %d: %v", i, err)
		}
		got, err := v.getPublicKey(context.Background(), "kid-r78")
		if err != nil {
			t.Fatalf("getPublicKey iter %d: %v", i, err)
		}
		if got.N.Cmp(exactKey.N) != 0 {
			t.Fatalf("iter %d: padded kid overwrote exact kid public key", i)
		}
	}
}

func TestUserFromRequestRejectsConflictingCookiesAndControlCharAuthR78(t *testing.T) {
	now := time.Now()
	certPEM, validJWT := generateTestCertAndJWT(t, "dummy-proj-r78", "kid-r78", "uid-r78-bearer", time.Hour)
	certSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "max-age=3600")
		_ = json.NewEncoder(w).Encode(map[string]string{"kid-r78": certPEM})
	}))
	defer certSrv.Close()

	verifier := NewFirebaseVerifier("dummy-proj-r78")
	verifier.CertsURL = certSrv.URL
	verifier.Now = func() time.Time { return now }

	mgr := NewSessionManager("firebase", "dummy-session-secret-r78-0123456789", verifier)
	tokA, err := mgr.SignToken(User{UID: "uid-r78-a", EmailVerified: true})
	if err != nil {
		t.Fatalf("SignToken A: %v", err)
	}
	tokB, err := mgr.SignToken(User{UID: "uid-r78-b", EmailVerified: true})
	if err != nil {
		t.Fatalf("SignToken B: %v", err)
	}

	// Conflicting duplicate session cookies must fail closed.
	dupCookieReq := httptest.NewRequest(http.MethodGet, "/api/items", nil)
	dupCookieReq.AddCookie(&http.Cookie{Name: SessionCookieName, Value: tokA})
	dupCookieReq.AddCookie(&http.Cookie{Name: SessionCookieName, Value: tokB})
	if u, ok := mgr.UserFromRequest(dupCookieReq); ok || u != nil {
		t.Fatalf("expected conflicting session cookies to fail closed, got user=%+v ok=%v", u, ok)
	}

	// Conflicting duplicate session cookies still allow a valid Bearer fallback.
	fallbackReq := httptest.NewRequest(http.MethodGet, "/api/items", nil)
	fallbackReq.AddCookie(&http.Cookie{Name: SessionCookieName, Value: tokA})
	fallbackReq.AddCookie(&http.Cookie{Name: SessionCookieName, Value: tokB})
	fallbackReq.Header.Set("Authorization", "Bearer "+validJWT)
	if u, fromBearer, ok := mgr.UserFromRequestWithSource(fallbackReq); !ok || !fromBearer || u == nil || u.UID != "uid-r78-bearer" {
		t.Fatalf("expected bearer fallback after conflicting cookies, got u=%+v fromBearer=%v ok=%v", u, fromBearer, ok)
	}

	// Identical duplicate session cookies still succeed.
	sameCookieReq := httptest.NewRequest(http.MethodGet, "/api/items", nil)
	sameCookieReq.AddCookie(&http.Cookie{Name: SessionCookieName, Value: tokA})
	sameCookieReq.AddCookie(&http.Cookie{Name: SessionCookieName, Value: tokA})
	if u, ok := mgr.UserFromRequest(sameCookieReq); !ok || u == nil || u.UID != "uid-r78-a" {
		t.Fatalf("expected identical duplicate session cookies to succeed, got u=%+v ok=%v", u, ok)
	}

	// Authorization header containing CR/LF or tab control chars must fail closed.
	for _, hdr := range []string{
		"Bearer " + validJWT + "\r\n",
		"\tBearer " + validJWT,
		"Bearer\x00 " + validJWT,
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/items", nil)
		req.Header["Authorization"] = []string{hdr}
		if u, ok := mgr.UserFromRequest(req); ok || u != nil {
			t.Fatalf("expected control-char Authorization header %q to fail closed, got u=%+v ok=%v", hdr, u, ok)
		}
	}

	// Concurrent -race check across cookie conflict and control-char Authorization rejection.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				r1 := httptest.NewRequest(http.MethodGet, "/api/items", nil)
				r1.AddCookie(&http.Cookie{Name: SessionCookieName, Value: tokA})
				r1.AddCookie(&http.Cookie{Name: SessionCookieName, Value: tokB})
				if _, ok := mgr.UserFromRequest(r1); ok {
					t.Errorf("conflicting cookies unexpectedly accepted")
				}
				r2 := httptest.NewRequest(http.MethodGet, "/api/items", nil)
				r2.Header["Authorization"] = []string{"Bearer " + validJWT + "\n"}
				if _, ok := mgr.UserFromRequest(r2); ok {
					t.Errorf("newline Authorization unexpectedly accepted")
				}
			}
		}()
	}
	wg.Wait()
}

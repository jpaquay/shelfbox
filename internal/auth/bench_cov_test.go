package auth

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func BenchmarkSessionSignToken(b *testing.B) {
	mgr := NewSessionManager("none", strings.Repeat("s", 32), nil)
	user := User{UID: "user-bench", Email: "bench@example.com", EmailVerified: true}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, err := mgr.SignToken(user)
		if err != nil {
			b.Fatalf("SignToken: %v", err)
		}
	}
}

func BenchmarkSessionVerifyToken(b *testing.B) {
	mgr := NewSessionManager("none", strings.Repeat("s", 32), nil)
	user := User{UID: "user-bench", Email: "bench@example.com", EmailVerified: true}
	tok, err := mgr.SignToken(user)
	if err != nil {
		b.Fatalf("SignToken: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, err := mgr.VerifyToken(tok)
		if err != nil {
			b.Fatalf("VerifyToken: %v", err)
		}
	}
}

func BenchmarkFirebaseVerifierVerify(b *testing.B) {
	const proj = "bench-proj"
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		b.Fatalf("rsa.GenerateKey: %v", err)
	}
	now := time.Now()
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "bench"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(time.Hour),
	}
	_, _ = x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)

	v := NewFirebaseVerifier(proj)
	v.keys = map[string]*rsa.PublicKey{"kid-bench": &priv.PublicKey}
	v.fetchedAt = now
	v.expiresAt = now.Add(time.Hour)

	hdrRaw, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": "kid-bench"})
	claimsRaw, _ := json.Marshal(map[string]any{
		"iss":       "https://securetoken.google.com/" + proj,
		"aud":       proj,
		"sub":       "uid-bench",
		"iat":       now.Unix() - 10,
		"exp":       now.Unix() + 3600,
		"auth_time": now.Unix() - 10,
	})
	unsigned := base64.RawURLEncoding.EncodeToString(hdrRaw) + "." + base64.RawURLEncoding.EncodeToString(claimsRaw)
	digest := sha256.Sum256([]byte(unsigned))
	sig, _ := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, digest[:])
	jwtStr := unsigned + "." + base64.RawURLEncoding.EncodeToString(sig)

	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, err := v.Verify(ctx, jwtStr)
		if err != nil {
			b.Fatalf("Verify: %v", err)
		}
	}
}

func TestAuthErrorPathAndRaceCoverage(t *testing.T) {
	mgr := NewSessionManager("firebase", strings.Repeat("s", 32), nil)

	if _, err := mgr.VerifyToken(""); err == nil {
		t.Fatal("expected error for empty token")
	}
	if _, _, err := mgr.VerifyTokenWithIssuedAt("not.enough.parts"); err == nil {
		t.Fatal("expected error for malformed token parts")
	}
	if u, ok := mgr.UserFromRequest(nil); ok || u != nil {
		t.Fatal("expected false/nil for nil request")
	}

	var wg sync.WaitGroup
	workers := 10
	iterations := 50
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			user := User{UID: "user-race", Email: "race@example.com"}
			for j := 0; j < iterations; j++ {
				tok, err := mgr.SignToken(user)
				if err != nil {
					continue
				}
				_, _ = mgr.VerifyToken(tok)
				req := httptest.NewRequest(http.MethodGet, "/api/items", nil)
				req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: tok})
				_, _ = mgr.UserFromRequest(req)
			}
		}(i)
	}
	wg.Wait()
}

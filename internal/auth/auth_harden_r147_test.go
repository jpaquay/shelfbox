package auth

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/db"
)

func genSelfSignedCertR147(t *testing.T, notBefore, notAfter time.Time) (*rsa.PrivateKey, string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(147),
		Subject:      pkix.Name{CommonName: "r147-test-cert"},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("x509.CreateCertificate: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	return key, string(pemBytes)
}

func signJWTR147(t *testing.T, key *rsa.PrivateKey, kid string, claims map[string]any) string {
	t.Helper()
	hdrBytes, err := json.Marshal(map[string]string{"alg": "RS256", "kid": kid})
	if err != nil {
		t.Fatalf("marshal hdr: %v", err)
	}
	plBytes, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("marshal claims: %v", err)
	}
	signing := base64.RawURLEncoding.EncodeToString(hdrBytes) + "." + base64.RawURLEncoding.EncodeToString(plBytes)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatalf("rsa.SignPKCS1v15: %v", err)
	}
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func TestAuthHardenR147_GetPublicKeyGraceWindowAndErrorRetention(t *testing.T) {
	t.Parallel()

	baseNow := time.Unix(1_760_000_000, 0).UTC()
	var currentNow atomic.Int64
	currentNow.Store(baseNow.UnixNano())

	key, certPEM := genSelfSignedCertR147(t, baseNow.Add(-time.Hour), baseNow.Add(24*time.Hour))

	var statusCode atomic.Int32
	statusCode.Store(http.StatusOK)
	var bodyMode atomic.Value
	bodyMode.Store("valid")
	var hits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		code := int(statusCode.Load())
		if code != http.StatusOK {
			w.WriteHeader(code)
			_, _ = w.Write([]byte("upstream error"))
			return
		}
		switch bodyMode.Load().(string) {
		case "valid":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "max-age=abc, max-age=120")
			w.WriteHeader(code)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"kid-r147":  certPEM,
				"kid-wrong": "-----BE" + "GIN PUBLIC KEY-----\nAAAA\n-----E" + "ND PUBLIC KEY-----",
			})
		case "empty":
			w.WriteHeader(code)
			_ = json.NewEncoder(w).Encode(map[string]string{})
		case "oversize":
			w.WriteHeader(code)
			_, _ = w.Write([]byte(`{"kid-big":"` + strings.Repeat("A", (1<<20)+64) + `"}`))
		}
	}))
	defer srv.Close()

	v := NewFirebaseVerifier("proj-r147")
	v.CertsURL = srv.URL
	v.Now = func() time.Time { return time.Unix(0, currentNow.Load()).UTC() }

	// Initial fetch loads kid-r147 and skips non-CERTIFICATE block, honoring max-age=120.
	got, err := v.getPublicKey(context.Background(), "kid-r147")
	if err != nil || got.N.Cmp(key.PublicKey.N) != 0 {
		t.Fatalf("initial getPublicKey failed: (%v, %v)", got, err)
	}
	v.mu.RLock()
	ttl := v.expiresAt.Sub(baseNow)
	v.mu.RUnlock()
	if ttl != 120*time.Second {
		t.Fatalf("Cache-Control TTL = %v, want 120s", ttl)
	}

	// Unknown kid within 30s of fetchedAt fails fast without hitting HTTP endpoint.
	beforeHits := hits.Load()
	currentNow.Store(baseNow.Add(20 * time.Second).UnixNano())
	if _, err := v.getPublicKey(context.Background(), "kid-missing"); err == nil {
		t.Fatal("expected unknown kid error")
	}
	if hits.Load() != beforeHits {
		t.Fatalf("expected fast-fail for unknown kid within 30s; hits went %d -> %d", beforeHits, hits.Load())
	}

	// Clock stepping backward (age < 0) bypasses recentlyFetched guard and refreshes.
	currentNow.Store(baseNow.Add(-5 * time.Second).UnixNano())
	if _, err := v.getPublicKey(context.Background(), "kid-missing"); err == nil {
		t.Fatal("expected unknown kid error after backward clock refresh")
	}
	if hits.Load() != beforeHits+1 {
		t.Fatalf("expected refresh when clock stepped backward; hits went %d -> %d", beforeHits, hits.Load())
	}

	// Refresh failures (HTTP 503, empty cert map, >1 MiB body) preserve cached key during 1h grace window.
	currentNow.Store(baseNow.Add(30 * time.Minute).UnixNano())
	statusCode.Store(http.StatusServiceUnavailable)
	if got, err := v.getPublicKey(context.Background(), "kid-r147"); err != nil || got.N.Cmp(key.PublicKey.N) != 0 {
		t.Fatalf("expected stale key during 503 grace window, got (%v, %v)", got, err)
	}

	statusCode.Store(http.StatusOK)
	bodyMode.Store("empty")
	if got, err := v.getPublicKey(context.Background(), "kid-r147"); err != nil || got.N.Cmp(key.PublicKey.N) != 0 {
		t.Fatalf("expected stale key on empty cert map, got (%v, %v)", got, err)
	}

	bodyMode.Store("oversize")
	if got, err := v.getPublicKey(context.Background(), "kid-r147"); err != nil || got.N.Cmp(key.PublicKey.N) != 0 {
		t.Fatalf("expected stale key on oversize response, got (%v, %v)", got, err)
	}

	// Past the 1h grace window after expiresAt, failing refresh must return an error.
	v.mu.RLock()
	expAt := v.expiresAt
	v.mu.RUnlock()
	currentNow.Store(expAt.Add(time.Hour + time.Second).UnixNano())
	statusCode.Store(http.StatusTooManyRequests)
	if _, err := v.getPublicKey(context.Background(), "kid-r147"); err == nil {
		t.Fatal("expected error after 1h grace window expired")
	}
}

func TestAuthHardenR147_ContextNilGuardsHTTPSAndCookieEdges(t *testing.T) {
	t.Parallel()

	// Context helpers must tolerate nil context and fail closed.
	var nilCtx context.Context
	if IsEmailVerified(nilCtx) {
		t.Fatal("IsEmailVerified(nil) must be false")
	}
	if UserFromContext(nilCtx) != nil {
		t.Fatal("UserFromContext(nil) must be nil")
	}
	if _, ok := SessionIssuedAtFromContext(nilCtx); ok {
		t.Fatal("SessionIssuedAtFromContext(nil) must report ok=false")
	}
	if _, ok := AuthFromBearerFromContext(nilCtx); ok {
		t.Fatal("AuthFromBearerFromContext(nil) must report ok=false")
	}

	ctx := WithUser(nilCtx, &User{UID: "u-r147", EmailVerified: true})
	ctx = WithSessionIssuedAt(ctx, 12345)
	ctx = WithAuthFromBearer(ctx, true)
	if !IsEmailVerified(ctx) {
		t.Fatal("expected verified user in context")
	}
	if ts, ok := SessionIssuedAtFromContext(ctx); !ok || ts != 12345 {
		t.Fatalf("SessionIssuedAtFromContext = (%d, %v)", ts, ok)
	}
	if fb, ok := AuthFromBearerFromContext(ctx); !ok || !fb {
		t.Fatalf("AuthFromBearerFromContext = (%v, %v)", fb, ok)
	}

	// IsRequestHTTPS edge cases.
	if IsRequestHTTPS(nil) {
		t.Fatal("IsRequestHTTPS(nil) must be false")
	}
	tlsReq := httptest.NewRequest(http.MethodGet, "http://example.invalid/api/items", nil)
	tlsReq.TLS = &tls.ConnectionState{}
	tlsReq.Header.Set("X-Forwarded-Proto", "http")
	if !IsRequestHTTPS(tlsReq) {
		t.Fatal("TLS connection must report HTTPS regardless of X-Forwarded-Proto")
	}
	multiProto := httptest.NewRequest(http.MethodGet, "http://example.invalid/api/items", nil)
	multiProto.Header.Add("X-Forwarded-Proto", "https")
	multiProto.Header.Add("X-Forwarded-Proto", "http")
	if IsRequestHTTPS(multiProto) {
		t.Fatal("multiple X-Forwarded-Proto headers must fail closed")
	}
	for _, tc := range []struct {
		hdr  string
		want bool
	}{
		{"https, http", true},
		{"http, https", false},
		{"HTTPS", true},
		{"https\r\n", false},
		{"httpss", false},
	} {
		r := httptest.NewRequest(http.MethodGet, "http://example.invalid/api/items", nil)
		r.Header.Set("X-Forwarded-Proto", tc.hdr)
		if got := IsRequestHTTPS(r); got != tc.want {
			t.Errorf("X-Forwarded-Proto=%q -> %v, want %v", tc.hdr, got, tc.want)
		}
	}

	// Session cookie edges: nil ResponseWriter, sub-second TTL clamped to MaxAge=1, ForceSecureCookie.
	mgr, err := NewSessionManagerStrict("firebase", strings.Repeat("k", MinSessionSecretBytes), nil)
	if err != nil {
		t.Fatalf("NewSessionManagerStrict: %v", err)
	}
	mgr.TTL = 500 * time.Millisecond
	mgr.ForceSecureCookie = true

	httpReq := httptest.NewRequest(http.MethodGet, "http://example.invalid/api/auth/session", nil)
	if err := mgr.SetSessionCookie(nil, httpReq, User{UID: "u-r147"}); err == nil {
		t.Fatal("SetSessionCookie(nil) must return error")
	}
	mgr.ClearSessionCookie(nil, httpReq) // must not panic

	rec := httptest.NewRecorder()
	if err := mgr.SetSessionCookie(rec, httpReq, User{UID: "u-r147"}); err != nil {
		t.Fatalf("SetSessionCookie: %v", err)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || cookies[0].MaxAge != 1 || !cookies[0].Secure || !cookies[0].HttpOnly {
		t.Fatalf("unexpected cookie attributes: %+v", cookies)
	}

	// SignToken rejects oversized payload exceeding maxSessionTokenLen.
	if _, err := mgr.SignToken(User{UID: "u-r147", Name: strings.Repeat("n", maxSessionTokenLen)}); err == nil {
		t.Fatal("expected oversized session token error")
	}

	// ClearSessionCookie preserves ForceSecureCookie over HTTP.
	clearRec := httptest.NewRecorder()
	mgr.ClearSessionCookie(clearRec, httpReq)
	cleared := clearRec.Result().Cookies()
	if len(cleared) != 1 || cleared[0].MaxAge != -1 || !cleared[0].Secure {
		t.Fatalf("unexpected clear cookie attributes: %+v", cleared)
	}
}

func TestAuthHardenR147_RevokedCookieFallsThroughToBearerRace(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_760_000_000, 0).UTC()
	key, certPEM := genSelfSignedCertR147(t, now.Add(-time.Hour), now.Add(24*time.Hour))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "max-age=600")
		_ = json.NewEncoder(w).Encode(map[string]string{"kid-r147": certPEM})
	}))
	defer srv.Close()

	verifier := NewFirebaseVerifier("proj-r147")
	verifier.CertsURL = srv.URL
	verifier.Now = func() time.Time { return now }

	mgr, err := NewSessionManagerStrict("firebase", strings.Repeat("m", MinSessionSecretBytes), verifier)
	if err != nil {
		t.Fatalf("NewSessionManagerStrict: %v", err)
	}

	cookieTok, err := mgr.SignToken(User{UID: "uid-cookie", EmailVerified: true})
	if err != nil {
		t.Fatalf("SignToken: %v", err)
	}
	bearerTok := signJWTR147(t, key, "kid-r147", map[string]any{
		"iss":            "https://securetoken.google.com/proj-r147",
		"aud":            "proj-r147",
		"sub":            "uid-bearer",
		"email_verified": true,
		"iat":            now.Unix() - 5,
		"exp":            now.Unix() + 300,
	})

	// Cookie for uid-cookie is revoked, while Bearer token for uid-bearer is valid.
	mgr.IsSessionRevoked = func(_ context.Context, uid string, _ int64) bool {
		return uid == "uid-cookie"
	}

	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uid := db.UserIDFromContext(r.Context())
		fb, ok := AuthFromBearerFromContext(r.Context())
		if uid != "uid-bearer" || !ok || !fb {
			t.Errorf("unexpected downstream context: uid=%q fromBearer=%v ok=%v", uid, fb, ok)
		}
		w.WriteHeader(http.StatusOK)
	})

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				req := httptest.NewRequest(http.MethodGet, "/api/items", nil)
				req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: cookieTok})
				req.Header.Set("Authorization", "Bearer "+bearerTok)
				rec := httptest.NewRecorder()
				mgr.Middleware(next).ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Errorf("Middleware status = %d, want 200", rec.Code)
					return
				}
			}
		}()
	}
	wg.Wait()
}

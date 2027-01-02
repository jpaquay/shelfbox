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
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func genSelfSignedCertR143(t *testing.T, bits int, notBefore, notAfter time.Time) (*rsa.PrivateKey, string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, bits)
	if err != nil {
		t.Fatalf("rsa.GenerateKey(%d): %v", bits, err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "r143-test-cert"},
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

func signJWTR143(t *testing.T, key *rsa.PrivateKey, kid string, claims map[string]any) string {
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

func TestAuthHardenR143_RefreshKeysExactKidPrecedenceAndCacheControlEdges(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_750_000_000, 0).UTC()
	exactKey, exactPEM := genSelfSignedCertR143(t, 2048, now.Add(-time.Hour), now.Add(24*time.Hour))
	_, paddedPEM := genSelfSignedCertR143(t, 2048, now.Add(-time.Hour), now.Add(24*time.Hour))
	_, weakPEM := genSelfSignedCertR143(t, 1024, now.Add(-time.Hour), now.Add(24*time.Hour))
	_, invertedPEM := genSelfSignedCertR143(t, 2048, now, now)
	_, futurePEM := genSelfSignedCertR143(t, 2048, now.Add(time.Minute), now.Add(time.Hour))
	_, expiredPEM := genSelfSignedCertR143(t, 2048, now.Add(-2*time.Hour), now.Add(-time.Minute))

	kid256 := strings.Repeat("k", maxJWTKidLen)
	kid257 := strings.Repeat("k", maxJWTKidLen+1)

	var ccHeader atomic.Value
	ccHeader.Store("public, max-age=59")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", ccHeader.Load().(string))
		_ = json.NewEncoder(w).Encode(map[string]string{
			"kid-r143":         exactPEM,
			" kid-r143 ":       paddedPEM,
			"kid-nbsp\u00a0":   paddedPEM,
			"kid-weak":         weakPEM,
			"kid-inverted":     invertedPEM,
			"kid-future":       futurePEM,
			"kid-expired":      expiredPEM,
			kid256:             exactPEM,
			kid257:             exactPEM,
			"kid-invalid-utf8": "not-a-pem",
		})
	}))
	defer srv.Close()

	v := NewFirebaseVerifier("proj-r143")
	v.CertsURL = srv.URL
	v.Now = func() time.Time { return now }

	// Repeated refreshes must always prefer exact "kid-r143" over space-padded " kid-r143 ".
	for i := 0; i < 15; i++ {
		if err := v.refreshKeys(context.Background()); err != nil {
			t.Fatalf("refreshKeys iter %d: %v", i, err)
		}
		v.mu.RLock()
		gotExact := v.keys["kid-r143"]
		_, hasNBSP := v.keys["kid-nbsp"]
		_, hasWeak := v.keys["kid-weak"]
		_, hasInverted := v.keys["kid-inverted"]
		_, hasFuture := v.keys["kid-future"]
		_, hasExpired := v.keys["kid-expired"]
		_, has256 := v.keys[kid256]
		_, has257 := v.keys[kid257]
		ttl := v.expiresAt.Sub(now)
		v.mu.RUnlock()

		if gotExact == nil || gotExact.N.Cmp(exactKey.PublicKey.N) != 0 {
			t.Fatalf("iter %d: exact kid did not win precedence", i)
		}
		if hasNBSP || hasWeak || hasInverted || hasFuture || hasExpired || has257 {
			t.Fatalf("iter %d: invalid cert/kid unexpectedly accepted", i)
		}
		if !has256 {
			t.Fatalf("iter %d: kid of length maxJWTKidLen (256) should be accepted", i)
		}
		if ttl != time.Hour {
			t.Fatalf("iter %d: max-age=59 TTL = %v, want 1h", i, ttl)
		}
	}

	// Verify Cache-Control edge values: 60s, 86400s, and Atoi overflow -> 1h fallback.
	for _, tc := range []struct {
		cc   string
		want time.Duration
	}{
		{"public, max-age=60", 60 * time.Second},
		{"public, max-age=86400", 24 * time.Hour},
		{"public, max-age=99999999999999999999999", time.Hour},
	} {
		ccHeader.Store(tc.cc)
		if err := v.refreshKeys(context.Background()); err != nil {
			t.Fatalf("refreshKeys(%q): %v", tc.cc, err)
		}
		v.mu.RLock()
		gotTTL := v.expiresAt.Sub(now)
		v.mu.RUnlock()
		if gotTTL != tc.want {
			t.Fatalf("Cache-Control %q TTL = %v, want %v", tc.cc, gotTTL, tc.want)
		}
	}
}

func TestAuthHardenR143_SingleflightCancelIsolationAndNilReceiverEdges(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_750_000_000, 0).UTC()
	key, certPEM := genSelfSignedCertR143(t, 2048, now.Add(-time.Hour), now.Add(24*time.Hour))

	started := make(chan struct{})
	release := make(chan struct{})
	var hits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			close(started)
			<-release
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "max-age=600")
		_ = json.NewEncoder(w).Encode(map[string]string{"kid-sf": certPEM})
	}))
	defer srv.Close()

	// Nil receiver / canceled context guards.
	var nilVerifier *FirebaseVerifier
	if err := nilVerifier.refreshKeysCoalesced(context.Background(), time.Time{}); err == nil {
		t.Fatal("nil verifier refreshKeysCoalesced must fail")
	}
	if _, err := nilVerifier.Verify(context.Background(), "a.b.c"); err == nil {
		t.Fatal("nil verifier Verify must fail")
	}

	v := NewFirebaseVerifier("   ")
	if _, err := v.Verify(context.TODO(), "a.b.c"); err == nil {
		t.Fatal("whitespace-only ProjectID Verify must fail")
	}

	v = NewFirebaseVerifier("proj-r143")
	v.CertsURL = srv.URL
	v.Now = func() time.Time { return now }

	canceledCtx, cancelPre := context.WithCancel(context.Background())
	cancelPre()
	if err := v.refreshKeysCoalesced(canceledCtx, time.Time{}); err == nil {
		t.Fatal("pre-canceled context must fail without fetching")
	}
	if hits.Load() != 0 {
		t.Fatalf("pre-canceled context triggered %d HTTP fetches", hits.Load())
	}

	// Caller A cancels while singleflight fetch is in flight; caller B must still succeed on the same fetch.
	ctxA, cancelA := context.WithCancel(context.Background())
	errA := make(chan error, 1)
	errB := make(chan error, 1)

	go func() {
		errA <- v.refreshKeysCoalesced(ctxA, time.Time{})
	}()
	<-started

	go func() {
		errB <- v.refreshKeysCoalesced(context.Background(), time.Time{})
	}()
	time.Sleep(15 * time.Millisecond)
	cancelA()
	if err := <-errA; err == nil {
		t.Fatal("expected caller A to observe context cancellation")
	}
	close(release)
	if err := <-errB; err != nil {
		t.Fatalf("expected caller B to succeed on shared fetch: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected exactly 1 coalesced HTTP fetch, got %d", hits.Load())
	}

	// Verify sub / user_id agreement and UID length boundary (128 vs 129).
	baseClaims := func(sub, userID string) map[string]any {
		return map[string]any{
			"iss":     "https://securetoken.google.com/proj-r143",
			"aud":     "proj-r143",
			"sub":     sub,
			"user_id": userID,
			"iat":     now.Unix() - 10,
			"exp":     now.Unix() + 300,
		}
	}
	uid128 := strings.Repeat("u", 128)
	uid129 := strings.Repeat("u", 129)

	if u, err := v.Verify(context.Background(), signJWTR143(t, key, "kid-sf", baseClaims(uid128, uid128))); err != nil || u.UID != uid128 {
		t.Fatalf("sub==user_id len 128 failed: (%+v, %v)", u, err)
	}
	if u, err := v.Verify(context.Background(), signJWTR143(t, key, "kid-sf", baseClaims("", "uid-only"))); err != nil || u.UID != "uid-only" {
		t.Fatalf("empty sub with user_id failed: (%+v, %v)", u, err)
	}
	if _, err := v.Verify(context.Background(), signJWTR143(t, key, "kid-sf", baseClaims("sub-a", "user-b"))); err == nil {
		t.Fatal("conflicting sub and user_id must be rejected")
	}
	if _, err := v.Verify(context.Background(), signJWTR143(t, key, "kid-sf", baseClaims(uid129, ""))); err == nil {
		t.Fatal("uid len 129 must be rejected")
	}
}

func TestAuthHardenR143_MiddlewareNilURLPublicRoutesAndConcurrentRace(t *testing.T) {
	t.Parallel()

	routeCases := []struct {
		path string
		want bool
	}{
		{"/healthz/", true},
		{"/API/AUTH/login", false},
		{"/api/auth", false},
		{"/api/items/../auth/session", true},
		{"/api/auth/../items", false},
		{`\api\items`, false},
		{"/healthz\x00", false},
		{"/healthz\xff", false},
	}
	for _, tc := range routeCases {
		if got := isPublicRoute(tc.path); got != tc.want {
			t.Errorf("isPublicRoute(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}

	secret := strings.Repeat("s", MinSessionSecretBytes)
	okMgr, err := NewSessionManagerStrict("firebase", secret, nil)
	if err != nil {
		t.Fatalf("NewSessionManagerStrict: %v", err)
	}
	badMgr := NewSessionManager("firebase", "short", nil)

	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	// r.URL == nil must fail closed (401 when configured, 503 when misconfigured).
	reqNilURL := &http.Request{Header: make(http.Header)}
	recOK := httptest.NewRecorder()
	okMgr.Middleware(next).ServeHTTP(recOK, reqNilURL)
	if recOK.Code != http.StatusUnauthorized {
		t.Fatalf("configured Middleware with nil URL = %d, want 401", recOK.Code)
	}
	recBad := httptest.NewRecorder()
	badMgr.Middleware(next).ServeHTTP(recBad, reqNilURL)
	if recBad.Code != http.StatusServiceUnavailable {
		t.Fatalf("misconfigured Middleware with nil URL = %d, want 503", recBad.Code)
	}

	// Duplicate session cookie handling: empty-then-valid and valid-then-empty succeed.
	tok, err := okMgr.SignToken(User{UID: "uid-cookie-r143", EmailVerified: true})
	if err != nil {
		t.Fatalf("SignToken: %v", err)
	}
	for _, cookies := range [][]string{{"", tok}, {tok, ""}, {tok, tok}} {
		r := httptest.NewRequest(http.MethodGet, "/api/items", nil)
		for _, cv := range cookies {
			r.AddCookie(&http.Cookie{Name: SessionCookieName, Value: cv})
		}
		if u, ok := okMgr.UserFromRequest(r); !ok || u.UID != "uid-cookie-r143" {
			t.Fatalf("cookies %v rejected: (%+v, %v)", cookies, u, ok)
		}
	}

	// Concurrent -race stress across SignToken, VerifyToken, Middleware, and cookie helpers.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodGet, "/api/items", nil)
				req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: tok})
				okMgr.Middleware(next).ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Errorf("concurrent Middleware code = %d, want 200", rec.Code)
					return
				}
				if err := okMgr.SetSessionCookie(httptest.NewRecorder(), req, User{UID: "uid-cookie-r143"}); err != nil {
					t.Errorf("SetSessionCookie: %v", err)
					return
				}
				okMgr.ClearSessionCookie(httptest.NewRecorder(), req)
			}
		}()
	}
	wg.Wait()
}

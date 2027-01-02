package auth

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/db"
)

func genRSACertR153(t *testing.T, bits int, notBefore, notAfter time.Time) (*rsa.PrivateKey, string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, bits)
	if err != nil {
		t.Fatalf("rsa.GenerateKey(%d): %v", bits, err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(153),
		Subject:      pkix.Name{CommonName: "r153-test-cert"},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("x509.CreateCertificate: %v", err)
	}
	return key, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func genECDSACertR153(t *testing.T, notBefore, notAfter time.Time) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(154),
		Subject:      pkix.Name{CommonName: "r153-ec-cert"},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("x509.CreateCertificate: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func signJWTR153(t *testing.T, key *rsa.PrivateKey, kid string, claims map[string]any) string {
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

func TestAuthHardenR153_ParseMaxAgeAndCertValidityBoundaries(t *testing.T) {
	t.Parallel()

	maxAgeCases := []struct {
		cc   string
		want time.Duration
	}{
		{"", 0},
		{"max-age=59", 59 * time.Second},
		{"max-age=60", 60 * time.Second},
		{"max-age=86400", 24 * time.Hour},
		{"max-age=86401", 24 * time.Hour},
		{"max-age=999999999999999999999999999", 0},
		{"max-age=00090", 90 * time.Second},
		{"max-age=+120", 0},
		{"max-age=0, max-age=120", 120 * time.Second},
		{"s-maxage=300, max-age=120, max-age=600", 120 * time.Second},
	}
	for _, tc := range maxAgeCases {
		if got := parseMaxAge(tc.cc); got != tc.want {
			t.Errorf("parseMaxAge(%q) = %v, want %v", tc.cc, got, tc.want)
		}
	}

	baseNow := time.Unix(1_766_000_000, 0).UTC()
	validKey, validPEM := genRSACertR153(t, 2048, baseNow, baseNow.Add(time.Hour))
	_, zeroWindowPEM := genRSACertR153(t, 2048, baseNow, baseNow)
	_, futurePEM := genRSACertR153(t, 2048, baseNow.Add(time.Hour+time.Second), baseNow.Add(3*time.Hour))
	_, expiredPEM := genRSACertR153(t, 2048, baseNow.Add(-2*time.Hour), baseNow.Add(-time.Second))
	ecPEM := genECDSACertR153(t, baseNow.Add(-time.Hour), baseNow.Add(time.Hour))

	var ccHeader atomic.Value
	ccHeader.Store("public, max-age=59")
	var returnInvalidOnly atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", ccHeader.Load().(string))
		w.Header().Set("Content-Type", "application/json")
		if returnInvalidOnly.Load() {
			_ = json.NewEncoder(w).Encode(map[string]string{
				"zero":    zeroWindowPEM,
				"future":  futurePEM,
				"expired": expiredPEM,
				"ec":      ecPEM,
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{
			"valid-boundary": validPEM,
			"zero":           zeroWindowPEM,
			"future":         futurePEM,
			"expired":        expiredPEM,
			"ec":             ecPEM,
		})
	}))
	defer srv.Close()

	now := baseNow
	v := NewFirebaseVerifier("proj-r153")
	v.CertsURL = srv.URL
	v.HTTPClient = srv.Client()
	v.Now = func() time.Time { return now }

	// max-age=59 (< 60s) defaults cache TTL to 1h; valid cert accepted at exact NotBefore.
	if err := v.refreshKeys(context.Background()); err != nil {
		t.Fatalf("refreshKeys at NotBefore: %v", err)
	}
	v.mu.RLock()
	gotTTL := v.expiresAt.Sub(v.fetchedAt)
	_, hasValid := v.keys["valid-boundary"]
	nKeys := len(v.keys)
	v.mu.RUnlock()
	if gotTTL != time.Hour {
		t.Fatalf("max-age=59 cache TTL = %v, want 1h", gotTTL)
	}
	if !hasValid || nKeys != 1 {
		t.Fatalf("expected only valid-boundary cached, got hasValid=%v count=%d", hasValid, nKeys)
	}

	// Integer overflow max-age falls back to 1h.
	ccHeader.Store("public, max-age=999999999999999999999999999")
	if err := v.refreshKeys(context.Background()); err != nil {
		t.Fatalf("refreshKeys overflow max-age: %v", err)
	}
	v.mu.RLock()
	gotTTL = v.expiresAt.Sub(v.fetchedAt)
	v.mu.RUnlock()
	if gotTTL != time.Hour {
		t.Fatalf("overflow max-age cache TTL = %v, want 1h", gotTTL)
	}

	// Exact lower bound max-age=60 respected.
	ccHeader.Store("public, max-age=60")
	if err := v.refreshKeys(context.Background()); err != nil {
		t.Fatalf("refreshKeys max-age=60: %v", err)
	}
	v.mu.RLock()
	gotTTL = v.expiresAt.Sub(v.fetchedAt)
	v.mu.RUnlock()
	if gotTTL != 60*time.Second {
		t.Fatalf("max-age=60 cache TTL = %v, want 60s", gotTTL)
	}

	// Exact NotAfter still accepted.
	now = baseNow.Add(time.Hour)
	ccHeader.Store("public, max-age=86401")
	if err := v.refreshKeys(context.Background()); err != nil {
		t.Fatalf("refreshKeys at NotAfter: %v", err)
	}
	v.mu.RLock()
	gotTTL = v.expiresAt.Sub(v.fetchedAt)
	v.mu.RUnlock()
	if gotTTL != 24*time.Hour {
		t.Fatalf("max-age=86401 cache TTL = %v, want 24h", gotTTL)
	}

	// Invalid-only refresh fails while preserving previously cached valid key.
	returnInvalidOnly.Store(true)
	if err := v.refreshKeys(context.Background()); err == nil {
		t.Fatal("expected error when only invalid certs returned")
	}
	v.mu.RLock()
	preserved := v.keys["valid-boundary"]
	v.mu.RUnlock()
	if preserved == nil || preserved.N.Cmp(validKey.N) != 0 {
		t.Fatal("expected previously cached valid key to remain intact after failed refresh")
	}
}

func TestAuthHardenR153_VerifyClaimBoundariesAndSessionCookiePrecedence(t *testing.T) {
	t.Parallel()

	baseNow := time.Unix(1_766_100_000, 0).UTC()
	key, certPEM := genRSACertR153(t, 2048, baseNow.Add(-time.Hour), baseNow.Add(2*time.Hour))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=600")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"kid-r153": certPEM})
	}))
	defer srv.Close()

	v := NewFirebaseVerifier("proj-r153")
	v.CertsURL = srv.URL
	v.HTTPClient = srv.Client()
	v.Now = func() time.Time { return baseNow }

	nowSec := baseNow.Unix()
	baseClaims := func() map[string]any {
		return map[string]any{
			"iss":       "https://securetoken.google.com/proj-r153",
			"aud":       "proj-r153",
			"sub":       "uid-r153",
			"exp":       nowSec + 300,
			"iat":       nowSec - 10,
			"auth_time": nowSec - 20,
		}
	}

	claimCases := []struct {
		name    string
		mutate  func(map[string]any)
		wantErr bool
		wantUID string
	}{
		{
			name:    "exp at exact now-60 rejected",
			mutate:  func(c map[string]any) { c["exp"] = nowSec - 60; c["iat"] = nowSec - 120; c["auth_time"] = nowSec - 120 },
			wantErr: true,
		},
		{
			name:    "exp at now-59 accepted",
			mutate:  func(c map[string]any) { c["exp"] = nowSec - 59; c["iat"] = nowSec - 120; c["auth_time"] = nowSec - 120 },
			wantUID: "uid-r153",
		},
		{
			name:    "iat at exact now+60 accepted",
			mutate:  func(c map[string]any) { c["iat"] = nowSec + 60; c["auth_time"] = nowSec + 60 },
			wantUID: "uid-r153",
		},
		{
			name:    "iat at now+61 rejected",
			mutate:  func(c map[string]any) { c["iat"] = nowSec + 61 },
			wantErr: true,
		},
		{
			name:    "auth_time at now+61 rejected",
			mutate:  func(c map[string]any) { c["auth_time"] = nowSec + 61 },
			wantErr: true,
		},
		{
			name:    "user_id only without sub accepted",
			mutate:  func(c map[string]any) { delete(c, "sub"); c["user_id"] = "uid-only-r153" },
			wantUID: "uid-only-r153",
		},
		{
			name:    "trimmed sub matches user_id",
			mutate:  func(c map[string]any) { c["sub"] = "  uid-match  "; c["user_id"] = "uid-match" },
			wantUID: "uid-match",
		},
		{
			name:    "zero iat and auth_time accepted",
			mutate:  func(c map[string]any) { c["iat"] = 0; c["auth_time"] = 0 },
			wantUID: "uid-r153",
		},
	}

	for _, tc := range claimCases {
		t.Run(tc.name, func(t *testing.T) {
			c := baseClaims()
			tc.mutate(c)
			c["email"] = "  reader@example.com  "
			c["name"] = "  Sample Reader  "
			c["picture"] = "  https://example.com/pic.png  "
			tok := signJWTR153(t, key, "kid-r153", c)
			u, err := v.Verify(context.Background(), tok)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got user=%+v", u)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if u.UID != tc.wantUID || u.Email != "reader@example.com" || u.Name != "Sample Reader" || u.Picture != "https://example.com/pic.png" {
				t.Fatalf("unexpected user fields: %+v", u)
			}
		})
	}

	// SessionManager ephemeral key in mode "none", strict failure in mode "firebase".
	if _, err := NewSessionManagerStrict("firebase", "short", v); !errors.Is(err, ErrInvalidSessionSecret) {
		t.Fatalf("NewSessionManagerStrict err = %v, want ErrInvalidSessionSecret", err)
	}
	noneMgr := NewSessionManager("none", "short", v)
	ephemeralTok, err := noneMgr.SignToken(User{UID: "local-u", AuthTime: 123, IssuedAt: 456})
	if err != nil {
		t.Fatalf("noneMgr.SignToken: %v", err)
	}
	gotNoneUser, err := noneMgr.VerifyToken(ephemeralTok)
	if err != nil || gotNoneUser.UID != "local-u" {
		t.Fatalf("noneMgr.VerifyToken = (%+v, %v)", gotNoneUser, err)
	}
	if gotNoneUser.AuthTime != 0 || gotNoneUser.IssuedAt != 0 {
		t.Fatalf("expected AuthTime/IssuedAt omitted from session payload, got %+v", gotNoneUser)
	}

	// Firebase SessionManager cookie attributes & clearing.
	secret := "dummy-session-secret-r153-32bytes!"
	mgr, err := NewSessionManagerStrict("firebase", secret, v)
	if err != nil {
		t.Fatalf("NewSessionManagerStrict: %v", err)
	}
	mgr.TTL = 500 * time.Millisecond
	rec := httptest.NewRecorder()
	reqPlain := httptest.NewRequest(http.MethodGet, "http://example.test/api/items", nil)
	if err := mgr.SetSessionCookie(rec, reqPlain, User{UID: "cookie-u"}); err != nil {
		t.Fatalf("SetSessionCookie: %v", err)
	}
	cs := rec.Result().Cookies()
	if len(cs) != 1 || cs[0].MaxAge != 1 || cs[0].Secure || !cs[0].HttpOnly || cs[0].SameSite != http.SameSiteLaxMode {
		t.Fatalf("unexpected sub-second TTL cookie: %+v", cs)
	}

	mgr.TTL = 0
	mgr.ForceSecureCookie = true
	rec2 := httptest.NewRecorder()
	if err := mgr.SetSessionCookie(rec2, reqPlain, User{UID: "cookie-u"}); err != nil {
		t.Fatalf("SetSessionCookie default TTL: %v", err)
	}
	if c := rec2.Result().Cookies()[0]; c.MaxAge != int(DefaultSessionTTL/time.Second) || !c.Secure {
		t.Fatalf("unexpected default TTL/ForceSecure cookie: %+v", c)
	}

	recClear := httptest.NewRecorder()
	reqTLS := httptest.NewRequest(http.MethodPost, "https://example.test/api/auth/logout", nil)
	reqTLS.TLS = &tls.ConnectionState{}
	mgr.ClearSessionCookie(recClear, reqTLS)
	if c := recClear.Result().Cookies()[0]; c.MaxAge != -1 || !c.Secure || !c.HttpOnly {
		t.Fatalf("unexpected ClearSessionCookie: %+v", c)
	}

	// Cookie precedence & fallthrough matrix.
	mgr.TTL = time.Hour
	validCookieTok, err := mgr.SignToken(User{UID: "cookie-uid"})
	if err != nil {
		t.Fatalf("SignToken cookie: %v", err)
	}
	validCookieTok2, err := mgr.SignToken(User{UID: "cookie-uid-2"})
	if err != nil {
		t.Fatalf("SignToken cookie 2: %v", err)
	}
	bearerClaims := baseClaims()
	bearerClaims["sub"] = "bearer-uid"
	validBearerTok := signJWTR153(t, key, "kid-r153", bearerClaims)

	// Empty then valid cookie accepted.
	r1 := httptest.NewRequest(http.MethodGet, "http://example.test/api/items", nil)
	r1.AddCookie(&http.Cookie{Name: SessionCookieName, Value: ""})
	r1.AddCookie(&http.Cookie{Name: SessionCookieName, Value: validCookieTok})
	if u, fromBearer, ok := mgr.UserFromRequestWithSource(r1); !ok || fromBearer || u.UID != "cookie-uid" {
		t.Fatalf("empty-then-valid cookie = (%+v, %v, %v)", u, fromBearer, ok)
	}

	// Valid then empty cookie accepted.
	r2 := httptest.NewRequest(http.MethodGet, "http://example.test/api/items", nil)
	r2.AddCookie(&http.Cookie{Name: SessionCookieName, Value: validCookieTok})
	r2.AddCookie(&http.Cookie{Name: SessionCookieName, Value: ""})
	if u, fromBearer, ok := mgr.UserFromRequestWithSource(r2); !ok || fromBearer || u.UID != "cookie-uid" {
		t.Fatalf("valid-then-empty cookie = (%+v, %v, %v)", u, fromBearer, ok)
	}

	// Duplicate identical valid cookie accepted.
	r3 := httptest.NewRequest(http.MethodGet, "http://example.test/api/items", nil)
	r3.AddCookie(&http.Cookie{Name: SessionCookieName, Value: validCookieTok})
	r3.AddCookie(&http.Cookie{Name: SessionCookieName, Value: validCookieTok})
	if u, fromBearer, ok := mgr.UserFromRequestWithSource(r3); !ok || fromBearer || u.UID != "cookie-uid" {
		t.Fatalf("duplicate identical cookie = (%+v, %v, %v)", u, fromBearer, ok)
	}

	// Conflicting cookies fall through to valid Bearer.
	r4 := httptest.NewRequest(http.MethodGet, "http://example.test/api/items", nil)
	r4.AddCookie(&http.Cookie{Name: SessionCookieName, Value: validCookieTok})
	r4.AddCookie(&http.Cookie{Name: SessionCookieName, Value: validCookieTok2})
	r4.Header.Set("Authorization", "BEARER  "+validBearerTok)
	if u, fromBearer, ok := mgr.UserFromRequestWithSource(r4); !ok || !fromBearer || u.UID != "bearer-uid" {
		t.Fatalf("conflicting cookie + bearer = (%+v, %v, %v)", u, fromBearer, ok)
	}

	// Valid cookie beats invalid Bearer header.
	r5 := httptest.NewRequest(http.MethodGet, "http://example.test/api/items", nil)
	r5.AddCookie(&http.Cookie{Name: SessionCookieName, Value: validCookieTok})
	r5.Header.Set("Authorization", "Bearer malformed.token.value")
	if u, fromBearer, ok := mgr.UserFromRequestWithSource(r5); !ok || fromBearer || u.UID != "cookie-uid" {
		t.Fatalf("valid cookie + invalid bearer = (%+v, %v, %v)", u, fromBearer, ok)
	}

	// Middleware route classification & mode "none" / nil manager.
	var sawUID string
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawUID = db.UserIDFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	})
	var nilMgr *SessionManager
	rrNil := httptest.NewRecorder()
	nilMgr.Middleware(next).ServeHTTP(rrNil, httptest.NewRequest(http.MethodGet, "/api/items", nil))
	if rrNil.Code != http.StatusOK || sawUID != db.DefaultUserID {
		t.Fatalf("nilMgr.Middleware = (%d, %q)", rrNil.Code, sawUID)
	}

	routeCases := []struct {
		path       string
		wantStatus int
	}{
		{"/api/auth", http.StatusUnauthorized},
		{"/API/auth/login", http.StatusUnauthorized},
		{"/healthz/../api/items", http.StatusUnauthorized},
		{"/api/auth/../items", http.StatusUnauthorized},
		{"/ws", http.StatusUnauthorized},
		{"/WS/live", http.StatusUnauthorized},
		{"/healthz/", http.StatusOK},
		{"/livez", http.StatusOK},
		{"/readyz", http.StatusOK},
		{"/api/auth/login", http.StatusOK},
		{"/static/app.js", http.StatusOK},
	}
	mw := mgr.Middleware(next)
	for _, tc := range routeCases {
		rr := httptest.NewRecorder()
		mw.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if rr.Code != tc.wantStatus {
			t.Errorf("Middleware(%q) status = %d, want %d", tc.path, rr.Code, tc.wantStatus)
		}
	}
}

func TestAuthHardenR153_ConcurrentRefreshGraceAndMiddlewareRace(t *testing.T) {
	t.Parallel()

	baseNow := time.Unix(1_766_200_000, 0).UTC()
	key, certPEM := genRSACertR153(t, 2048, baseNow.Add(-2*time.Hour), baseNow.Add(4*time.Hour))

	var failFetch atomic.Bool
	var fetchCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fetchCount.Add(1)
		if failFetch.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Cache-Control", "public, max-age=60")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"kid-grace": certPEM})
	}))
	defer srv.Close()

	var nowMu sync.RWMutex
	curNow := baseNow
	v := NewFirebaseVerifier("proj-r153")
	v.CertsURL = srv.URL
	v.HTTPClient = srv.Client()
	v.Now = func() time.Time {
		nowMu.RLock()
		defer nowMu.RUnlock()
		return curNow
	}

	// Prime cache.
	if err := v.refreshKeys(context.Background()); err != nil {
		t.Fatalf("prime refreshKeys: %v", err)
	}
	tok := signJWTR153(t, key, "kid-grace", map[string]any{
		"iss": "https://securetoken.google.com/proj-r153",
		"aud": "proj-r153",
		"sub": "grace-user",
		"exp": baseNow.Add(3 * time.Hour).Unix(),
		"iat": baseNow.Unix(),
	})

	// Advance to exact 1h grace boundary (expiresAt + 1h) with failing upstream: still succeeds.
	failFetch.Store(true)
	nowMu.Lock()
	curNow = baseNow.Add(60*time.Second + time.Hour)
	nowMu.Unlock()
	if u, err := v.Verify(context.Background(), tok); err != nil || u.UID != "grace-user" {
		t.Fatalf("expected stale key grace success at exact 1h, got (%+v, %v)", u, err)
	}

	// 1ns past 1h grace boundary: must fail closed.
	nowMu.Lock()
	curNow = baseNow.Add(60*time.Second + time.Hour + time.Nanosecond)
	nowMu.Unlock()
	if _, err := v.Verify(context.Background(), tok); err == nil {
		t.Fatal("expected failure 1ns past 1h grace window")
	}

	// Restore healthy upstream and run concurrent Verify + SessionManager + Middleware stress.
	failFetch.Store(false)
	nowMu.Lock()
	curNow = baseNow.Add(2 * time.Minute)
	nowMu.Unlock()
	mgr, err := NewSessionManagerStrict("firebase", "dummy-race-secret-r153-32-bytes!!", v)
	if err != nil {
		t.Fatalf("NewSessionManagerStrict: %v", err)
	}
	mgr.IsSessionRevoked = func(_ context.Context, uid string, _ int64) bool {
		return uid == "revoked-user"
	}
	mw := mgr.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	var wg sync.WaitGroup
	errCh := make(chan error, 64)
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 8; i++ {
				if _, err := v.Verify(context.Background(), tok); err != nil {
					errCh <- fmt.Errorf("g%d verify: %w", id, err)
					return
				}
				cookieTok, err := mgr.SignToken(User{UID: fmt.Sprintf("u-%d", id)})
				if err != nil {
					errCh <- fmt.Errorf("g%d sign: %w", id, err)
					return
				}
				if _, _, err := mgr.VerifyTokenWithIssuedAt(cookieTok); err != nil {
					errCh <- fmt.Errorf("g%d verify session: %w", id, err)
					return
				}
				req := httptest.NewRequest(http.MethodGet, "https://example.test/api/items", nil)
				req.Header.Set("Authorization", "Bearer "+tok)
				req.Header.Set("X-Forwarded-Proto", "https, http")
				rr := httptest.NewRecorder()
				mw.ServeHTTP(rr, req)
				if rr.Code != http.StatusOK {
					errCh <- fmt.Errorf("g%d mw status=%d", id, rr.Code)
					return
				}
				recCookie := httptest.NewRecorder()
				if err := mgr.SetSessionCookie(recCookie, req, User{UID: fmt.Sprintf("u-%d", id)}); err != nil {
					errCh <- fmt.Errorf("g%d set cookie: %w", id, err)
					return
				}
				mgr.ClearSessionCookie(httptest.NewRecorder(), req)
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	if fetchCount.Load() == 0 {
		t.Fatal("expected at least one cert fetch")
	}
}

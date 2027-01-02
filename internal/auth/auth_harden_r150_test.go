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
	"io"
	"math"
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

func genRSACertR150(t *testing.T, bits int, notBefore, notAfter time.Time) (*rsa.PrivateKey, string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, bits)
	if err != nil {
		t.Fatalf("rsa.GenerateKey(%d): %v", bits, err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(150),
		Subject:      pkix.Name{CommonName: "r150-test-cert"},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("x509.CreateCertificate: %v", err)
	}
	return key, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func genECDSACertR150(t *testing.T, notBefore, notAfter time.Time) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(151),
		Subject:      pkix.Name{CommonName: "r150-ecdsa-cert"},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("x509.CreateCertificate ecdsa: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func signJWTR150(t *testing.T, key *rsa.PrivateKey, alg, kid string, claims map[string]any) string {
	t.Helper()
	hdrBytes, err := json.Marshal(map[string]string{"alg": alg, "kid": kid})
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

type roundTripFuncR150 func(*http.Request) (*http.Response, error)

func (f roundTripFuncR150) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestAuthHardenR150_VerifyClaimsSubjectAndTimingEdges(t *testing.T) {
	t.Parallel()

	baseNow := time.Unix(1_765_000_000, 0).UTC()
	key, certPEM := genRSACertR150(t, 2048, baseNow.Add(-time.Hour), baseNow.Add(24*time.Hour))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=300")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"kid-r150":               certPEM,
			strings.Repeat("k", 256): certPEM,
		})
	}))
	defer srv.Close()

	// Nil receiver and empty project ID guards.
	var nilVerifier *FirebaseVerifier
	if _, err := nilVerifier.Verify(context.Background(), "a.b.c"); err == nil {
		t.Fatal("nil verifier must fail")
	}
	emptyProj := NewFirebaseVerifier("   ")
	if _, err := emptyProj.Verify(context.Background(), "a.b.c"); err == nil {
		t.Fatal("empty ProjectID must fail")
	}

	v := NewFirebaseVerifier("proj-r150")
	v.CertsURL = srv.URL
	v.Now = func() time.Time { return baseNow }

	baseClaims := func() map[string]any {
		return map[string]any{
			"iss":       "https://securetoken.google.com/proj-r150",
			"aud":       "proj-r150",
			"sub":       "tenant-r150",
			"iat":       baseNow.Unix() - 10,
			"auth_time": baseNow.Unix() - 20,
			"exp":       baseNow.Unix() + 300,
			"email":     "user@example.invalid",
		}
	}

	// Nil context defaults to Background and padded ASCII spaces around token succeed.
	validTok := signJWTR150(t, key, "RS256", "kid-r150", baseClaims())
	//nolint:staticcheck // intentionally exercising nil ctx guard
	u, err := v.Verify(nil, "  "+validTok+"  ")
	if err != nil || u == nil || u.UID != "tenant-r150" {
		t.Fatalf("Verify valid padded token = (%+v, %v)", u, err)
	}

	// Exact 256-byte kid succeeds; 257-byte kid fails.
	tok256 := signJWTR150(t, key, "RS256", strings.Repeat("k", 256), baseClaims())
	if _, err := v.Verify(context.Background(), tok256); err != nil {
		t.Fatalf("Verify 256-byte kid failed: %v", err)
	}
	tok257 := signJWTR150(t, key, "RS256", strings.Repeat("k", 257), baseClaims())
	if _, err := v.Verify(context.Background(), tok257); err == nil {
		t.Fatal("expected 257-byte kid to be rejected")
	}

	// Subject and user_id edges.
	cUserIDOnly := baseClaims()
	delete(cUserIDOnly, "sub")
	cUserIDOnly["user_id"] = "uid-fallback-r150"
	if u, err := v.Verify(context.Background(), signJWTR150(t, key, "RS256", "kid-r150", cUserIDOnly)); err != nil || u.UID != "uid-fallback-r150" {
		t.Fatalf("user_id fallback = (%+v, %v)", u, err)
	}

	cMatching := baseClaims()
	cMatching["sub"] = " same-uid "
	cMatching["user_id"] = "same-uid"
	if u, err := v.Verify(context.Background(), signJWTR150(t, key, "RS256", "kid-r150", cMatching)); err != nil || u.UID != "same-uid" {
		t.Fatalf("matching sub/user_id = (%+v, %v)", u, err)
	}

	cConflict := baseClaims()
	cConflict["user_id"] = "other-uid"
	if _, err := v.Verify(context.Background(), signJWTR150(t, key, "RS256", "kid-r150", cConflict)); err == nil {
		t.Fatal("conflicting sub/user_id must fail")
	}

	// Exact 128-byte UID succeeds; 129-byte and forbidden chars fail.
	c128 := baseClaims()
	c128["sub"] = strings.Repeat("u", 128)
	if _, err := v.Verify(context.Background(), signJWTR150(t, key, "RS256", "kid-r150", c128)); err != nil {
		t.Fatalf("128-byte UID should succeed: %v", err)
	}
	for _, badUID := range []string{
		"",
		strings.Repeat("u", 129),
		".",
		"..",
		"a..b",
		"a/b",
		`a\b`,
		"a?b",
		"a#b",
		"a@b",
		"a%b",
		"a b",
		"a\tb",
		"a\u00a0b",
		"\x01abc",
	} {
		c := baseClaims()
		c["sub"] = badUID
		if _, err := v.Verify(context.Background(), signJWTR150(t, key, "RS256", "kid-r150", c)); err == nil {
			t.Errorf("expected bad UID %q to be rejected", badUID)
		}
	}

	// Clock-skew exact boundary tests (clockSkew = 60s).
	now := baseNow.Unix()
	timingCases := []struct {
		name   string
		mutate func(map[string]any)
		wantOK bool
	}{
		{"exp_at_neg_60_rejected", func(c map[string]any) { c["exp"] = now - 60; c["iat"] = now - 120; c["auth_time"] = now - 120 }, false},
		{"exp_at_neg_59_accepted", func(c map[string]any) { c["exp"] = now - 59; c["iat"] = now - 100; c["auth_time"] = now - 100 }, true},
		{"iat_at_pos_60_accepted", func(c map[string]any) { c["iat"] = now + 60; c["auth_time"] = now; c["exp"] = now + 120 }, true},
		{"iat_at_pos_61_rejected", func(c map[string]any) { c["iat"] = now + 61; c["exp"] = now + 120 }, false},
		{"auth_time_future_rejected", func(c map[string]any) { c["auth_time"] = now + 61 }, false},
		{"exp_before_auth_time_rejected", func(c map[string]any) { c["auth_time"] = now + 60; c["iat"] = now + 50; c["exp"] = now - 1 }, false},
		{"iat_before_auth_time_rejected", func(c map[string]any) { c["auth_time"] = now + 50; c["iat"] = now - 11; c["exp"] = now + 300 }, false},
		{"exp_before_iat_rejected", func(c map[string]any) { c["iat"] = now + 59; c["auth_time"] = now; c["exp"] = now - 2 }, false},
		{"wrong_aud", func(c map[string]any) { c["aud"] = "other-proj" }, false},
		{"wrong_iss", func(c map[string]any) { c["iss"] = "https://securetoken.google.com/other-proj" }, false},
	}
	for _, tc := range timingCases {
		c := baseClaims()
		tc.mutate(c)
		_, err := v.Verify(context.Background(), signJWTR150(t, key, "RS256", "kid-r150", c))
		if (err == nil) != tc.wantOK {
			t.Errorf("%s: got err=%v, wantOK=%v", tc.name, err, tc.wantOK)
		}
	}

	// Malformed headers/segments/length.
	for _, badTok := range []string{
		"not-a-jwt",
		"a..c",
		"a.b.\n",
		strings.Repeat("x", maxIDTokenLen+1),
		signJWTR150(t, key, "HS256", "kid-r150", baseClaims()),
		signJWTR150(t, key, "none", "kid-r150", baseClaims()),
		signJWTR150(t, key, "RS256", "kid\tr150", baseClaims()),
		signJWTR150(t, key, "RS256", "\u00a0kid-r150", baseClaims()),
	} {
		if _, err := v.Verify(context.Background(), badTok); err == nil {
			t.Errorf("expected malformed token (len=%d) to fail", len(badTok))
		}
	}
}

func TestAuthHardenR150_SessionModesCookieConflictsAndBearerOverflowRace(t *testing.T) {
	t.Parallel()

	// Non-firebase mode: short secret generates unique ephemeral keys per manager.
	noneA := NewSessionManager("none", "short", nil)
	noneB := NewSessionManager("none", "short", nil)
	tokNone, err := noneA.SignToken(User{UID: "local-u1"})
	if err != nil {
		t.Fatalf("noneA.SignToken: %v", err)
	}
	if _, err := noneA.VerifyToken(tokNone); err != nil {
		t.Fatalf("noneA.VerifyToken: %v", err)
	}
	if _, err := noneB.VerifyToken(tokNone); err == nil {
		t.Fatal("expected distinct ephemeral key in noneB to reject noneA token")
	}

	// Non-firebase mode: >=32-byte secret is deterministic across managers.
	sharedSecret := strings.Repeat("s", MinSessionSecretBytes)
	detA := NewSessionManager("none", sharedSecret, nil)
	detB := NewSessionManager("none", sharedSecret, nil)
	tokDet, err := detA.SignToken(User{UID: "local-u2"})
	if err != nil {
		t.Fatalf("detA.SignToken: %v", err)
	}
	if u, err := detB.VerifyToken(tokDet); err != nil || u.UID != "local-u2" {
		t.Fatalf("detB.VerifyToken = (%+v, %v)", u, err)
	}

	// Strict firebase mode normalization and validation edges.
	for _, badSec := range []string{
		"",
		strings.Repeat("k", MinSessionSecretBytes-1),
		strings.Repeat("k", MinSessionSecretBytes) + "\t",
		strings.Repeat("k", MinSessionSecretBytes) + "\xff",
		"\u00a0" + strings.Repeat("k", MinSessionSecretBytes),
	} {
		if _, err := NewSessionManagerStrict(" FIREBASE ", badSec, nil); !errors.Is(err, ErrInvalidSessionSecret) {
			t.Errorf("expected ErrInvalidSessionSecret for %q, got %v", badSec, err)
		}
	}

	baseNow := time.Unix(1_765_000_000, 0).UTC()
	key, certPEM := genRSACertR150(t, 2048, baseNow.Add(-time.Hour), baseNow.Add(24*time.Hour))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=300")
		_ = json.NewEncoder(w).Encode(map[string]string{"kid-s150": certPEM})
	}))
	defer srv.Close()

	verifier := NewFirebaseVerifier("proj-s150")
	verifier.CertsURL = srv.URL
	verifier.Now = func() time.Time { return baseNow }

	mgr, err := NewSessionManagerStrict(" FIREBASE ", strings.Repeat("z", 40), verifier)
	if err != nil {
		t.Fatalf("NewSessionManagerStrict: %v", err)
	}
	mgr.TTL = 250 * time.Millisecond
	mgr.ForceSecureCookie = true

	// Cookie nil writer and sub-second TTL clamping.
	if err := mgr.SetSessionCookie(nil, nil, User{UID: "u1"}); err == nil {
		t.Fatal("expected error for nil ResponseWriter")
	}
	mgr.ClearSessionCookie(nil, nil)

	rec := httptest.NewRecorder()
	reqHTTPS := httptest.NewRequest(http.MethodGet, "/", nil)
	reqHTTPS.TLS = &tls.ConnectionState{}
	if err := mgr.SetSessionCookie(rec, reqHTTPS, User{UID: "cookie-u1"}); err != nil {
		t.Fatalf("SetSessionCookie: %v", err)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || cookies[0].MaxAge != 1 || !cookies[0].Secure || !cookies[0].HttpOnly {
		t.Fatalf("unexpected cookie attributes: %+v", cookies)
	}
	mgr.TTL = DefaultSessionTTL

	validCookieTok, err := mgr.SignToken(User{UID: "cookie-u1", EmailVerified: true})
	if err != nil {
		t.Fatalf("SignToken: %v", err)
	}
	otherCookieTok, err := mgr.SignToken(User{UID: "cookie-u2"})
	if err != nil {
		t.Fatalf("SignToken other: %v", err)
	}
	bearerTok := signJWTR150(t, key, "RS256", "kid-s150", map[string]any{
		"iss": "https://securetoken.google.com/proj-s150",
		"aud": "proj-s150",
		"sub": "bearer-u1",
		"iat": baseNow.Unix() - 10,
		"exp": baseNow.Unix() + 300,
	})

	// Empty + valid duplicate cookies (both orders) and identical duplicates succeed.
	for _, hdr := range []string{
		SessionCookieName + "=; " + SessionCookieName + "=" + validCookieTok,
		SessionCookieName + "=" + validCookieTok + "; " + SessionCookieName + "=",
		SessionCookieName + "=" + validCookieTok + "; " + SessionCookieName + "=" + validCookieTok,
	} {
		r := httptest.NewRequest(http.MethodGet, "/api/items", nil)
		r.Header.Set("Cookie", hdr)
		u, fromBearer, ok := mgr.UserFromRequestWithSource(r)
		if !ok || fromBearer || u.UID != "cookie-u1" {
			t.Errorf("cookie hdr %q = (%+v, %v, %v)", hdr, u, fromBearer, ok)
		}
	}

	// Conflicting non-empty cookies fail cookie path and fall through to Bearer.
	rConflict := httptest.NewRequest(http.MethodGet, "/api/items", nil)
	rConflict.Header.Set("Cookie", SessionCookieName+"="+validCookieTok+"; "+SessionCookieName+"="+otherCookieTok)
	rConflict.Header.Set("Authorization", "bearer   "+bearerTok+"  ")
	if u, fromBearer, ok := mgr.UserFromRequestWithSource(rConflict); !ok || !fromBearer || u.UID != "bearer-u1" {
		t.Fatalf("conflicting cookie + bearer = (%+v, %v, %v)", u, fromBearer, ok)
	}

	// Multiple Authorization headers or tab delimiter rejected.
	rMultiAuth := httptest.NewRequest(http.MethodGet, "/api/items", nil)
	rMultiAuth.Header.Add("Authorization", "Bearer "+bearerTok)
	rMultiAuth.Header.Add("Authorization", "Bearer "+bearerTok)
	if _, ok := mgr.UserFromRequest(rMultiAuth); ok {
		t.Fatal("multiple Authorization headers must fail")
	}
	rTabAuth := httptest.NewRequest(http.MethodGet, "/api/items", nil)
	rTabAuth.Header.Set("Authorization", "Bearer\t"+bearerTok)
	if _, ok := mgr.UserFromRequest(rTabAuth); ok {
		t.Fatal("tab in Authorization header must fail")
	}

	// Overflow-safe Bearer IssuedAt clamping to math.MaxInt64.
	const maxSafeIatSec = (math.MaxInt64 - 999_999_999) / 1_000_000_000
	futureNow := time.Unix(maxSafeIatSec+10, 0).UTC()
	futureKey, futureCert := genRSACertR150(t, 2048, futureNow.Add(-time.Hour), futureNow.Add(time.Hour))
	srvFuture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=300")
		_ = json.NewEncoder(w).Encode(map[string]string{"kid-ovf": futureCert})
	}))
	defer srvFuture.Close()
	ovfVerifier := NewFirebaseVerifier("proj-ovf")
	ovfVerifier.CertsURL = srvFuture.URL
	ovfVerifier.Now = func() time.Time { return futureNow }
	ovfMgr, err := NewSessionManagerStrict("firebase", strings.Repeat("q", 32), ovfVerifier)
	if err != nil {
		t.Fatalf("NewSessionManagerStrict ovf: %v", err)
	}
	ovfTok := signJWTR150(t, futureKey, "RS256", "kid-ovf", map[string]any{
		"iss": "https://securetoken.google.com/proj-ovf",
		"aud": "proj-ovf",
		"sub": "ovf-u1",
		"iat": int64(maxSafeIatSec + 5),
		"exp": int64(maxSafeIatSec + 100),
	})
	var gotIat int64
	ovfHandler := ovfMgr.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ok bool
		gotIat, ok = SessionIssuedAtFromContext(r.Context())
		if !ok || db.UserIDFromContext(r.Context()) != "ovf-u1" {
			t.Errorf("unexpected context: ok=%v uid=%q", ok, db.UserIDFromContext(r.Context()))
		}
		w.WriteHeader(http.StatusOK)
	}))
	rOvf := httptest.NewRequest(http.MethodGet, "/api/items", nil)
	rOvf.Header.Set("Authorization", "Bearer "+ovfTok)
	wOvf := httptest.NewRecorder()
	ovfHandler.ServeHTTP(wOvf, rOvf)
	if wOvf.Code != http.StatusOK || gotIat != math.MaxInt64 {
		t.Fatalf("overflow iat clamping: code=%d gotIat=%d want=%d", wOvf.Code, gotIat, int64(math.MaxInt64))
	}

	// Revoked Bearer token fails closed even with clamped MaxInt64 iatNs.
	var revokeBearer atomic.Bool
	ovfMgr.IsSessionRevoked = func(_ context.Context, _ string, iatNs int64) bool {
		return revokeBearer.Load() && iatNs == math.MaxInt64
	}
	revokeBearer.Store(true)
	wRev := httptest.NewRecorder()
	ovfHandler.ServeHTTP(wRev, rOvf)
	if wRev.Code != http.StatusUnauthorized {
		t.Fatalf("revoked bearer code = %d, want 401", wRev.Code)
	}

	// Concurrent middleware race across public routes, traversal/case bypasses, cookie, and bearer.
	handler := mgr.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = AuthFromBearerFromContext(r.Context())
		_ = IsEmailVerified(r.Context())
		w.WriteHeader(http.StatusOK)
	}))
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				var r *http.Request
				wantCode := http.StatusOK
				switch (idx + j) % 6 {
				case 0:
					r = httptest.NewRequest(http.MethodGet, "/healthz", nil)
				case 1:
					r = httptest.NewRequest(http.MethodGet, "/api/auth/../../api/items", nil)
					wantCode = http.StatusUnauthorized
				case 2:
					r = httptest.NewRequest(http.MethodGet, "/API/auth/login", nil)
					wantCode = http.StatusUnauthorized
				case 3:
					r = httptest.NewRequest(http.MethodGet, "/api/items", nil)
					r.AddCookie(&http.Cookie{Name: SessionCookieName, Value: validCookieTok})
				case 4:
					r = httptest.NewRequest(http.MethodGet, "/api/items", nil)
					r.Header.Set("Authorization", "Bearer "+bearerTok)
				case 5:
					r = httptest.NewRequest(http.MethodGet, "/livez", nil)
				}
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, r)
				if w.Code != wantCode {
					t.Errorf("goroutine %d iter %d path=%s code=%d want=%d", idx, j, r.URL.Path, w.Code, wantCode)
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestAuthHardenR150_RefreshKeysPanicRecoveryAndCertFilteringRace(t *testing.T) {
	t.Parallel()

	baseNow := time.Unix(1_765_000_000, 0).UTC()
	validKey, validPEM := genRSACertR150(t, 2048, baseNow.Add(-time.Hour), baseNow.Add(24*time.Hour))
	_, expiredPEM := genRSACertR150(t, 2048, baseNow.Add(-48*time.Hour), baseNow.Add(-time.Hour))
	_, futurePEM := genRSACertR150(t, 2048, baseNow.Add(time.Hour), baseNow.Add(48*time.Hour))
	_, smallKeyPEM := genRSACertR150(t, 1024, baseNow.Add(-time.Hour), baseNow.Add(24*time.Hour))
	ecdsaPEM := genECDSACertR150(t, baseNow.Add(-time.Hour), baseNow.Add(24*time.Hour))
	nonCertPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: []byte("dummy-bytes")}))
	corruptDERPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("not-der")}))

	var mode atomic.Int32 // 0=panic, 1=mixed-valid, 2=all-invalid
	mode.Store(0)
	var fetches atomic.Int32

	v := NewFirebaseVerifier("proj-f150")
	v.Now = func() time.Time { return baseNow }
	v.CertsURL = "https://certs.example.invalid/r150"
	v.HTTPClient = &http.Client{
		Transport: roundTripFuncR150(func(_ *http.Request) (*http.Response, error) {
			fetches.Add(1)
			switch mode.Load() {
			case 0:
				time.Sleep(15 * time.Millisecond)
				panic("simulated transport panic r150")
			case 1:
				payload, _ := json.Marshal(map[string]string{
					"valid-r150":             validPEM,
					"expired":                expiredPEM,
					"future":                 futurePEM,
					"rsa1024":                smallKeyPEM,
					"ecdsa":                  ecdsaPEM,
					"non-cert":               nonCertPEM,
					"corrupt-der":            corruptDERPEM,
					strings.Repeat("x", 257): validPEM,
					"ctrl\tkid":              validPEM,
					"\u00a0nbsp-kid":         validPEM,
					"em-space\u2003":         validPEM,
				})
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Cache-Control": []string{"public, max-age=120"}},
					Body:       io.NopCloser(strings.NewReader(string(payload))),
				}, nil
			default:
				payload, _ := json.Marshal(map[string]string{
					"expired": expiredPEM,
					"ecdsa":   ecdsaPEM,
				})
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Cache-Control": []string{"public, max-age=120"}},
					Body:       io.NopCloser(strings.NewReader(string(payload))),
				}, nil
			}
		}),
	}

	// Concurrent callers share a single panicking fetch; all receive error cleanly without crashing.
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- v.refreshKeysCoalesced(context.Background(), time.Time{})
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err == nil || !strings.Contains(err.Error(), "panic") {
			t.Fatalf("expected recovered panic error, got %v", err)
		}
	}
	if fetches.Load() != 1 {
		t.Fatalf("expected singleflight coalescing of panic fetch, got %d fetches", fetches.Load())
	}

	// Next fetch succeeds and filters out every invalid certificate/kid entry.
	mode.Store(1)
	if err := v.refreshKeys(context.Background()); err != nil {
		t.Fatalf("refreshKeys mixed-valid failed: %v", err)
	}
	v.mu.RLock()
	if len(v.keys) != 1 || v.keys["valid-r150"] == nil {
		v.mu.RUnlock()
		t.Fatalf("expected only valid-r150 cached, got %d keys", len(v.keys))
	}
	v.mu.RUnlock()

	// All-invalid refresh returns error and retains the previously cached valid key.
	mode.Store(2)
	if err := v.refreshKeys(context.Background()); err == nil {
		t.Fatal("expected error when all certs are invalid")
	}
	tok := signJWTR150(t, validKey, "RS256", "valid-r150", map[string]any{
		"iss": "https://securetoken.google.com/proj-f150",
		"aud": "proj-f150",
		"sub": "u-retained",
		"iat": baseNow.Unix() - 5,
		"exp": baseNow.Unix() + 60,
	})
	if u, err := v.Verify(context.Background(), tok); err != nil || u.UID != "u-retained" {
		t.Fatalf("Verify with retained key = (%+v, %v)", u, err)
	}
	_ = fmt.Sprintf("ok:%d", fetches.Load())
}

package auth

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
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

type roundTripFuncR127 func(*http.Request) (*http.Response, error)

func (fn roundTripFuncR127) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

func makeRSACertPEMR127(t *testing.T, notBefore, notAfter time.Time, serial int64) (*rsa.PrivateKey, string) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: "dummy-cert-r127"},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("x509.CreateCertificate: %v", err)
	}
	return priv, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func makeECDSACertPEMR127(t *testing.T, notBefore, notAfter time.Time) string {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1279),
		Subject:      pkix.Name{CommonName: "dummy-ec-r127"},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("x509.CreateCertificate(ec): %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func signJWTR127(t *testing.T, priv *rsa.PrivateKey, hdr, claims map[string]any) string {
	t.Helper()
	hb, err := json.Marshal(hdr)
	if err != nil {
		t.Fatalf("marshal header: %v", err)
	}
	cb, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("marshal claims: %v", err)
	}
	signed := base64.RawURLEncoding.EncodeToString(hb) + "." + base64.RawURLEncoding.EncodeToString(cb)
	digest := sha256.Sum256([]byte(signed))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatalf("rsa.SignPKCS1v15: %v", err)
	}
	return signed + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func TestParseMaxAgeRFC9111DigitsR127(t *testing.T) {
	cases := []struct {
		header string
		want   time.Duration
	}{
		{"", 0},
		{"no-cache, max-age=0", 0},
		{"max-age=+120", 0},
		{"max-age=-60", 0},
		{"max-age=120s", 0},
		{"max-age=\"120\"", 0},
		{"max-age=12_0", 0},
		{"max-age=+120, max-age=180", 180 * time.Second},
		{"s-maxage=600, max-age=90", 90 * time.Second},
		{"max-age=999999999999999999999999", 0},
		{"public, MAX-AGE=86400", maxCertCacheAge},
		{"public, max-age=86401", maxCertCacheAge},
	}
	for _, tc := range cases {
		if got := parseMaxAge(tc.header); got != tc.want {
			t.Fatalf("parseMaxAge(%q) = %v, want %v", tc.header, got, tc.want)
		}
	}
}

func TestFirebaseVerifierClockSkewAndCertBoundariesR127(t *testing.T) {
	baseNow := time.Date(2027, 1, 2, 15, 0, 0, 0, time.UTC)
	const projectID = "dummy-proj-r127"

	priv, exactPEM := makeRSACertPEMR127(t, baseNow, baseNow.Add(24*time.Hour), 1271)
	_, paddedPEM := makeRSACertPEMR127(t, baseNow.Add(-time.Hour), baseNow.Add(24*time.Hour), 1272)
	_, zeroWindowPEM := makeRSACertPEMR127(t, baseNow, baseNow, 1273)
	ecPEM := makeECDSACertPEMR127(t, baseNow.Add(-time.Hour), baseNow.Add(24*time.Hour))
	garbageDERPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("not-x509-der")}))

	var fetches atomic.Int64
	var failRefresh atomic.Bool
	var curNow atomic.Int64
	curNow.Store(baseNow.Unix())

	v := NewFirebaseVerifier(projectID)
	v.Now = func() time.Time { return time.Unix(curNow.Load(), 0).UTC() }
	v.CertsURL = "https://certs.example.invalid/r127"
	v.HTTPClient = &http.Client{
		Transport: roundTripFuncR127(func(r *http.Request) (*http.Response, error) {
			fetches.Add(1)
			if failRefresh.Load() {
				return nil, errors.New("upstream cert outage")
			}
			raw, _ := json.Marshal(map[string]string{
				"kid-r127":        exactPEM,
				"  kid-r127  ":    paddedPEM,
				"zero-window":     zeroWindowPEM,
				"ec-cert":         ecPEM,
				"garbage-der":     garbageDERPEM,
				"   ":             exactPEM,
				"bad\tkid":        exactPEM,
				"bad-der-no-pem":  "not-pem",
				"bad-type-no-key": "-----BE" + "GIN PUBLIC KEY-----\ndummy\n-----EN" + "D PUBLIC KEY-----",
			})
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Cache-Control": []string{"max-age=+999, max-age=120"}},
				Body:       io.NopCloser(bytes.NewReader(raw)),
			}, nil
		}),
	}

	iss := "https://securetoken.google.com/" + projectID
	sign := func(kid string, claims map[string]any) string {
		if _, ok := claims["iss"]; !ok {
			claims["iss"] = iss
		}
		if _, ok := claims["aud"]; !ok {
			claims["aud"] = projectID
		}
		return signJWTR127(t, priv, map[string]any{"alg": "RS256", "kid": kid}, claims)
	}

	// Exact valid cert at NotBefore wins over padded kid cert; padded header kid trims to exact.
	okTok := sign("  kid-r127  ", map[string]any{
		"sub":     "  uid-r127  ",
		"user_id": "uid-r127",
		"iat":     0,
		"exp":     baseNow.Unix() - 59, // 1 second inside clockSkew
	})
	u, err := v.Verify(nil, okTok) // nil ctx safely defaults to Background
	if err != nil {
		t.Fatalf("expected valid Verify at exact skew/NotBefore boundary, got %v", err)
	}
	if u.UID != "uid-r127" {
		t.Fatalf("UID = %q, want uid-r127", u.UID)
	}

	// Non-RSA / zero-window / garbage DER certs are skipped without triggering extra fetches within 30s.
	for _, skipped := range []string{"zero-window", "ec-cert", "garbage-der"} {
		tok := sign(skipped, map[string]any{"sub": "uid-r127", "exp": baseNow.Unix() + 300})
		if _, err := v.Verify(context.Background(), tok); err == nil || !strings.Contains(err.Error(), "unknown signing key id") {
			t.Fatalf("Verify(%s) = %v, want unknown signing key id", skipped, err)
		}
	}
	if got := fetches.Load(); got != 1 {
		t.Fatalf("expected single fetch for skipped certs within negative cache window, got %d", got)
	}

	// Cross-field timestamp & UID edge cases.
	rejectCases := []struct {
		name    string
		claims  map[string]any
		wantErr string
	}{
		{"exp exact skew expired", map[string]any{"sub": "uid-r127", "exp": baseNow.Unix() - 60}, "token expired"},
		{"exp before iat despite both inside now skew", map[string]any{"sub": "uid-r127", "exp": baseNow.Unix() - 59, "iat": baseNow.Unix() + 60}, "token expired before issuance"},
		{"exp before auth_time despite both inside now skew", map[string]any{"sub": "uid-r127", "exp": baseNow.Unix() - 59, "iat": 0, "auth_time": baseNow.Unix() + 60}, "token expired before auth_time"},
		{"iat before auth_time", map[string]any{"sub": "uid-r127", "exp": baseNow.Unix() + 600, "iat": baseNow.Unix() - 10, "auth_time": baseNow.Unix() + 51}, "token issued before auth_time"},
		{"conflicting sub and user_id", map[string]any{"sub": "uid-a", "user_id": "uid-b", "exp": baseNow.Unix() + 300}, "conflicting subject and user_id"},
		{"uid control char", map[string]any{"sub": "uid\x00r127", "exp": baseNow.Unix() + 300}, "invalid or missing subject uid"},
		{"uid unicode space", map[string]any{"sub": "uid\u00a0r127", "exp": baseNow.Unix() + 300}, "invalid or missing subject uid"},
		{"uid dotdot", map[string]any{"sub": "", "user_id": "a..b", "exp": baseNow.Unix() + 300}, "invalid or missing subject uid"},
		{"uid slash", map[string]any{"sub": "a/b", "exp": baseNow.Unix() + 300}, "invalid or missing subject uid"},
		{"uid too long", map[string]any{"sub": strings.Repeat("u", 129), "exp": baseNow.Unix() + 300}, "invalid or missing subject uid"},
	}
	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			tok := sign("kid-r127", tc.claims)
			if _, err := v.Verify(context.Background(), tok); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Verify(%s) err = %v, want substring %q", tc.name, err, tc.wantErr)
			}
		})
	}

	// Exact 128-byte UID and exact iat == auth_time - 60 allowed.
	maxUID := strings.Repeat("u", 128)
	if u, err := v.Verify(context.Background(), sign("kid-r127", map[string]any{
		"sub":       maxUID,
		"iat":       baseNow.Unix() - 10,
		"auth_time": baseNow.Unix() + 50,
		"exp":       baseNow.Unix() + 600,
	})); err != nil || u.UID != maxUID {
		t.Fatalf("128-byte UID / skew boundary failed: u=%+v err=%v", u, err)
	}

	// Stale-while-error grace period: exact +1h returns cached key; +1h1s fails closed.
	failRefresh.Store(true)
	expiresAt := baseNow.Add(120 * time.Second)
	curNow.Store(expiresAt.Add(time.Hour).Unix())
	validLongTok := sign("kid-r127", map[string]any{
		"sub": "uid-grace-r127",
		"iat": expiresAt.Add(time.Hour).Unix() - 10,
		"exp": expiresAt.Add(2 * time.Hour).Unix(),
	})
	if u, err := v.Verify(context.Background(), validLongTok); err != nil || u.UID != "uid-grace-r127" {
		t.Fatalf("expected stale-while-error grace at exact 1h, got u=%+v err=%v", u, err)
	}
	curNow.Store(expiresAt.Add(time.Hour + time.Second).Unix())
	if _, err := v.Verify(context.Background(), validLongTok); err == nil || !strings.Contains(err.Error(), "upstream cert outage") {
		t.Fatalf("expected failure past 1h grace window, got %v", err)
	}

	// Negative check: nil verifier returns configured error.
	var nilV *FirebaseVerifier
	if _, err := nilV.Verify(context.Background(), validLongTok); err == nil {
		t.Fatal("expected error for nil FirebaseVerifier")
	}
	if err := nilV.refreshKeysCoalesced(context.Background(), time.Time{}); err == nil {
		t.Fatal("expected error for nil FirebaseVerifier refreshKeysCoalesced")
	}
}

func TestSessionManagerTokenAndMiddlewareEdgesR127(t *testing.T) {
	const secret = "dummy-session-secret-r127-0123456789abcdef"
	mgr := NewSessionManager("firebase", secret, nil)

	// Nil and uninitialized SessionManager fail closed.
	var nilMgr *SessionManager
	if nilMgr.Err() != nil {
		t.Fatal("expected nil manager Err() == nil")
	}
	if _, err := nilMgr.SignToken(User{UID: "u"}); err == nil {
		t.Fatal("expected nilMgr.SignToken error")
	}
	if _, _, err := nilMgr.VerifyTokenWithIssuedAt("a.b"); err == nil {
		t.Fatal("expected nilMgr.VerifyTokenWithIssuedAt error")
	}
	zeroSecretMgr := &SessionManager{AuthMode: "firebase"}
	if _, err := zeroSecretMgr.SignToken(User{UID: "u"}); !errors.Is(err, ErrInvalidSessionSecret) {
		t.Fatalf("zeroSecretMgr.SignToken err = %v, want ErrInvalidSessionSecret", err)
	}
	if _, err := zeroSecretMgr.VerifyToken("a.b"); !errors.Is(err, ErrInvalidSessionSecret) {
		t.Fatalf("zeroSecretMgr.VerifyToken err = %v, want ErrInvalidSessionSecret", err)
	}

	// Invalid UID and oversized payload rejected by SignToken.
	if _, err := mgr.SignToken(User{UID: "bad/uid"}); err == nil {
		t.Fatal("expected invalid UID error")
	}
	if _, err := mgr.SignToken(User{UID: "uid-big", Name: strings.Repeat("n", maxSessionTokenLen)}); err == nil || !strings.Contains(err.Error(), "maximum length") {
		t.Fatalf("expected oversized token error, got %v", err)
	}

	// Malformed session tokens rejected by VerifyTokenWithIssuedAt.
	badTokens := []struct {
		name string
		tok  string
		want string
	}{
		{"too long", strings.Repeat("a", maxSessionTokenLen+1), "maximum length"},
		{"control char", "abc.def\x00", "malformed"},
		{"invalid utf8", "abc.def" + string([]byte{0xff}), "malformed"},
		{"no dot", "abcdef", "malformed"},
		{"two dots", "a.b.c", "malformed"},
		{"empty sig", "abc.", "malformed"},
		{"bad sig", "abc.def", "signature"},
	}
	for _, tc := range badTokens {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := mgr.VerifyTokenWithIssuedAt(tc.tok); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("VerifyTokenWithIssuedAt(%s) err = %v, want substring %q", tc.name, err, tc.want)
			}
		})
	}

	// Signed payloads with negative IatNano or exact Exp == now are rejected.
	signRaw := func(rawPayload []byte) string {
		enc := base64.RawURLEncoding.EncodeToString(rawPayload)
		return enc + "." + mgr.signString(enc)
	}
	negIat, _ := json.Marshal(sessionPayload{User: User{UID: "uid-r127"}, Exp: time.Now().Unix() + 300, IatNano: -1})
	if _, _, err := mgr.VerifyTokenWithIssuedAt(signRaw(negIat)); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("negative IatNano should fail, got %v", err)
	}
	exactExp, _ := json.Marshal(sessionPayload{User: User{UID: "uid-r127"}, Exp: time.Now().Unix(), IatNano: 1})
	if _, _, err := mgr.VerifyTokenWithIssuedAt(signRaw(exactExp)); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("exact exp==now should fail, got %v", err)
	}
	badJSON := []byte("{not-json")
	if _, _, err := mgr.VerifyTokenWithIssuedAt(signRaw(badJSON)); err == nil || !strings.Contains(err.Error(), "payload") {
		t.Fatalf("bad JSON payload should fail, got %v", err)
	}

	// Middleware with nil manager injects DefaultUserID.
	var gotUID string
	nilMgr.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUID = db.UserIDFromContext(r.Context())
	})).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/items", nil))
	if gotUID != db.DefaultUserID {
		t.Fatalf("nilMgr middleware UID = %q, want %q", gotUID, db.DefaultUserID)
	}

	// Middleware with nil r.URL fails closed (401 when configured, 503 when misconfigured).
	reqNilURL := httptest.NewRequest(http.MethodGet, "/api/items", nil)
	reqNilURL.URL = nil
	rwAuth := httptest.NewRecorder()
	mgr.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})).ServeHTTP(rwAuth, reqNilURL)
	if rwAuth.Code != http.StatusUnauthorized {
		t.Fatalf("nil URL configured middleware = %d, want 401", rwAuth.Code)
	}
	badMgr := NewSessionManager("firebase", "short", nil)
	rwBad := httptest.NewRecorder()
	badMgr.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})).ServeHTTP(rwBad, reqNilURL)
	if rwBad.Code != http.StatusServiceUnavailable {
		t.Fatalf("nil URL misconfigured middleware = %d, want 503", rwBad.Code)
	}

	// Bearer IssuedAt clamping at math.MaxInt64 boundary in userFromRequestDetailed.
	now := time.Now().UTC().Truncate(time.Second)
	const projectID = "dummy-proj-r127-iat"
	priv, certPEM := makeRSACertPEMR127(t, now.Add(-time.Hour), now.Add(24*time.Hour), 1277)
	v := NewFirebaseVerifier(projectID)
	v.Now = func() time.Time { return now }
	v.CertsURL = "https://certs.example.invalid/r127-iat"
	v.HTTPClient = &http.Client{
		Transport: roundTripFuncR127(func(r *http.Request) (*http.Response, error) {
			raw, _ := json.Marshal(map[string]string{"k-iat": certPEM})
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Cache-Control": []string{"max-age=600"}},
				Body:       io.NopCloser(bytes.NewReader(raw)),
			}, nil
		}),
	}
	const maxSafeIatSec = (math.MaxInt64 - 999_999_999) / 1_000_000_000
	futureNow := time.Unix(maxSafeIatSec+10, 0).UTC()
	v.Now = func() time.Time { return futureNow }
	// Refresh with real time first so cert is valid, then advance clock inside skew check.
	v.mu.Lock()
	block, _ := pem.Decode([]byte(certPEM))
	cert, _ := x509.ParseCertificate(block.Bytes)
	v.keys["k-iat"] = cert.PublicKey.(*rsa.PublicKey)
	v.fetchedAt = futureNow
	v.expiresAt = futureNow.Add(time.Hour)
	v.mu.Unlock()

	mgrWithV := NewSessionManager("firebase", secret, v)
	tokOverflow := signJWTR127(t, priv, map[string]any{"alg": "RS256", "kid": "k-iat"}, map[string]any{
		"iss": "https://securetoken.google.com/" + projectID,
		"aud": projectID,
		"sub": "uid-max-iat-r127",
		"iat": maxSafeIatSec + 1,
		"exp": maxSafeIatSec + 600,
	})
	reqOverflow := httptest.NewRequest(http.MethodGet, "/api/items", nil)
	reqOverflow.Header.Set("Authorization", "Bearer "+tokOverflow)
	u, iatNs, fb, ok := mgrWithV.userFromRequestDetailed(reqOverflow)
	if !ok || !fb || u.UID != "uid-max-iat-r127" || iatNs != math.MaxInt64 {
		t.Fatalf("overflow iatNs = (%+v, %d, %v, %v), want iatNs=MaxInt64", u, iatNs, fb, ok)
	}
}

func TestAuthR127ConcurrentRace(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	const projectID = "dummy-proj-r127-race"
	const secret = "dummy-session-secret-r127-race-0123456789"
	priv, certPEM := makeRSACertPEMR127(t, now.Add(-time.Hour), now.Add(24*time.Hour), 1278)

	var fetches atomic.Int64
	v := NewFirebaseVerifier(projectID)
	v.Now = func() time.Time { return now }
	v.CertsURL = "https://certs.example.invalid/r127-race"
	v.HTTPClient = &http.Client{
		Transport: roundTripFuncR127(func(r *http.Request) (*http.Response, error) {
			fetches.Add(1)
			raw, _ := json.Marshal(map[string]string{"k-r127": certPEM})
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Cache-Control": []string{"max-age=+60, max-age=300"}},
				Body:       io.NopCloser(bytes.NewReader(raw)),
			}, nil
		}),
	}

	validTok := signJWTR127(t, priv, map[string]any{"alg": "RS256", "kid": "  k-r127  "}, map[string]any{
		"iss": "https://securetoken.google.com/" + projectID,
		"aud": projectID,
		"sub": "uid-r127-race",
		"iat": now.Unix() - 5,
		"exp": now.Unix() + 300,
	})
	mgr := NewSessionManager("firebase", secret, v)
	mw := mgr.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if _, err := v.Verify(context.Background(), validTok); err != nil {
					t.Errorf("Verify failed: %v", err)
				}
				_ = parseMaxAge("max-age=+120, max-age=180")
				tok, err := mgr.SignToken(User{UID: "uid-r127-race", EmailVerified: true})
				if err != nil {
					t.Errorf("SignToken: %v", err)
					continue
				}
				req := httptest.NewRequest(http.MethodGet, "/api/items", nil)
				if (id+j)%2 == 0 {
					req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: tok})
				} else {
					req.Header.Set("Authorization", "Bearer "+validTok)
				}
				rw := httptest.NewRecorder()
				mw.ServeHTTP(rw, req)
				if rw.Code != http.StatusOK {
					t.Errorf("middleware = %d, want 200", rw.Code)
				}
			}
		}(i)
	}
	wg.Wait()
	if got := fetches.Load(); got != 1 {
		t.Fatalf("expected singleflight fetch count == 1, got %d", got)
	}
}

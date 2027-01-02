package auth

import (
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

func r139CertPEM(t *testing.T, pub any, signer any, serial int64, notBefore, notAfter time.Time) string {
	t.Helper()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: "shelfbox-r139-test"},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, signer)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func r139SignJWT(t *testing.T, priv *rsa.PrivateKey, header, claims map[string]any) string {
	t.Helper()
	hb, err := json.Marshal(header)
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
		t.Fatalf("sign jwt: %v", err)
	}
	return signed + "." + base64.RawURLEncoding.EncodeToString(sig)
}

type r139RoundTripFunc func(*http.Request) (*http.Response, error)

func (f r139RoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestAuthHardenR139_ContextNilSafetyAndSessionTokenEdges(t *testing.T) {
	t.Parallel()

	// Nil context helpers must fail closed without panicking.
	if UserFromContext(nil) != nil { //nolint:staticcheck // intentional nil-context edge test
		t.Fatal("UserFromContext(nil) must return nil")
	}
	if IsEmailVerified(nil) { //nolint:staticcheck // intentional nil-context edge test
		t.Fatal("IsEmailVerified(nil) must return false")
	}
	if fb, ok := AuthFromBearerFromContext(nil); fb || ok { //nolint:staticcheck // intentional nil-context edge test
		t.Fatalf("AuthFromBearerFromContext(nil) = (%v, %v), want (false, false)", fb, ok)
	}
	if iat, ok := SessionIssuedAtFromContext(nil); iat != 0 || ok { //nolint:staticcheck // intentional nil-context edge test
		t.Fatalf("SessionIssuedAtFromContext(nil) = (%d, %v), want (0, false)", iat, ok)
	}

	ctx := WithUser(nil, &User{UID: "u-r139", EmailVerified: true}) //nolint:staticcheck // intentional nil-context edge test
	ctx = WithAuthFromBearer(ctx, true)
	ctx = WithSessionIssuedAt(ctx, 123456789)
	if !IsEmailVerified(ctx) {
		t.Fatal("expected email verified")
	}
	if fb, ok := AuthFromBearerFromContext(ctx); !fb || !ok {
		t.Fatalf("AuthFromBearerFromContext = (%v, %v), want (true, true)", fb, ok)
	}
	if iat, ok := SessionIssuedAtFromContext(ctx); iat != 123456789 || !ok {
		t.Fatalf("SessionIssuedAtFromContext = (%d, %v), want (123456789, true)", iat, ok)
	}

	// Nil SessionManager receiver fails closed cleanly.
	var nilMgr *SessionManager
	if nilMgr.Err() != nil {
		t.Fatalf("nilMgr.Err() = %v, want nil", nilMgr.Err())
	}
	if _, err := nilMgr.SignToken(User{UID: "u-r139"}); err == nil {
		t.Fatal("nilMgr.SignToken must fail")
	}
	if _, err := nilMgr.VerifyToken("a.b"); err == nil {
		t.Fatal("nilMgr.VerifyToken must fail")
	}
	if err := nilMgr.SetSessionCookie(nil, nil, User{UID: "u-r139"}); err == nil {
		t.Fatal("nilMgr.SetSessionCookie(nil) must fail")
	}
	nilMgr.ClearSessionCookie(nil, nil) // must not panic

	// Oversized user payload must hit maxSessionTokenLen guard in SignToken.
	secret := strings.Repeat("k", MinSessionSecretBytes+4)
	mgr, err := NewSessionManagerStrict("firebase", secret, nil)
	if err != nil {
		t.Fatalf("NewSessionManagerStrict: %v", err)
	}
	oversized := User{
		UID:   "u-r139-big",
		Name:  strings.Repeat("n", maxSessionTokenLen),
		Email: "user@example.test",
	}
	if _, err := mgr.SignToken(oversized); err == nil {
		t.Fatal("SignToken must reject token exceeding maxSessionTokenLen")
	}
	if _, err := mgr.VerifyToken(strings.Repeat("a", maxSessionTokenLen+1)); err == nil {
		t.Fatal("VerifyToken must reject token exceeding maxSessionTokenLen")
	}

	// Sub-second TTL clamps cookie MaxAge to 1 and ForceSecureCookie sets Secure on plain HTTP.
	mgr.TTL = 250 * time.Millisecond
	mgr.ForceSecureCookie = true
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://example.test/", nil)
	if err := mgr.SetSessionCookie(rec, req, User{UID: "u-r139-short"}); err != nil {
		t.Fatalf("SetSessionCookie: %v", err)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || cookies[0].MaxAge != 1 || !cookies[0].Secure || !cookies[0].HttpOnly {
		t.Fatalf("unexpected cookie attributes: %+v", cookies)
	}

	// Misconfigured firebase manager returns 503 for empty path and protected API paths, 200 for /healthz.
	badMgr := NewSessionManager("firebase", "short", nil)
	h := badMgr.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	for _, tc := range []struct {
		path string
		want int
	}{
		{"/healthz", http.StatusOK},
		{"/api/items", http.StatusServiceUnavailable},
		{"/api/auth", http.StatusServiceUnavailable},
		{"/api/authx/login", http.StatusServiceUnavailable},
	} {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "http://example.test"+tc.path, nil))
		if rr.Code != tc.want {
			t.Errorf("misconfigured Middleware(%q) = %d, want %d", tc.path, rr.Code, tc.want)
		}
	}
	rrEmpty := httptest.NewRecorder()
	reqEmpty := httptest.NewRequest(http.MethodGet, "http://example.test/", nil)
	reqEmpty.URL.Path = ""
	h.ServeHTTP(rrEmpty, reqEmpty)
	if rrEmpty.Code != http.StatusServiceUnavailable {
		t.Fatalf("misconfigured Middleware(empty path) = %d, want 503", rrEmpty.Code)
	}

	// Nil manager middleware injects DefaultUserID.
	var gotUID string
	nilMgr.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUID = db.UserIDFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	})).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "http://example.test/api/items", nil))
	if gotUID != db.DefaultUserID {
		t.Fatalf("nilMgr Middleware UID = %q, want %q", gotUID, db.DefaultUserID)
	}
}

func TestAuthHardenR139_RefreshPanicRecoveryNonRSACertsAndGraceWindow(t *testing.T) {
	now := time.Unix(1_800_000_000, 0).UTC()
	rsaPriv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	ecPriv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate ecdsa key: %v", err)
	}

	const projectID = "shelfbox-r139-proj"
	const kid = "kid-r139-rsa"
	rsaPEM := r139CertPEM(t, &rsaPriv.PublicKey, rsaPriv, 1, now.Add(-time.Hour), now.Add(24*time.Hour))
	ecPEM := r139CertPEM(t, &ecPriv.PublicKey, ecPriv, 2, now.Add(-time.Hour), now.Add(24*time.Hour))

	// Non-RSA cert map alone must be rejected with no valid RSA certificates returned.
	ecSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"ec-only": ecPEM})
	}))
	defer ecSrv.Close()

	vEC := NewFirebaseVerifier(projectID)
	vEC.CertsURL = ecSrv.URL
	vEC.Now = func() time.Time { return now }
	vEC.HTTPClient = ecSrv.Client()
	if err := vEC.refreshKeys(context.Background()); err == nil {
		t.Fatal("expected refreshKeys to reject EC-only certificate map")
	}

	// Singleflight panic recovery must not wedge future refreshes.
	var mode atomic.Int32 // 0 = panic, 1 = serve valid RSA, 2 = fail 503
	v := NewFirebaseVerifier(projectID)
	v.CertsURL = "http://certs.example.test/x509"
	v.Now = func() time.Time { return now }
	v.HTTPClient = &http.Client{
		Transport: r139RoundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch mode.Load() {
			case 0:
				panic("simulated transport panic r139")
			case 1:
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				rec.Header().Set("Cache-Control", "public, max-age=120")
				_ = json.NewEncoder(rec).Encode(map[string]string{kid: rsaPEM})
				return rec.Result(), nil
			default:
				rec := httptest.NewRecorder()
				rec.WriteHeader(http.StatusServiceUnavailable)
				return rec.Result(), nil
			}
		}),
	}

	if err := v.refreshKeysCoalesced(context.Background(), time.Time{}); err == nil || !strings.Contains(err.Error(), "panic") {
		t.Fatalf("expected recovered panic error, got %v", err)
	}

	// Subsequent refresh succeeds cleanly once transport stops panicking.
	mode.Store(1)
	if _, err := v.getPublicKey(context.Background(), kid); err != nil {
		t.Fatalf("getPublicKey after panic recovery: %v", err)
	}

	// Past expiry within 1h grace window falls back to stale key when refresh fails.
	mode.Store(2)
	now = now.Add(150 * time.Second)
	if _, err := v.getPublicKey(context.Background(), kid); err != nil {
		t.Fatalf("expected stale key grace fallback within 1h, got %v", err)
	}

	// Past 1h grace window must fail closed.
	now = now.Add(2 * time.Hour)
	if _, err := v.getPublicKey(context.Background(), kid); err == nil {
		t.Fatal("expected failure after 1h stale key grace window")
	}

	// Stale prevFetchedAt sees alreadyRefreshed and returns nil without starting a fetch.
	ctxCanceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := v.refreshKeysCoalesced(ctxCanceled, time.Time{}); err != nil {
		t.Fatalf("expected alreadyRefreshed fast path to return nil, got %v", err)
	}

	// Current prevFetchedAt with canceled context must fail closed without starting a background fetch.
	v.mu.RLock()
	curFetched := v.fetchedAt
	v.mu.RUnlock()
	if err := v.refreshKeysCoalesced(ctxCanceled, curFetched); err == nil {
		t.Fatal("expected canceled context error")
	}
}

func TestAuthHardenR139_CookieConflictRevocationFallbackAndConcurrentRace(t *testing.T) {
	now := time.Unix(1_800_000_000, 0).UTC()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	const projectID = "shelfbox-r139-auth"
	const kid = "kid-r139-race"
	rsaPEM := r139CertPEM(t, &priv.PublicKey, priv, 99, now.Add(-time.Hour), now.Add(24*time.Hour))

	certSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		_ = json.NewEncoder(w).Encode(map[string]string{kid: rsaPEM})
	}))
	defer certSrv.Close()

	v := NewFirebaseVerifier(projectID)
	v.CertsURL = certSrv.URL
	v.Now = func() time.Time { return now }
	v.HTTPClient = certSrv.Client()

	// Blank sub with valid user_id must succeed and accept user_id.
	bearerTok := r139SignJWT(t, priv,
		map[string]any{"alg": "RS256", "kid": kid},
		map[string]any{
			"iss":     "https://securetoken.google.com/" + projectID,
			"aud":     projectID,
			"sub":     "   ",
			"user_id": "uid-r139-fallback",
			"iat":     now.Unix() - 5,
			"exp":     now.Unix() + 300,
		},
	)
	if u, err := v.Verify(context.Background(), bearerTok); err != nil || u.UID != "uid-r139-fallback" {
		t.Fatalf("Verify user_id fallback = (%+v, %v)", u, err)
	}

	secret := strings.Repeat("s", MinSessionSecretBytes+8)
	mgr, err := NewSessionManagerStrict("firebase", secret, v)
	if err != nil {
		t.Fatalf("NewSessionManagerStrict: %v", err)
	}

	cookieA, err := mgr.SignToken(User{UID: "uid-r139-cookie-a"})
	if err != nil {
		t.Fatalf("SignToken A: %v", err)
	}
	cookieB, err := mgr.SignToken(User{UID: "uid-r139-cookie-b"})
	if err != nil {
		t.Fatalf("SignToken B: %v", err)
	}

	// Conflicting cookies ignore cookie auth and fall back to valid Bearer.
	reqConflict := httptest.NewRequest(http.MethodGet, "http://example.test/api/items", nil)
	reqConflict.AddCookie(&http.Cookie{Name: SessionCookieName, Value: cookieA})
	reqConflict.AddCookie(&http.Cookie{Name: SessionCookieName, Value: cookieB})
	reqConflict.Header.Set("Authorization", "Bearer "+bearerTok)
	if u, fb, ok := mgr.UserFromRequestWithSource(reqConflict); !ok || !fb || u.UID != "uid-r139-fallback" {
		t.Fatalf("conflicting cookie fallback = (%+v, fb=%v, ok=%v)", u, fb, ok)
	}

	// Leading empty cookie followed by valid cookie succeeds as cookie auth.
	reqEmptyLead := httptest.NewRequest(http.MethodGet, "http://example.test/api/items", nil)
	reqEmptyLead.AddCookie(&http.Cookie{Name: SessionCookieName, Value: ""})
	reqEmptyLead.AddCookie(&http.Cookie{Name: SessionCookieName, Value: cookieA})
	if u, fb, ok := mgr.UserFromRequestWithSource(reqEmptyLead); !ok || fb || u.UID != "uid-r139-cookie-a" {
		t.Fatalf("leading empty cookie = (%+v, fb=%v, ok=%v)", u, fb, ok)
	}

	// Revoked cookie falls back to fresh Bearer token; when both are revoked, reject.
	var revokedUID atomic.Value
	revokedUID.Store("uid-r139-cookie-a")
	mgr.IsSessionRevoked = func(_ context.Context, uid string, _ int64) bool {
		r, _ := revokedUID.Load().(string)
		return uid == r || r == "ALL"
	}
	reqRevoked := httptest.NewRequest(http.MethodGet, "http://example.test/api/items", nil)
	reqRevoked.AddCookie(&http.Cookie{Name: SessionCookieName, Value: cookieA})
	reqRevoked.Header.Set("Authorization", "Bearer "+bearerTok)
	if u, fb, ok := mgr.UserFromRequestWithSource(reqRevoked); !ok || !fb || u.UID != "uid-r139-fallback" {
		t.Fatalf("revoked cookie fallback = (%+v, fb=%v, ok=%v)", u, fb, ok)
	}
	revokedUID.Store("ALL")
	if _, _, ok := mgr.UserFromRequestWithSource(reqRevoked); ok {
		t.Fatal("expected rejection when both cookie and Bearer token are revoked")
	}

	// Far-future IssuedAt saturation check under concurrent Middleware requests.
	revokedUID.Store("")
	var seenIat atomic.Int64
	mgr.IsSessionRevoked = func(_ context.Context, _ string, iatNs int64) bool {
		seenIat.Store(iatNs)
		return false
	}
	const maxSafeIatSec = (math.MaxInt64 - 999_999_999) / 1_000_000_000
	farNow := time.Unix(maxSafeIatSec+100, 0).UTC()
	vFar := NewFirebaseVerifier(projectID)
	vFar.CertsURL = certSrv.URL
	vFar.Now = func() time.Time { return farNow }
	vFar.HTTPClient = certSrv.Client()
	// Pre-seed key directly because cert NotAfter is at year ~2027.
	vFar.mu.Lock()
	vFar.keys[kid] = &priv.PublicKey
	vFar.fetchedAt = farNow
	vFar.expiresAt = farNow.Add(time.Hour)
	vFar.mu.Unlock()
	farMgr, err := NewSessionManagerStrict("firebase", secret, vFar)
	if err != nil {
		t.Fatalf("NewSessionManagerStrict far: %v", err)
	}
	farMgr.IsSessionRevoked = mgr.IsSessionRevoked
	farTok := r139SignJWT(t, priv,
		map[string]any{"alg": "RS256", "kid": kid},
		map[string]any{
			"iss": "https://securetoken.google.com/" + projectID,
			"aud": projectID,
			"sub": "uid-r139-far",
			"iat": maxSafeIatSec + 50,
			"exp": maxSafeIatSec + 200,
		},
	)
	reqFar := httptest.NewRequest(http.MethodGet, "http://example.test/api/items", nil)
	reqFar.Header.Set("Authorization", "Bearer "+farTok)
	if _, fb, ok := farMgr.UserFromRequestWithSource(reqFar); !ok || !fb {
		t.Fatalf("far future token rejected: fb=%v ok=%v", fb, ok)
	}
	if seenIat.Load() != math.MaxInt64 {
		t.Fatalf("expected iatNs saturation to MaxInt64, got %d", seenIat.Load())
	}

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 15 {
				r := httptest.NewRequest(http.MethodGet, "http://example.test/api/items", nil)
				if (id+i)%2 == 0 {
					r.AddCookie(&http.Cookie{Name: SessionCookieName, Value: cookieB})
				} else {
					r.Header.Set("Authorization", "Bearer "+bearerTok)
				}
				if _, _, ok := mgr.UserFromRequestWithSource(r); !ok {
					t.Errorf("concurrent UserFromRequestWithSource failed on g=%d i=%d", id, i)
					return
				}
				_ = isPublicRoute("/api/auth/../../api/items")
				_ = isPublicRoute("//api/items")
				_ = isPublicRoute("/api/AUTH/login")
			}
		}(g)
	}
	wg.Wait()
}

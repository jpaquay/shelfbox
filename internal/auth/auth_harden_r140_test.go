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

func r140MakeRSAKeyAndCert(t *testing.T, serial int64, notBefore, notAfter time.Time) (*rsa.PrivateKey, string) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: "shelfbox-r140-test"},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	certPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	return priv, certPEM
}

func r140SignRS256(t *testing.T, priv *rsa.PrivateKey, hdr, claims map[string]any) string {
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
	sum := sha256.Sum256([]byte(signed))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatalf("SignPKCS1v15: %v", err)
	}
	return signed + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func TestAuthHardenR140_ClockSkewBoundariesAndClaimsMatrix(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_800_000_000, 0).UTC()
	privA, certA := r140MakeRSAKeyAndCert(t, 1, now.Add(-time.Hour), now.Add(2*time.Hour))
	_, certB := r140MakeRSAKeyAndCert(t, 2, now.Add(-time.Hour), now.Add(2*time.Hour))

	// Exact kid "k1" must always win over space-padded " k1 " regardless of JSON/map order.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "max-age=300")
		_ = json.NewEncoder(w).Encode(map[string]string{
			" k1 ": certB,
			"k1":   certA,
		})
	}))
	defer srv.Close()

	verifier := NewFirebaseVerifier("proj-r140")
	verifier.CertsURL = srv.URL
	verifier.HTTPClient = srv.Client()
	verifier.Now = func() time.Time { return now }

	// Repeated refresh ensures map iteration order cannot swap in certB for "k1".
	for i := 0; i < 6; i++ {
		if err := verifier.refreshKeys(context.Background()); err != nil {
			t.Fatalf("refreshKeys[%d]: %v", i, err)
		}
		tok := r140SignRS256(t, privA, map[string]any{"alg": "RS256", "kid": "k1"}, map[string]any{
			"iss":            "https://securetoken.google.com/proj-r140",
			"aud":            "proj-r140",
			"sub":            "  uid-r140  ",
			"user_id":        "uid-r140",
			"email":          "  reader@example.invalid  ",
			"email_verified": true,
			"name":           "  Reader  ",
			"picture":        "  https://img.example.invalid/p.png  ",
			"exp":            now.Unix() - 59,
			"iat":            now.Unix() - 100,
			"auth_time":      now.Unix() - 100,
		})
		u, err := verifier.Verify(context.Background(), tok)
		if err != nil {
			t.Fatalf("Verify[%d]: %v", i, err)
		}
		if u.UID != "uid-r140" || u.Email != "reader@example.invalid" || u.Name != "Reader" || u.Picture != "https://img.example.invalid/p.png" || !u.EmailVerified {
			t.Fatalf("unexpected user fields: %+v", u)
		}
	}

	// Exact 60-second clock skew boundaries for exp, iat, and auth_time.
	baseClaims := func() map[string]any {
		return map[string]any{
			"iss":       "https://securetoken.google.com/proj-r140",
			"aud":       "proj-r140",
			"sub":       "uid-skew",
			"exp":       now.Unix() + 600,
			"iat":       now.Unix(),
			"auth_time": now.Unix(),
		}
	}
	for _, tc := range []struct {
		name    string
		mutate  func(map[string]any)
		wantErr bool
	}{
		{"exp_at_neg60_rejected", func(c map[string]any) { c["exp"] = now.Unix() - 60 }, true},
		{"exp_at_neg59_ok", func(c map[string]any) {
			c["exp"] = now.Unix() - 59
			c["iat"] = now.Unix() - 100
			c["auth_time"] = now.Unix() - 100
		}, false},
		{"iat_at_pos60_ok", func(c map[string]any) { c["iat"] = now.Unix() + 60; c["exp"] = now.Unix() + 120 }, false},
		{"iat_at_pos61_rejected", func(c map[string]any) { c["iat"] = now.Unix() + 61 }, true},
		{"auth_at_pos60_ok", func(c map[string]any) { c["auth_time"] = now.Unix() + 60; c["iat"] = now.Unix() }, false},
		{"auth_at_pos61_rejected", func(c map[string]any) { c["auth_time"] = now.Unix() + 61 }, true},
		{"exp_iat_skew_60_ok", func(c map[string]any) { c["iat"] = now.Unix() + 60; c["exp"] = now.Unix() }, false},
		{"exp_iat_skew_61_rejected", func(c map[string]any) { c["iat"] = now.Unix() + 60; c["exp"] = now.Unix() - 1 }, true},
		{"iat_auth_skew_60_ok", func(c map[string]any) { c["auth_time"] = now.Unix() + 60; c["iat"] = now.Unix() }, false},
		{"iat_auth_skew_61_rejected", func(c map[string]any) { c["auth_time"] = now.Unix() + 60; c["iat"] = now.Unix() - 1 }, true},
		{"exp_auth_skew_61_rejected", func(c map[string]any) {
			c["auth_time"] = now.Unix() + 60
			c["iat"] = now.Unix()
			c["exp"] = now.Unix() - 1
		}, true},
		{"conflicting_sub_userid", func(c map[string]any) { c["user_id"] = "other-uid" }, true},
		{"userid_fallback", func(c map[string]any) { delete(c, "sub"); c["user_id"] = "fallback-uid" }, false},
		{"invalid_sub_space", func(c map[string]any) { c["sub"] = "bad\u00a0uid"; delete(c, "user_id") }, true},
	} {
		claims := baseClaims()
		tc.mutate(claims)
		tok := r140SignRS256(t, privA, map[string]any{"alg": "RS256", "kid": "k1"}, claims)
		_, err := verifier.Verify(context.Background(), tok)
		if tc.wantErr && err == nil {
			t.Fatalf("%s: expected error, got nil", tc.name)
		}
		if !tc.wantErr && err != nil {
			t.Fatalf("%s: unexpected error: %v", tc.name, err)
		}
	}

	// IsEmailVerified fails closed on nil ctx, missing user, and unverified user.
	if IsEmailVerified(nil) || IsEmailVerified(context.Background()) || IsEmailVerified(WithUser(context.Background(), &User{UID: "u1", EmailVerified: false})) {
		t.Fatal("IsEmailVerified must fail closed")
	}
	if !IsEmailVerified(WithUser(context.Background(), &User{UID: "u1", EmailVerified: true})) {
		t.Fatal("IsEmailVerified returned false for verified user")
	}
}

func TestAuthHardenR140_SessionTTLHeadersAndCookieEdges(t *testing.T) {
	t.Parallel()

	// IsRequestHTTPS edge matrix.
	tlsReq := httptest.NewRequest(http.MethodGet, "http://example.invalid/api/items", nil)
	tlsReq.TLS = &tls.ConnectionState{}
	tlsReq.Header.Set("X-Forwarded-Proto", "http")
	if !IsRequestHTTPS(tlsReq) {
		t.Fatal("TLS connection must be treated as HTTPS even with X-Forwarded-Proto: http")
	}
	for _, tc := range []struct {
		name   string
		values []string
		want   bool
	}{
		{"empty", nil, false},
		{"https_chain", []string{"  HTTPS , http  "}, true},
		{"http_first", []string{"http, https"}, false},
		{"multi_header", []string{"https", "https"}, false},
		{"ctrl_char", []string{"https\r"}, false},
		{"nbsp_prefix", []string{"\u00a0https"}, false},
	} {
		r := httptest.NewRequest(http.MethodGet, "http://example.invalid/x", nil)
		for _, v := range tc.values {
			r.Header.Add("X-Forwarded-Proto", v)
		}
		if got := IsRequestHTTPS(r); got != tc.want {
			t.Fatalf("IsRequestHTTPS(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}

	// Cookie writer/request nil safety, ForceSecureCookie, and TTL clamping/fallback.
	secret := "dummy-r140-session-secret-0123456789abcdef"
	mgr, err := NewSessionManagerStrict("firebase", secret, nil)
	if err != nil {
		t.Fatalf("NewSessionManagerStrict: %v", err)
	}
	if err := mgr.SetSessionCookie(nil, nil, User{UID: "u1"}); err == nil {
		t.Fatal("SetSessionCookie(nil writer) succeeded, want error")
	}
	mgr.ClearSessionCookie(nil, nil) // must not panic

	mgr.TTL = 500 * time.Millisecond
	mgr.ForceSecureCookie = true
	rec := httptest.NewRecorder()
	if err := mgr.SetSessionCookie(rec, nil, User{UID: "u1"}); err != nil {
		t.Fatalf("SetSessionCookie(500ms, nil req): %v", err)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || cookies[0].MaxAge != 1 || !cookies[0].Secure || !cookies[0].HttpOnly {
		t.Fatalf("unexpected clamped cookie: %+v", cookies)
	}

	mgr.TTL = -5 * time.Second
	rec2 := httptest.NewRecorder()
	if err := mgr.SetSessionCookie(rec2, httptest.NewRequest(http.MethodGet, "http://example.invalid/", nil), User{UID: "u1"}); err != nil {
		t.Fatalf("SetSessionCookie(negative TTL): %v", err)
	}
	if got := rec2.Result().Cookies()[0].MaxAge; got != int(DefaultSessionTTL/time.Second) {
		t.Fatalf("negative TTL MaxAge = %d, want %d", got, int(DefaultSessionTTL/time.Second))
	}

	// VerifyTokenWithIssuedAt rejects tampered, extra-dot, empty-part, expired, negative iat_ns, and oversized tokens.
	now := time.Now().Unix()
	makeTok := func(payload map[string]any) string {
		raw, _ := json.Marshal(payload)
		enc := base64.RawURLEncoding.EncodeToString(raw)
		return enc + "." + mgr.signString(enc)
	}
	for _, bad := range []string{
		"",
		".sig",
		"payload.",
		"a.b.c",
		"bad\x00.sig",
		strings.Repeat("a", maxSessionTokenLen+1),
		makeTok(map[string]any{"uid": "u1", "exp": now}),
		makeTok(map[string]any{"uid": "u1", "exp": now + 300, "iat_ns": -1}),
		makeTok(map[string]any{"uid": "../bad", "exp": now + 300, "iat_ns": 1}),
	} {
		if _, _, err := mgr.VerifyTokenWithIssuedAt(bad); err == nil {
			t.Fatalf("VerifyTokenWithIssuedAt(%q) succeeded, want error", bad[:min(len(bad), 24)])
		}
	}
	// Non-canonical base64 padding bit in payload must be rejected even with valid HMAC.
	validRaw, _ := json.Marshal(map[string]any{"uid": "u1", "exp": now + 300, "iat_ns": 1})
	validEnc := base64.RawURLEncoding.EncodeToString(validRaw)
	if len(validEnc)%4 == 2 || len(validEnc)%4 == 3 {
		alphabet := "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
		lastIdx := strings.IndexByte(alphabet, validEnc[len(validEnc)-1])
		tamperedEnc := validEnc[:len(validEnc)-1] + string(alphabet[lastIdx^1])
		if _, _, err := mgr.VerifyTokenWithIssuedAt(tamperedEnc + "." + mgr.signString(tamperedEnc)); err == nil {
			t.Fatal("non-canonical base64 encoding accepted")
		}
	}
}

func TestAuthHardenR140_MiddlewareRevocationAndConcurrentRace(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
	priv, certPEM := r140MakeRSAKeyAndCert(t, 10, now.Add(-time.Hour), now.Add(2*time.Hour))

	var certFetches atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		certFetches.Add(1)
		time.Sleep(15 * time.Millisecond)
		w.Header().Set("Cache-Control", "max-age=600")
		_ = json.NewEncoder(w).Encode(map[string]string{"k-r140": certPEM})
	}))
	defer srv.Close()

	verifier := NewFirebaseVerifier("proj-r140")
	verifier.CertsURL = srv.URL
	verifier.HTTPClient = srv.Client()

	// Nil SessionManager injects DefaultUserID.
	var nilMgr *SessionManager
	nilHandler := nilMgr.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if db.UserIDFromContext(r.Context()) != db.DefaultUserID {
			t.Errorf("nilMgr UserID = %q, want default", db.UserIDFromContext(r.Context()))
		}
		w.WriteHeader(http.StatusOK)
	}))
	recNil := httptest.NewRecorder()
	nilHandler.ServeHTTP(recNil, httptest.NewRequest(http.MethodGet, "/api/items", nil))
	if recNil.Code != http.StatusOK {
		t.Fatalf("nilMgr status = %d, want 200", recNil.Code)
	}

	// Misconfigured firebase manager returns 503 on protected/nil-URL, passes public routes.
	badMgr := NewSessionManager("firebase", "short", verifier)
	badHandler := badMgr.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	nilURLReq := httptest.NewRequest(http.MethodGet, "/api/items", nil)
	nilURLReq.URL = nil
	recBadProtected := httptest.NewRecorder()
	badHandler.ServeHTTP(recBadProtected, nilURLReq)
	if recBadProtected.Code != http.StatusServiceUnavailable {
		t.Fatalf("badMgr nil URL status = %d, want 503", recBadProtected.Code)
	}
	recBadPublic := httptest.NewRecorder()
	badHandler.ServeHTTP(recBadPublic, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if recBadPublic.Code != http.StatusOK {
		t.Fatalf("badMgr /readyz status = %d, want 200", recBadPublic.Code)
	}

	// Configured manager: cookie revocation fallback to Bearer, clamped iatNs, and case-sensitive public bypass defense.
	secret := "dummy-r140-mw-session-secret-0123456789abcdef"
	var revokeBearer atomic.Bool
	mgr := NewSessionManager("firebase", secret, verifier)
	mgr.IsSessionRevoked = func(_ context.Context, uid string, iatNs int64) bool {
		if uid == "revoked-cookie-uid" {
			return true
		}
		if revokeBearer.Load() && iatNs == math.MaxInt64 {
			return true
		}
		return false
	}

	var gotUID string
	var gotFromBearer, gotFlagOK bool
	var gotIat int64
	inspect := mgr.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUID = db.UserIDFromContext(r.Context())
		gotFromBearer, gotFlagOK = AuthFromBearerFromContext(r.Context())
		gotIat, _ = SessionIssuedAtFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	}))

	// Valid cookie sets AuthFromBearer=false.
	goodCookieTok, err := mgr.SignToken(User{UID: "cookie-uid"})
	if err != nil {
		t.Fatalf("SignToken good: %v", err)
	}
	rCookie := httptest.NewRequest(http.MethodGet, "/api/auth/session", nil) // public route still attaches user
	rCookie.AddCookie(&http.Cookie{Name: SessionCookieName, Value: goodCookieTok})
	recC := httptest.NewRecorder()
	inspect.ServeHTTP(recC, rCookie)
	if recC.Code != http.StatusOK || gotUID != "cookie-uid" || !gotFlagOK || gotFromBearer {
		t.Fatalf("public route with cookie: code=%d uid=%q fb=%v ok=%v", recC.Code, gotUID, gotFromBearer, gotFlagOK)
	}

	// Mixed-case /API/auth/login must fail closed (401 without credentials).
	recCase := httptest.NewRecorder()
	inspect.ServeHTTP(recCase, httptest.NewRequest(http.MethodGet, "/API/auth/login", nil))
	if recCase.Code != http.StatusUnauthorized {
		t.Fatalf("/API/auth/login status = %d, want 401", recCase.Code)
	}

	// Revoked cookie + valid Bearer (with huge iat clamped to MaxInt64) succeeds via Bearer.
	revCookieTok, _ := mgr.SignToken(User{UID: "revoked-cookie-uid"})
	verifier.Now = func() time.Time { return now }
	bearerTok := r140SignRS256(t, priv, map[string]any{"alg": "RS256", "kid": "k-r140"}, map[string]any{
		"iss": "https://securetoken.google.com/proj-r140",
		"aud": "proj-r140",
		"sub": "bearer-uid",
		"exp": now.Unix() + 600,
		"iat": now.Unix(),
	})
	// Trigger singleflight refresh concurrently across 8 goroutines.
	var sfWG sync.WaitGroup
	for i := 0; i < 8; i++ {
		sfWG.Add(1)
		go func() {
			defer sfWG.Done()
			if _, err := verifier.Verify(context.Background(), bearerTok); err != nil {
				t.Errorf("concurrent Verify: %v", err)
			}
		}()
	}
	sfWG.Wait()
	if got := certFetches.Load(); got != 1 {
		t.Fatalf("singleflight cert fetches = %d, want 1", got)
	}

	rFallback := httptest.NewRequest(http.MethodGet, "/api/items", nil)
	rFallback.AddCookie(&http.Cookie{Name: SessionCookieName, Value: revCookieTok})
	rFallback.Header.Set("Authorization", "Bearer "+bearerTok)
	recFB := httptest.NewRecorder()
	inspect.ServeHTTP(recFB, rFallback)
	if recFB.Code != http.StatusOK || gotUID != "bearer-uid" || !gotFlagOK || !gotFromBearer || gotIat <= 0 {
		t.Fatalf("revoked cookie fallback: code=%d uid=%q fb=%v ok=%v iat=%d", recFB.Code, gotUID, gotFromBearer, gotFlagOK, gotIat)
	}

	// Revoked cookie + revoked Bearer (with overflow iat -> math.MaxInt64 clamp) -> 401.
	revokeBearer.Store(true)
	verifier.Now = func() time.Time { return time.Unix(math.MaxInt64-10, 0) }
	hugeIatTok := r140SignRS256(t, priv, map[string]any{"alg": "RS256", "kid": "k-r140"}, map[string]any{
		"iss": "https://securetoken.google.com/proj-r140",
		"aud": "proj-r140",
		"sub": "bearer-uid-max",
		"exp": int64(math.MaxInt64),
		"iat": int64(math.MaxInt64 - 20),
	})
	verifier.mu.Lock()
	verifier.expiresAt = time.Unix(math.MaxInt64, 0)
	verifier.mu.Unlock()

	rBothRev := httptest.NewRequest(http.MethodGet, "/api/items", nil)
	rBothRev.AddCookie(&http.Cookie{Name: SessionCookieName, Value: revCookieTok})
	rBothRev.Header.Set("Authorization", "Bearer "+hugeIatTok)
	recBR := httptest.NewRecorder()
	inspect.ServeHTTP(recBR, rBothRev)
	if recBR.Code != http.StatusUnauthorized {
		t.Fatalf("revoked cookie + revoked clamped bearer status = %d, want 401", recBR.Code)
	}

	// Concurrent Middleware + SignToken + VerifyTokenWithIssuedAt + Set/ClearSessionCookie under -race.
	verifier.Now = func() time.Time { return now }
	verifier.mu.Lock()
	verifier.expiresAt = now.Add(time.Hour)
	verifier.mu.Unlock()
	revokeBearer.Store(false)
	okHandler := mgr.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	var raceWG sync.WaitGroup
	for i := 0; i < 8; i++ {
		raceWG.Add(1)
		go func() {
			defer raceWG.Done()
			for j := 0; j < 20; j++ {
				tok, sErr := mgr.SignToken(User{UID: "race-uid"})
				if sErr != nil {
					t.Errorf("SignToken: %v", sErr)
					return
				}
				if _, _, vErr := mgr.VerifyTokenWithIssuedAt(tok); vErr != nil {
					t.Errorf("VerifyTokenWithIssuedAt: %v", vErr)
					return
				}
				rr := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodGet, "/api/items", nil)
				req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: tok})
				okHandler.ServeHTTP(rr, req)
				if rr.Code != http.StatusOK {
					t.Errorf("okHandler cookie status = %d", rr.Code)
					return
				}
				_ = mgr.SetSessionCookie(httptest.NewRecorder(), req, User{UID: "race-uid"})
				mgr.ClearSessionCookie(httptest.NewRecorder(), req)
			}
		}()
	}
	raceWG.Wait()
}

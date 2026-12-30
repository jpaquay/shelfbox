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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/db"
)

func TestSessionTokenLengthAndConcurrentVerify(t *testing.T) {
	secret := strings.Repeat("k", MinSessionSecretBytes)
	mgr := NewSessionManager("firebase", secret, nil)

	// Oversized session token rejected directly by VerifyTokenWithIssuedAt.
	oversized := strings.Repeat("a", maxSessionTokenLen) + ".sig"
	if _, _, err := mgr.VerifyTokenWithIssuedAt(oversized); err == nil {
		t.Fatal("expected oversized session token to be rejected")
	}

	// Oversized session cookie ignored cleanly by userFromRequestDetailed.
	req := httptest.NewRequest(http.MethodGet, "/api/items", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: oversized})
	if u, _, ok := mgr.UserFromRequestWithSource(req); ok || u != nil {
		t.Fatalf("expected oversized session cookie to be rejected, got u=%+v ok=%v", u, ok)
	}

	// Valid session token round-trip works concurrently under -race.
	const workers = 16
	const iters = 25
	var wg sync.WaitGroup
	errs := make(chan string, workers)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			uid := "user-race-" + string(rune('a'+(id%26)))
			for i := 0; i < iters; i++ {
				tok, err := mgr.SignToken(User{UID: uid, EmailVerified: true})
				if err != nil {
					errs <- "SignToken: " + err.Error()
					return
				}
				got, iatNs, err := mgr.VerifyTokenWithIssuedAt(tok)
				if err != nil || got == nil || got.UID != uid || iatNs <= 0 {
					errs <- "VerifyTokenWithIssuedAt mismatch"
					return
				}
				r := httptest.NewRequest(http.MethodGet, "/api/items", nil)
				r.AddCookie(&http.Cookie{Name: SessionCookieName, Value: tok})
				rec := httptest.NewRecorder()
				var seenUID string
				mgr.Middleware(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
					seenUID = db.UserIDFromContext(req.Context())
					rw.WriteHeader(http.StatusOK)
				})).ServeHTTP(rec, r)
				if rec.Code != http.StatusOK || seenUID != uid {
					errs <- "Middleware mismatch"
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatal(e)
	}
}

func TestAuthorizationHeaderBoundaries(t *testing.T) {
	const projectID = "shelfbox-hdr-bounds"
	certPEM, validJWT := generateTestCertAndJWT(t, projectID, "kid-hb", "uid-hb", time.Hour)

	var certHits atomic.Int32
	certsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		certHits.Add(1)
		w.Header().Set("Cache-Control", "public, max-age=300")
		_ = json.NewEncoder(w).Encode(map[string]string{"kid-hb": certPEM})
	}))
	defer certsSrv.Close()

	verifier := NewFirebaseVerifier(projectID)
	verifier.CertsURL = certsSrv.URL
	verifier.HTTPClient = certsSrv.Client()
	mgr := NewSessionManager("firebase", strings.Repeat("s", MinSessionSecretBytes), verifier)

	t.Run("oversized bearer token rejected before hitting cert endpoint", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/items", nil)
		req.Header.Set("Authorization", "Bearer "+strings.Repeat("x", maxIDTokenLen+1))
		if _, _, ok := mgr.UserFromRequestWithSource(req); ok {
			t.Fatal("expected oversized Bearer token to be rejected")
		}
		if got := certHits.Load(); got != 0 {
			t.Fatalf("expected 0 cert fetches for oversized Bearer token, got %d", got)
		}
	})

	t.Run("non-bearer and malformed auth schemes rejected", func(t *testing.T) {
		for _, hdr := range []string{
			"",
			"Basic dXNlcjpwYXNz",
			"Token " + validJWT,
			"Bearer",
			"Bearer ",
			"Bearer\t" + validJWT,
			"Bearer" + validJWT,
		} {
			req := httptest.NewRequest(http.MethodGet, "/api/items", nil)
			if hdr != "" {
				req.Header.Set("Authorization", hdr)
			}
			if _, _, ok := mgr.UserFromRequestWithSource(req); ok {
				t.Fatalf("expected Authorization header %q to be rejected", hdr[:min(len(hdr), 20)])
			}
		}
	})

	t.Run("ambiguous duplicate Authorization headers rejected", func(t *testing.T) {
		cases := [][]string{
			{"Bearer " + validJWT, "Bearer " + validJWT},
			{"Bearer " + validJWT, "Bearer invalid.jwt.token"},
			{"Bearer invalid.jwt.token", "Bearer " + validJWT},
		}
		for _, vals := range cases {
			req := httptest.NewRequest(http.MethodGet, "/api/items", nil)
			for _, v := range vals {
				req.Header.Add("Authorization", v)
			}
			if _, _, ok := mgr.UserFromRequestWithSource(req); ok {
				t.Fatalf("expected duplicate Authorization headers (%d) to be rejected", len(vals))
			}
		}
	})

	t.Run("mixed-case bearer accepted and cookie precedence preserved", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/items", nil)
		req.Header.Set("Authorization", "  BeArEr "+validJWT+"  ")
		u, fromBearer, ok := mgr.UserFromRequestWithSource(req)
		if !ok || !fromBearer || u == nil || u.UID != "uid-hb" {
			t.Fatalf("expected valid mixed-case Bearer auth, got u=%+v fromBearer=%v ok=%v", u, fromBearer, ok)
		}

		// Valid cookie takes precedence over valid Bearer (fromBearer == false).
		cookieTok, err := mgr.SignToken(User{UID: "uid-cookie"})
		if err != nil {
			t.Fatalf("SignToken: %v", err)
		}
		reqBoth := httptest.NewRequest(http.MethodGet, "/api/items", nil)
		reqBoth.AddCookie(&http.Cookie{Name: SessionCookieName, Value: cookieTok})
		reqBoth.Header.Set("Authorization", "Bearer "+validJWT)
		u2, fromBearer2, ok2 := mgr.UserFromRequestWithSource(reqBoth)
		if !ok2 || fromBearer2 || u2 == nil || u2.UID != "uid-cookie" {
			t.Fatalf("expected cookie precedence with fromBearer=false, got u=%+v fromBearer=%v ok=%v", u2, fromBearer2, ok2)
		}

		// Oversized cookie falls through to valid Bearer token.
		reqBigCookie := httptest.NewRequest(http.MethodGet, "/api/items", nil)
		reqBigCookie.AddCookie(&http.Cookie{Name: SessionCookieName, Value: strings.Repeat("c", maxSessionTokenLen+10)})
		reqBigCookie.Header.Set("Authorization", "Bearer "+validJWT)
		u3, fromBearer3, ok3 := mgr.UserFromRequestWithSource(reqBigCookie)
		if !ok3 || !fromBearer3 || u3 == nil || u3.UID != "uid-hb" {
			t.Fatalf("expected fallthrough to Bearer after oversized cookie, got u=%+v fromBearer=%v ok=%v", u3, fromBearer3, ok3)
		}
	})

	t.Run("concurrent middleware verification with cookies and bearer headers", func(t *testing.T) {
		cookieTok, err := mgr.SignToken(User{UID: "uid-conc-cookie"})
		if err != nil {
			t.Fatalf("SignToken: %v", err)
		}
		mgr.IsSessionRevoked = func(_ context.Context, uid string, _ int64) bool {
			return uid == "never-revoked"
		}
		t.Cleanup(func() { mgr.IsSessionRevoked = nil })

		h := mgr.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		var wg sync.WaitGroup
		var badCount atomic.Int32
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				for j := 0; j < 20; j++ {
					req := httptest.NewRequest(http.MethodGet, "/api/items", nil)
					want := http.StatusOK
					switch (idx + j) % 4 {
					case 0:
						req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: cookieTok})
					case 1:
						req.Header.Set("Authorization", "Bearer "+validJWT)
					case 2:
						req.Header.Add("Authorization", "Bearer "+validJWT)
						req.Header.Add("Authorization", "Bearer extra")
						want = http.StatusUnauthorized
					case 3:
						req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: strings.Repeat("z", maxSessionTokenLen+1)})
						want = http.StatusUnauthorized
					}
					rec := httptest.NewRecorder()
					h.ServeHTTP(rec, req)
					if rec.Code != want {
						badCount.Add(1)
					}
				}
			}(i)
		}
		wg.Wait()
		if got := badCount.Load(); got != 0 {
			t.Fatalf("expected 0 unexpected statuses in concurrent auth test, got %d", got)
		}
	})
}

type failingAuthRandReader struct{}

func (failingAuthRandReader) Read([]byte) (int, error) {
	return 0, errors.New("entropy error")
}

func TestAuthHardeningBoundsAndNilGuards(t *testing.T) {
	// Nil request safety
	if IsRequestHTTPS(nil) {
		t.Fatal("expected IsRequestHTTPS(nil) == false")
	}
	mgr := NewSessionManager("firebase", strings.Repeat("a", MinSessionSecretBytes), nil)
	if u, fb, ok := mgr.UserFromRequestWithSource(nil); ok || fb || u != nil {
		t.Fatalf("expected nil request rejected, got u=%+v fb=%v ok=%v", u, fb, ok)
	}

	// Whitespace-only ProjectID rejected
	wsVerifier := &FirebaseVerifier{ProjectID: "   \t  "}
	if _, err := wsVerifier.Verify(context.Background(), "a.b.c"); err == nil {
		t.Fatal("expected whitespace-only ProjectID to be rejected")
	}

	// Case-insensitive / whitespace-padded AuthMode enforced consistently
	if err := ValidateSessionSecret("  FIREBASE ", "short"); !errors.Is(err, ErrInvalidSessionSecret) {
		t.Fatalf("expected ValidateSessionSecret to reject padded FIREBASE mode, got %v", err)
	}
	upperMgr := &SessionManager{AuthMode: "  FIREBASE ", secret: []byte("short")}
	if _, err := upperMgr.SignToken(User{UID: "u1"}); !errors.Is(err, ErrInvalidSessionSecret) {
		t.Fatalf("expected SignToken to reject short secret, got %v", err)
	}
	rec := httptest.NewRecorder()
	upperMgr.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/items", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 for misconfigured FIREBASE middleware, got %d", rec.Code)
	}

	// Short secret rejected in SignToken even in none mode when struct constructed directly
	shortNone := &SessionManager{AuthMode: "none", secret: []byte("short")}
	if _, err := shortNone.SignToken(User{UID: "u1"}); !errors.Is(err, ErrInvalidSessionSecret) {
		t.Fatalf("expected SignToken to reject short secret in none mode, got %v", err)
	}

	// Ephemeral secret generation failure fails closed
	origReader := rand.Reader
	rand.Reader = failingAuthRandReader{}
	failMgr := NewSessionManager("none", "", nil)
	rand.Reader = origReader
	if failMgr.Err() == nil {
		t.Fatal("expected NewSessionManager to fail closed when rand.Read fails")
	}
	if _, err := failMgr.SignToken(User{UID: "u1"}); err == nil {
		t.Fatal("expected SignToken to fail when rand.Read failed")
	}

	// Negative iat claim rejected and refreshKeys skips bad kids, inverted validity, and weak RSA (<2048) keys
	now := time.Now()
	validPriv, validPEM := makeTestRSACert(t, now)
	weakPriv, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatalf("rsa.GenerateKey(1024): %v", err)
	}
	weakTmpl := x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "weak"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(time.Hour),
	}
	weakDER, err := x509.CreateCertificate(rand.Reader, &weakTmpl, &weakTmpl, &weakPriv.PublicKey, weakPriv)
	if err != nil {
		t.Fatalf("CreateCertificate(weak): %v", err)
	}
	weakPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: weakDER}))

	invTmpl := x509.Certificate{
		SerialNumber: big.NewInt(3),
		Subject:      pkix.Name{CommonName: "inverted"},
		NotBefore:    now.Add(time.Hour),
		NotAfter:     now.Add(-time.Hour),
	}
	invDER, err := x509.CreateCertificate(rand.Reader, &invTmpl, &invTmpl, &validPriv.PublicKey, validPriv)
	if err != nil {
		t.Fatalf("CreateCertificate(inv): %v", err)
	}
	invPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: invDER}))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=300")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"   ":                    validPEM,
			"bad\nkid":               validPEM,
			strings.Repeat("k", 300): validPEM,
			"weak-kid":               weakPEM,
			"inv-kid":                invPEM,
			"good-kid":               validPEM,
		})
	}))
	defer srv.Close()

	const proj = "proj-bounds-hard"
	v := NewFirebaseVerifier("  " + proj + "  ")
	v.CertsURL = srv.URL
	v.HTTPClient = srv.Client()

	if err := v.refreshKeys(context.Background()); err != nil {
		t.Fatalf("refreshKeys: %v", err)
	}
	v.mu.RLock()
	keyCount := len(v.keys)
	_, hasGood := v.keys["good-kid"]
	v.mu.RUnlock()
	if keyCount != 1 || !hasGood {
		t.Fatalf("expected only good-kid cached, got count=%d hasGood=%v", keyCount, hasGood)
	}

	negIatJWT := signCustomJWT(t, validPriv, map[string]any{"alg": "RS256", "kid": "good-kid"}, map[string]any{
		"iss": "https://securetoken.google.com/" + proj,
		"aud": proj,
		"sub": "uid-neg-iat",
		"iat": -10,
		"exp": now.Unix() + 3600,
	})
	if _, err := v.Verify(context.Background(), negIatJWT); err == nil {
		t.Fatal("expected negative iat JWT to be rejected")
	}

	// Concurrent Verify against cached valid key succeeds cleanly under -race
	goodJWT := signCustomJWT(t, validPriv, map[string]any{"alg": "RS256", "kid": "good-kid"}, map[string]any{
		"iss": "https://securetoken.google.com/" + proj,
		"aud": proj,
		"sub": "uid-race-good",
		"iat": now.Unix() - 5,
		"exp": now.Unix() + 3600,
	})
	var wg sync.WaitGroup
	var verifyErrs atomic.Int32
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if u, err := v.Verify(context.Background(), goodJWT); err != nil || u == nil || u.UID != "uid-race-good" {
					verifyErrs.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	if got := verifyErrs.Load(); got != 0 {
		t.Fatalf("expected 0 concurrent verify errors, got %d", got)
	}
}

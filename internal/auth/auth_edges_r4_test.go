package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestAuthEdgesR4_FirebaseVerifierConcurrentRefresh(t *testing.T) {
	priv := r3TestPrivateKey(t)
	now := time.Now().UTC()
	v := NewFirebaseVerifier("proj-r4")
	v.Now = func() time.Time { return now }
	certPEM := r3SelfSignedPEM(t, priv, now.Add(-time.Hour), now.Add(time.Hour))
	v.HTTPClient = &http.Client{
		Transport: r3RoundTripFunc(func(req *http.Request) (*http.Response, error) {
			keys := map[string]string{
				"kid-r4": certPEM,
			}
			body, _ := json.Marshal(keys)
			return r3JSONResponse(http.StatusOK, string(body), "max-age=3600"), nil
		}),
	}

	claims := r3ValidClaims("proj-r4", now)
	jwtStr := r3SignJWT(t, priv, map[string]string{"alg": "RS256", "kid": "kid-r4"}, claims)

	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			u, err := v.Verify(ctx, jwtStr)
			if err != nil {
				errs <- err
			} else if u == nil || u.UID != "user-r3-1" {
				errs <- errors.New("invalid user extracted")
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent verify error: %v", err)
	}
}

func TestAuthEdgesR4_SessionManagerRaceAndBoundary(t *testing.T) {
	secret := strings.Repeat("a", 32)
	mgr := NewSessionManager("firebase", secret, nil)
	tok, err := mgr.SignToken(User{UID: "user-r4-concurrent", EmailVerified: true})
	if err != nil {
		t.Fatalf("SignToken: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: tok})

	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			u, ok := mgr.UserFromRequest(req)
			if !ok || u == nil || u.UID != "user-r4-concurrent" {
				t.Errorf("UserFromRequest failed: ok=%v u=%v", ok, u)
			}
		}()
	}
	wg.Wait()
}

func TestAuthEdgesR4_ContextAndHelpers(t *testing.T) {
	ctx := context.Background()
	if UserFromContext(ctx) != nil {
		t.Error("expected nil user")
	}
	if IsEmailVerified(ctx) {
		t.Error("expected false email verified")
	}
	if _, ok := AuthFromBearerFromContext(ctx); ok {
		t.Error("expected false ok for auth from bearer")
	}
	if _, ok := SessionIssuedAtFromContext(ctx); ok {
		t.Error("expected false ok for session issued at")
	}
}

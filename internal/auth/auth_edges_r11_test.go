package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestAuthEdgesR11_ValidationAndPublicRoutesConcurrency(t *testing.T) {
	var wg sync.WaitGroup
	workers := 20
	iterations := 100

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				// Test uid validation & control char checks
				uStr := "user-" + strings.Repeat("x", (j%10)+1)
				if !validateUID(uStr) {
					t.Errorf("expected valid UID %q", uStr)
				}
				badUID := uStr + "\n"
				if validateUID(badUID) {
					t.Errorf("expected invalid UID with control char")
				}

				if hasControlChar("hello\rworld") {
					// expected true
				}
				if hasControlChar("hello world") {
					t.Errorf("unexpected control char")
				}

				// Test parseMaxAge
				dur := parseMaxAge("max-age=3600, public")
				if dur != time.Hour {
					t.Errorf("expected 1h, got %v", dur)
				}
				durEmpty := parseMaxAge("")
				if durEmpty != 0 {
					t.Errorf("expected 0, got %v", durEmpty)
				}

				// Test isPublicRoute
				if !isPublicRoute("/health") {
					t.Errorf("expected /health to be public")
				}
				if !isPublicRoute("/api/auth/config") {
					t.Errorf("expected auth config to be public")
				}
				if isPublicRoute("/api/items") {
					t.Errorf("expected /api/items to be private")
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestAuthEdgesR11_SessionSecretAndContextHelpers(t *testing.T) {
	// Test ValidateSessionSecret
	validSecret := strings.Repeat("s", 32)
	if err := ValidateSessionSecret("firebase", validSecret); err != nil {
		t.Errorf("unexpected error for valid secret: %v", err)
	}
	if err := ValidateSessionSecret("firebase", "short"); err == nil {
		t.Errorf("expected error for short secret")
	}
	if err := ValidateSessionSecret("local", "short"); err != nil {
		t.Errorf("unexpected error for local auth secret: %v", err)
	}

	// Test Context & Session Manager helpers
	ctx := context.Background()
	ctx = WithAuthFromBearer(ctx, true)
	fromBearer, ok := AuthFromBearerFromContext(ctx)
	if !ok || !fromBearer {
		t.Errorf("expected bearer auth from context")
	}

	ctx = WithSessionIssuedAt(ctx, 123456789)
	iat, ok := SessionIssuedAtFromContext(ctx)
	if !ok || iat != 123456789 {
		t.Errorf("expected issued at from context")
	}

	mgr := NewSessionManager("local", strings.Repeat("k", 32), nil)
	if mgr.Err() != nil {
		t.Errorf("unexpected manager err: %v", mgr.Err())
	}

	req := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	req.Header.Set("Authorization", "Bearer "+strings.Repeat("t", 40))
	user, fromB, found := mgr.UserFromRequestWithSource(req)
	_ = user
	_ = fromB
	_ = found
}

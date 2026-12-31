package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestAuthEdgesR12_MalformedTokensAndHeaders(t *testing.T) {
	secret := strings.Repeat("c", 32)
	mgr := NewSessionManager("none", secret, nil)

	// Test malformed session tokens
	malformedTokens := []string{
		"",
		"not-a-jwt",
		"header.payload",
		"header.payload.signature.extra",
		strings.Repeat("a", 100),
	}

	for _, tok := range malformedTokens {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: tok})
		if u, ok := mgr.UserFromRequest(req); ok || u != nil {
			t.Errorf("expected rejection of malformed token %q", tok)
		}
	}

	// Test authorization bearer edge cases
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "InvalidScheme token123")
	if fromBearer, ok := AuthFromBearerFromContext(req.Context()); ok || fromBearer {
		t.Error("expected invalid scheme to be rejected")
	}

	req.Header.Set("Authorization", "Bearer   ")
	if fromBearer, ok := AuthFromBearerFromContext(req.Context()); ok || fromBearer {
		t.Error("expected empty bearer token to be rejected")
	}
}

func TestAuthEdgesR12_ConcurrentVerifierAndContextStress(t *testing.T) {
	v := NewFirebaseVerifier("proj-r12")
	var wg sync.WaitGroup
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			ctx := context.Background()
			_ = UserFromContext(ctx)
			_ = IsEmailVerified(ctx)
			_, _ = v.Verify(ctx, strings.Repeat("x", 50))
		}(i)
	}
	wg.Wait()
}

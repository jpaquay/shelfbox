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

func TestAuthEdgesR23_SessionManagerAdvancedEdges(t *testing.T) {
	// 1. SessionManager with various modes and invalid/edge secrets
	secret := strings.Repeat("s", 32)
	mgr := NewSessionManager("cookie", secret, nil)
	if mgr.Err() != nil {
		t.Errorf("unexpected error for valid cookie session manager: %v", mgr.Err())
	}

	bearerMgr := NewSessionManager("bearer", secret, nil)
	if bearerMgr.Err() != nil {
		t.Errorf("unexpected error for bearer session manager")
	}

	// 2. Nil SessionManager safety
	var nilMgr *SessionManager
	if nilMgr.Err() != nil {
		t.Errorf("expected nil error for nil session manager")
	}
	if UserFromContext(context.Background()) != nil {
		t.Errorf("expected nil user from empty context")
	}
	if _, _, ok := nilMgr.UserFromRequestWithSource(nil); ok {
		t.Errorf("expected false from nil manager UserFromRequestWithSource")
	}

	// 3. Concurrency test across multiple goroutines
	var wg sync.WaitGroup
	const workers = 24
	const iterations = 100

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				uid := "user-" + strings.Repeat("u", (workerID%4)+1)
				user := User{
					UID:           uid,
					Email:         uid + "@example.com",
					EmailVerified: true,
				}
				tok, err := mgr.SignToken(user)
				if err != nil {
					t.Errorf("SignToken failed: %v", err)
					return
				}
				parsed, issuedAt, err := mgr.VerifyTokenWithIssuedAt(tok)
				if err != nil || parsed == nil || issuedAt == 0 {
					t.Errorf("VerifyTokenWithIssuedAt failed: err=%v parsed=%v", err, parsed)
				}

				req := httptest.NewRequest(http.MethodGet, "/api/items", nil)
				req.AddCookie(&http.Cookie{
					Name:  SessionCookieName,
					Value: tok,
				})
				u, fromBearer, ok := mgr.UserFromRequestWithSource(req)
				if !ok || u == nil || fromBearer {
					t.Errorf("UserFromRequestWithSource failed: ok=%v u=%v fromBearer=%v", ok, u, fromBearer)
				}

				// Test context helpers
				ctx := WithAuthFromBearer(context.Background(), j%2 == 0)
				_, _ = AuthFromBearerFromContext(ctx)
				ctx = WithSessionIssuedAt(ctx, time.Now().Unix())
				_, _ = SessionIssuedAtFromContext(ctx)
			}
		}(i)
	}
	wg.Wait()
}

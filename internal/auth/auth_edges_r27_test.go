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

func TestAuthEdgesR27_AdvancedConcurrencyAndSessionStress(t *testing.T) {
	secret := strings.Repeat("a", 32)
	mgr := NewSessionManager("cookie", secret, nil)
	if mgr.Err() != nil {
		t.Fatalf("unexpected error: %v", mgr.Err())
	}

	var wg sync.WaitGroup
	const workers = 24
	const iterations = 150

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				uid := "user-r27-" + strings.Repeat("x", (workerID%4)+1)
				user := User{
					UID:           uid,
					Email:         uid + "@example.com",
					EmailVerified: true,
					Name:          "R27 Test User",
				}
				tok, err := mgr.SignToken(user)
				if err != nil {
					t.Errorf("SignToken failed: %v", err)
					return
				}

				parsed, issuedAt, err := mgr.VerifyTokenWithIssuedAt(tok)
				if err != nil || parsed == nil || issuedAt == 0 {
					t.Errorf("VerifyTokenWithIssuedAt failed: err=%v", err)
				}

				req := httptest.NewRequest(http.MethodGet, "/api/items", nil)
				req.AddCookie(&http.Cookie{
					Name:  SessionCookieName,
					Value: tok,
				})

				u, fromBearer, ok := mgr.UserFromRequestWithSource(req)
				if !ok || u == nil || fromBearer {
					t.Errorf("UserFromRequestWithSource failed: ok=%v fromBearer=%v", ok, fromBearer)
				}

				ctx := WithAuthFromBearer(context.Background(), j%2 == 0)
				_, _ = AuthFromBearerFromContext(ctx)

				ctx = WithSessionIssuedAt(ctx, time.Now().UnixNano())
				_, _ = SessionIssuedAtFromContext(ctx)
			}
		}(i)
	}
	wg.Wait()
}

package auth

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestAuthEdgesR30_AdvancedSessionAndVerifierStress(t *testing.T) {
	secret := strings.Repeat("b", 32)
	mgr := NewSessionManager("cookie", secret, nil)
	if mgr.Err() != nil {
		t.Fatalf("unexpected error: %v", mgr.Err())
	}

	var wg sync.WaitGroup
	const workers = 16
	const iterations = 100

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				uid := "r30-user-" + strings.Repeat("a", (workerID%3)+1)
				user := User{
					UID:           uid,
					Email:         uid + "@shelfbox.test",
					EmailVerified: true,
					Name:          "Round 30 User",
				}
				tok, err := mgr.SignToken(user)
				if err != nil {
					t.Errorf("SignToken error: %v", err)
					return
				}

				parsed, issuedAt, err := mgr.VerifyTokenWithIssuedAt(tok)
				if err != nil || parsed == nil || parsed.UID != uid || issuedAt == 0 {
					t.Errorf("VerifyTokenWithIssuedAt failed: err=%v uid=%v issuedAt=%v", err, parsed, issuedAt)
				}

				req := httptest.NewRequest(http.MethodGet, "/api/items", nil)
				req.AddCookie(&http.Cookie{
					Name:  SessionCookieName,
					Value: tok,
				})

				extracted, fromBearer, ok := mgr.UserFromRequestWithSource(req)
				if !ok || extracted == nil || extracted.UID != uid || fromBearer {
					t.Errorf("UserFromRequestWithSource mismatch: ok=%v fromBearer=%v uid=%v", ok, fromBearer, extracted)
				}
			}
		}(i)
	}
	wg.Wait()
}

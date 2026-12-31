package auth

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestAuthEdgesR19_SessionAndVerifierStress(t *testing.T) {
	secret := strings.Repeat("a", 32)
	mgr := NewSessionManager("none", secret, nil)

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			user := User{
				UID:           "user-" + strings.Repeat("u", (id%5)+1),
				Email:         "user@example.com",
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
		}(i)
	}
	wg.Wait()
}

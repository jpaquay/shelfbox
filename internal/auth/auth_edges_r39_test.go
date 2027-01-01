package auth

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/jpaquay/shelfbox/internal/db"
)

func TestAuthEdgesR39_ConcurrentSessionAndMiddlewareStress(t *testing.T) {
	secret := strings.Repeat("r39-session-secret-bytes-", 2)
	if len(secret) < MinSessionSecretBytes {
		secret = strings.Repeat("k", MinSessionSecretBytes)
	}
	mgr := NewSessionManager("firebase", secret, nil)
	if mgr.Err() != nil {
		t.Fatalf("unexpected session manager error: %v", mgr.Err())
	}

	const workers = 16
	const iterations = 40
	var wg sync.WaitGroup
	errCh := make(chan string, workers*2)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(wid int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				uid := "user-r39-" + string(rune('a'+(wid%26)))
				user := User{
					UID:           uid,
					Email:         uid + "@shelfbox.test",
					EmailVerified: true,
				}
				tok, err := mgr.SignToken(user)
				if err != nil {
					errCh <- "SignToken: " + err.Error()
					return
				}

				gotUser, iat, err := mgr.VerifyTokenWithIssuedAt(tok)
				if err != nil || gotUser == nil || gotUser.UID != uid || iat <= 0 {
					errCh <- "VerifyTokenWithIssuedAt failed"
					return
				}

				req := httptest.NewRequest(http.MethodGet, "/api/items", nil)
				req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: tok})
				rec := httptest.NewRecorder()

				var seenUID string
				handler := mgr.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					seenUID = db.UserIDFromContext(r.Context())
					w.WriteHeader(http.StatusOK)
				}))
				handler.ServeHTTP(rec, req)

				if rec.Code != http.StatusOK || seenUID != uid {
					errCh <- "Middleware context or response mismatch"
					return
				}
			}
		}(w)
	}

	wg.Wait()
	close(errCh)
	for errMsg := range errCh {
		t.Fatalf("concurrent auth race test error: %s", errMsg)
	}
}

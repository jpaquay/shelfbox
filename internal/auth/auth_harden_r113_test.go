package auth

import (
	"errors"
	"sync"
	"testing"
)

func TestAuthHardenR113Edges(t *testing.T) {
	secret := "dummy-session-secret-r113-0123456789"
	mgr := NewSessionManager("firebase", secret, nil)

	if err := ValidateSessionSecret("firebase", "\u0081"+secret); !errors.Is(err, ErrInvalidSessionSecret) {
		t.Fatalf("ValidateSessionSecret with C1 control = %v, want ErrInvalidSessionSecret", err)
	}

	user := User{UID: "user-r113-test", Email: "r113@example.com", EmailVerified: true}
	tok, err := mgr.SignToken(user)
	if err != nil {
		t.Fatalf("SignToken: %v", err)
	}

	u, err := mgr.VerifyToken(tok)
	if err != nil {
		t.Fatalf("VerifyToken: %v", err)
	}
	if u.UID != user.UID {
		t.Fatalf("VerifyToken mismatch: uid=%q", u.UID)
	}
}

func TestAuthHardenR113ConcurrentRace(t *testing.T) {
	secret := "dummy-session-secret-r113-0123456789"
	mgr := NewSessionManager("none", secret, nil)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				user := User{UID: "user-r113-race", EmailVerified: true}
				tok, err := mgr.SignToken(user)
				if err != nil {
					continue
				}
				_, err = mgr.VerifyToken(tok)
				if err != nil {
					t.Errorf("VerifyToken error under race: %v", err)
				}
				_, _ = isPublicRoute("/healthz"), id
			}
		}(i)
	}
	wg.Wait()
}

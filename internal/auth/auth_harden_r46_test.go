package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestAuthContextHelpersNilGuardR46(t *testing.T) {
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			ctx1 := WithUser(nil, &User{UID: "uid-r46"}) //nolint:staticcheck
			if u := UserFromContext(ctx1); u == nil || u.UID != "uid-r46" {
				t.Errorf("WithUser(nil) unexpected user: %+v", u)
			}
			ctx2 := WithAuthFromBearer(nil, id%2 == 0) //nolint:staticcheck
			if fb, ok := AuthFromBearerFromContext(ctx2); !ok || fb != (id%2 == 0) {
				t.Errorf("WithAuthFromBearer(nil) unexpected value: fb=%v ok=%v", fb, ok)
			}
			ctx3 := WithSessionIssuedAt(nil, 123456) //nolint:staticcheck
			if ts, ok := SessionIssuedAtFromContext(ctx3); !ok || ts != 123456 {
				t.Errorf("WithSessionIssuedAt(nil) unexpected value: ts=%d ok=%v", ts, ok)
			}
		}(i)
	}
	wg.Wait()
}

func TestFirebaseVerifierSingleflightCallerCancelDoesNotFailPeerR46(t *testing.T) {
	const projectID = "shelfbox-r46-proj"
	certPEM, validJWT := generateTestCertAndJWT(t, projectID, "kid-r46", "uid-r46", time.Hour)

	started := make(chan struct{})
	release := make(chan struct{})
	var fetches atomic.Int32
	certsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if fetches.Add(1) == 1 {
			close(started)
			<-release
		}
		w.Header().Set("Cache-Control", "public, max-age=300")
		_ = json.NewEncoder(w).Encode(map[string]string{"kid-r46": certPEM})
	}))
	defer certsSrv.Close()

	verifier := NewFirebaseVerifier(projectID)
	verifier.CertsURL = certsSrv.URL
	verifier.HTTPClient = certsSrv.Client()

	ctxA, cancelA := context.WithCancel(context.Background())
	errChA := make(chan error, 1)
	go func() {
		_, err := verifier.Verify(ctxA, validJWT)
		errChA <- err
	}()

	<-started

	errChB := make(chan error, 1)
	go func() {
		u, err := verifier.Verify(context.Background(), validJWT)
		if err == nil && (u == nil || u.UID != "uid-r46") {
			errChB <- context.DeadlineExceeded
			return
		}
		errChB <- err
	}()

	// Cancel caller A while the shared fetch is still blocked.
	cancelA()
	if err := <-errChA; err != context.Canceled {
		t.Fatalf("caller A err = %v, want context.Canceled", err)
	}

	close(release)
	if err := <-errChB; err != nil {
		t.Fatalf("caller B unexpectedly failed when peer canceled: %v", err)
	}
	if got := fetches.Load(); got != 1 {
		t.Fatalf("expected single coalesced fetch, got %d", got)
	}
}

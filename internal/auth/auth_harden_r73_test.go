package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestIsRequestHTTPSRejectsConflictingHeadersAndControlCharsR73(t *testing.T) {
	multiReq := httptest.NewRequest(http.MethodGet, "/api/items", nil)
	multiReq.Header.Add("X-Forwarded-Proto", "https")
	multiReq.Header.Add("X-Forwarded-Proto", "http")
	if IsRequestHTTPS(multiReq) {
		t.Fatal("expected multiple X-Forwarded-Proto header lines to fail closed")
	}

	multiBothHTTPS := httptest.NewRequest(http.MethodGet, "/api/items", nil)
	multiBothHTTPS.Header.Add("X-Forwarded-Proto", "https")
	multiBothHTTPS.Header.Add("X-Forwarded-Proto", "https")
	if IsRequestHTTPS(multiBothHTTPS) {
		t.Fatal("expected duplicate X-Forwarded-Proto header lines to fail closed")
	}

	crlfReq := httptest.NewRequest(http.MethodGet, "/api/items", nil)
	crlfReq.Header["X-Forwarded-Proto"] = []string{"https\r\n"}
	if IsRequestHTTPS(crlfReq) {
		t.Fatal("expected control-char X-Forwarded-Proto header to fail closed")
	}

	tabReq := httptest.NewRequest(http.MethodGet, "/api/items", nil)
	tabReq.Header["X-Forwarded-Proto"] = []string{"\thttps"}
	if IsRequestHTTPS(tabReq) {
		t.Fatal("expected tab control-char X-Forwarded-Proto header to fail closed")
	}

	commaReq := httptest.NewRequest(http.MethodGet, "/api/items", nil)
	commaReq.Header.Set("X-Forwarded-Proto", "https, http")
	if !IsRequestHTTPS(commaReq) {
		t.Fatal("expected single comma-separated X-Forwarded-Proto 'https, http' to return true")
	}
}

func TestSignTokenRejectsOversizedPayloadAndConcurrentRaceR73(t *testing.T) {
	mgr := NewSessionManager("firebase", "dummy-session-secret-r73-0123456789", nil)

	oversized := User{
		UID:           "uid-r73-big",
		Name:          strings.Repeat("n", maxSessionTokenLen),
		EmailVerified: true,
	}
	if _, err := mgr.SignToken(oversized); err == nil {
		t.Fatal("expected SignToken to reject oversized token payload")
	}

	// Verify context helpers handle nil contexts without panicking.
	//nolint:staticcheck // intentionally testing nil context guard
	ctx := WithAuthFromBearer(WithSessionIssuedAt(WithUser(nil, &User{UID: "uid-r73-nil"}), 12345), true)
	if u := UserFromContext(ctx); u == nil || u.UID != "uid-r73-nil" {
		t.Fatalf("unexpected user from context: %+v", u)
	}
	if iat, ok := SessionIssuedAtFromContext(ctx); !ok || iat != 12345 {
		t.Fatalf("unexpected iat from context: iat=%d ok=%v", iat, ok)
	}
	if fb, ok := AuthFromBearerFromContext(ctx); !ok || !fb {
		t.Fatalf("unexpected fromBearer from context: fb=%v ok=%v", fb, ok)
	}
	if IsEmailVerified(context.Background()) {
		t.Fatal("expected IsEmailVerified to fail closed when user absent")
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				tok, err := mgr.SignToken(User{UID: "uid-r73-ok", EmailVerified: true})
				if err != nil {
					t.Errorf("SignToken: %v", err)
					return
				}
				if _, err := mgr.VerifyToken(tok); err != nil {
					t.Errorf("VerifyToken: %v", err)
					return
				}
				req := httptest.NewRequest(http.MethodGet, "/", nil)
				req.Header.Add("X-Forwarded-Proto", "https")
				req.Header.Add("X-Forwarded-Proto", "http")
				if IsRequestHTTPS(req) {
					t.Errorf("expected conflicting X-Forwarded-Proto headers to return false")
					return
				}
			}
		}()
	}
	wg.Wait()
}

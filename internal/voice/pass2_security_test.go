package voice

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPass2SafeToolErrorRedactsDetails(t *testing.T) {
	secretErr := errors.New("firestore rpc failed: project=secret-proj key=AIzaSySecret123456789012345678901234")
	out := safeToolError("get_library_stats", secretErr)
	msg, _ := out["error"].(string)
	if msg == "" || strings.Contains(msg, "secret-proj") || strings.Contains(msg, "AIzaSy") {
		t.Fatalf("expected redacted generic error message, got %q", msg)
	}
}

func TestPass2WSOriginSameHostFallbackWhenEmpty(t *testing.T) {
	svc := &Service{}

	sameHost := httptest.NewRequest(http.MethodGet, "https://books.example.com/ws/voice", nil)
	sameHost.Host = "books.example.com"
	sameHost.Header.Set("Origin", "https://books.example.com")
	sameHost.Header.Set("X-Forwarded-Proto", "https")
	if !svc.isTrustedWSOrigin(sameHost) {
		t.Fatal("expected same-host HTTPS origin accepted when AllowedOriginPatterns is empty")
	}

	crossHost := httptest.NewRequest(http.MethodGet, "https://books.example.com/ws/voice", nil)
	crossHost.Host = "books.example.com"
	crossHost.Header.Set("Origin", "https://evil.example.com")
	crossHost.Header.Set("X-Forwarded-Proto", "https")
	if svc.isTrustedWSOrigin(crossHost) {
		t.Fatal("expected cross-host origin rejected when AllowedOriginPatterns is empty")
	}

	downgrade := httptest.NewRequest(http.MethodGet, "https://books.example.com/ws/voice", nil)
	downgrade.Host = "books.example.com"
	downgrade.Header.Set("Origin", "http://books.example.com")
	downgrade.Header.Set("X-Forwarded-Proto", "https")
	if svc.isTrustedWSOrigin(downgrade) {
		t.Fatal("expected HTTP origin downgrade rejected over HTTPS")
	}

	noOrigin := httptest.NewRequest(http.MethodGet, "http://localhost:8080/ws/voice", nil)
	noOrigin.Host = "localhost:8080"
	if !svc.isTrustedWSOrigin(noOrigin) {
		t.Fatal("expected non-browser client without Origin accepted when AllowedOriginPatterns is empty")
	}
}

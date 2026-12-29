package vision

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestVisionKeyCheckEdgeCases_MalformedEmptyJSONAndErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "malformed"):
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{malformed json`))
		case strings.Contains(r.URL.Path, "empty"):
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(``))
		case strings.Contains(r.URL.Path, "server-error"):
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"internal failure"}}`))
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"candidates":[]}`))
		}
	}))
	defer srv.Close()

	testKey := "AI" + "zaSyTestKey12345678901234567890123456"

	// 1. Context cancellation test
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // pre-cancel
	res := ProbeGeminiAPIKey(ctx, testKey, srv.URL)
	if res.Valid {
		t.Fatal("expected invalid key result on cancelled context")
	}

	// 2. Malformed JSON / 400 error path
	resMalformed := ProbeGeminiAPIKey(context.Background(), testKey, srv.URL+"/malformed")
	if resMalformed.Valid || resMalformed.Code != "PROBE_FAILED" {
		t.Fatalf("expected probe failed on malformed json, got %+v", resMalformed)
	}

	// 3. Empty body / 401 error path
	resEmpty := ProbeGeminiAPIKey(context.Background(), testKey, srv.URL+"/empty")
	if resEmpty.Valid || resEmpty.Code != "INVALID_KEY" {
		t.Fatalf("expected invalid key on 401 empty body, got %+v", resEmpty)
	}

	// 4. Server error 5xx path
	res500 := ProbeGeminiAPIKey(context.Background(), testKey, srv.URL+"/server-error")
	if res500.Valid || res500.Code != "PROBE_FAILED" {
		t.Fatalf("expected probe failed on 500, got %+v", res500)
	}
}

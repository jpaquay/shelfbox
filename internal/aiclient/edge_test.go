package aiclient

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"google.golang.org/genai"
)

func TestClientEdgeCases_MockServerAndContextCancellation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/error-500":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error": {"message": "internal error"}}`))
		case "/error-400":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`invalid request`))
		case "/malformed":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{malformed-json`))
		case "/empty":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(``))
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"candidates": []}`))
		}
	}))
	defer srv.Close()

	target := ForAPIKey(fakeAPIKey("EdgeTestCaseKey12345678901234567890"))
	cfg, err := target.ClientConfig(genai.HTTPOptions{
		BaseURL: srv.URL,
	})
	if err != nil {
		t.Fatalf("ClientConfig: %v", err)
	}
	cfg.HTTPClient = srv.Client()

	client, err := genai.NewClient(context.Background(), cfg)
	if err != nil {
		t.Fatalf("genai.NewClient: %v", err)
	}

	// Test context cancellation
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // pre-cancel

	_, err = client.Models.List(ctx, nil)
	if err == nil {
		t.Fatal("expected error with cancelled context")
	}
}

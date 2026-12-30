package aiclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/genai"
)

func int32Ptr(v int32) *int32               { return &v }
func float64Ptr(v float64) *float64         { return &v }
func durPtr(v time.Duration) *time.Duration { return &v }

func TestClientEdgeCases_MockServerAndContextCancellation(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"models": []}`))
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

	// Pre-canceled context must fail immediately without touching the upstream server.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err = client.Models.List(ctx, nil)
	if err == nil {
		t.Fatal("expected error with cancelled context")
	}
	if !errors.Is(err, context.Canceled) && !strings.Contains(strings.ToLower(err.Error()), "cancel") {
		t.Fatalf("expected cancellation error, got %v", err)
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("expected 0 upstream hits on pre-canceled context, got %d", got)
	}
}

func TestClientEdgeCases_HTTPErrorsMalformedAndEmptyResponses(t *testing.T) {
	cases := []struct {
		name           string
		status         int
		contentType    string
		body           string
		attempts       int32
		wantErr        bool
		wantCode       int
		wantExactCalls int32
	}{
		{
			name:           "http 400 non-retryable",
			status:         http.StatusBadRequest,
			contentType:    "application/json",
			body:           `{"error": {"code": 400, "message": "invalid request", "status": "INVALID_ARGUMENT"}}`,
			attempts:       3,
			wantErr:        true,
			wantCode:       http.StatusBadRequest,
			wantExactCalls: 1,
		},
		{
			name:           "http 500 exhausted retries",
			status:         http.StatusInternalServerError,
			contentType:    "application/json",
			body:           `{"error": {"code": 500, "message": "internal error", "status": "INTERNAL"}}`,
			attempts:       2,
			wantErr:        true,
			wantCode:       http.StatusInternalServerError,
			wantExactCalls: 2,
		},
		{
			name:           "http 503 exhausted retries",
			status:         http.StatusServiceUnavailable,
			contentType:    "application/json",
			body:           `{"error": {"code": 503, "message": "unavailable", "status": "UNAVAILABLE"}}`,
			attempts:       2,
			wantErr:        true,
			wantCode:       http.StatusServiceUnavailable,
			wantExactCalls: 2,
		},
		{
			name:           "http 400 plain text body",
			status:         http.StatusBadRequest,
			contentType:    "text/plain",
			body:           `invalid request`,
			attempts:       2,
			wantErr:        true,
			wantCode:       http.StatusBadRequest,
			wantExactCalls: 1,
		},
		{
			name:           "http 200 malformed json",
			status:         http.StatusOK,
			contentType:    "application/json",
			body:           `{malformed-json`,
			attempts:       1,
			wantErr:        true,
			wantExactCalls: 1,
		},
		{
			name:           "http 200 empty body",
			status:         http.StatusOK,
			contentType:    "application/json",
			body:           ``,
			attempts:       1,
			wantErr:        false,
			wantExactCalls: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				if tc.contentType != "" {
					w.Header().Set("Content-Type", tc.contentType)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			target := ForAPIKey(fakeAPIKey("HTTPErrorTestKey1234567890123456"))
			cfg, err := target.ClientConfig(genai.HTTPOptions{
				BaseURL: srv.URL,
				RetryOptions: &genai.HTTPRetryOptions{
					Attempts:     int32Ptr(tc.attempts),
					InitialDelay: float64Ptr(0.001),
					MaxDelay:     float64Ptr(0.005),
					Jitter:       float64Ptr(0),
				},
			})
			if err != nil {
				t.Fatalf("ClientConfig: %v", err)
			}
			cfg.HTTPClient = srv.Client()

			client, err := genai.NewClient(context.Background(), cfg)
			if err != nil {
				t.Fatalf("genai.NewClient: %v", err)
			}

			_, callErr := client.Models.List(context.Background(), nil)
			if tc.wantErr {
				if callErr == nil {
					t.Fatalf("expected error, got nil")
				}
				if tc.wantCode != 0 {
					var apiErr genai.APIError
					if !errors.As(callErr, &apiErr) {
						t.Fatalf("expected genai.APIError for status %d, got %T: %v", tc.wantCode, callErr, callErr)
					}
					if apiErr.Code != tc.wantCode {
						t.Fatalf("apiErr.Code = %d, want %d", apiErr.Code, tc.wantCode)
					}
				}
			} else if callErr != nil {
				t.Fatalf("unexpected error: %v", callErr)
			}

			if got := calls.Load(); got != tc.wantExactCalls {
				t.Fatalf("calls = %d, want %d", got, tc.wantExactCalls)
			}
		})
	}
}

func TestClientEdgeCases_Retry429ThenSucceedAndCustomStatusCodes(t *testing.T) {
	t.Run("retries 429 then succeeds", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			n := calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if n < 3 {
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error": {"code": 429, "message": "rate limited", "status": "RESOURCE_EXHAUSTED"}}`))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"models": [{"name": "models/gemini-2.5-flash"}]}`))
		}))
		defer srv.Close()

		target := ForAPIKey(fakeAPIKey("Retry429TestKey12345678901234567"))
		cfg, err := target.ClientConfig(genai.HTTPOptions{
			BaseURL: srv.URL,
			RetryOptions: &genai.HTTPRetryOptions{
				Attempts:     int32Ptr(3),
				InitialDelay: float64Ptr(0.001),
				MaxDelay:     float64Ptr(0.005),
				ExpBase:      float64Ptr(2),
				Jitter:       float64Ptr(0),
			},
		})
		if err != nil {
			t.Fatalf("ClientConfig: %v", err)
		}
		cfg.HTTPClient = srv.Client()

		client, err := genai.NewClient(context.Background(), cfg)
		if err != nil {
			t.Fatalf("genai.NewClient: %v", err)
		}

		page, err := client.Models.List(context.Background(), nil)
		if err != nil {
			t.Fatalf("expected success after retries, got %v", err)
		}
		if got := calls.Load(); got != 3 {
			t.Fatalf("expected 3 attempts, got %d", got)
		}
		if len(page.Items) != 1 || page.Items[0].Name != "models/gemini-2.5-flash" {
			t.Fatalf("unexpected model page items: %+v", page.Items)
		}
	})

	t.Run("custom retry status codes skip 429 when excluded", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error": {"code": 429, "message": "quota", "status": "RESOURCE_EXHAUSTED"}}`))
		}))
		defer srv.Close()

		target := ForAPIKey(fakeAPIKey("CustomCodesTestKey12345678901234"))
		cfg, err := target.ClientConfig(genai.HTTPOptions{
			BaseURL: srv.URL,
			RetryOptions: &genai.HTTPRetryOptions{
				Attempts:        int32Ptr(3),
				InitialDelay:    float64Ptr(0.001),
				Jitter:          float64Ptr(0),
				HTTPStatusCodes: []int32{http.StatusServiceUnavailable},
			},
		})
		if err != nil {
			t.Fatalf("ClientConfig: %v", err)
		}
		cfg.HTTPClient = srv.Client()

		client, err := genai.NewClient(context.Background(), cfg)
		if err != nil {
			t.Fatalf("genai.NewClient: %v", err)
		}

		_, err = client.Models.List(context.Background(), nil)
		if err == nil {
			t.Fatal("expected 429 error")
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("expected 1 attempt when 429 excluded from HTTPStatusCodes, got %d", got)
		}
	})
}

func TestClientEdgeCases_TimeoutAndContextDeadline(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"models": []}`))
		case <-r.Context().Done():
		}
	}))
	defer func() {
		close(release)
		srv.Close()
	}()

	target := ForAPIKey(fakeAPIKey("TimeoutTestKey123456789012345678"))
	cfg, err := target.ClientConfig(genai.HTTPOptions{
		BaseURL: srv.URL,
		Timeout: durPtr(40 * time.Millisecond),
		RetryOptions: &genai.HTTPRetryOptions{
			Attempts: int32Ptr(1),
		},
	})
	if err != nil {
		t.Fatalf("ClientConfig: %v", err)
	}
	cfg.HTTPClient = srv.Client()

	client, err := genai.NewClient(context.Background(), cfg)
	if err != nil {
		t.Fatalf("genai.NewClient: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err = client.Models.List(ctx, nil)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected timeout error against slow handler")
	}
	if !errors.Is(err, context.DeadlineExceeded) && !strings.Contains(strings.ToLower(err.Error()), "deadline") {
		t.Fatalf("expected deadline exceeded error, got %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("timeout took unexpectedly long: %v", elapsed)
	}
}

func TestTargetNormalizationAndResolveEdgeCases(t *testing.T) {
	// EffectiveLocation falls back to DefaultVertexLocation when empty or whitespace.
	for _, raw := range []string{"", "   ", "\t\n"} {
		if got := (Target{Backend: genai.BackendVertexAI, Project: "p", Location: raw}).EffectiveLocation(); got != DefaultVertexLocation {
			t.Fatalf("EffectiveLocation(%q) = %q, want %q", raw, got, DefaultVertexLocation)
		}
	}
	if got := (Target{Backend: genai.BackendVertexAI, Project: "p", Location: "  europe-west4  "}).EffectiveLocation(); got != "europe-west4" {
		t.Fatalf("EffectiveLocation trimmed = %q, want europe-west4", got)
	}

	// IsConfigured checks both backend pinning and non-whitespace credentials/project.
	if (Target{}).IsConfigured() {
		t.Fatal("zero Target must not be configured")
	}
	if (Target{Backend: genai.BackendGeminiAPI, APIKey: "   "}).IsConfigured() {
		t.Fatal("whitespace APIKey must not be configured")
	}
	if (Target{Backend: genai.BackendVertexAI, Project: "   "}).IsConfigured() {
		t.Fatal("whitespace Project must not be configured")
	}
	if (Target{Backend: genai.Backend(99), APIKey: fakeAPIKey("x"), Project: "p"}).IsConfigured() {
		t.Fatal("unknown backend must not be configured")
	}

	// Resolve ignores an unconfigured server target with a backend set but blank credential.
	if _, err := Resolve("   ", Target{Backend: genai.BackendGeminiAPI, APIKey: "   "}); !errors.Is(err, ErrNoBackendConfigured) {
		t.Fatalf("expected ErrNoBackendConfigured, got %v", err)
	}
	// Resolve trims user BYOK key and server vertex fields.
	got, err := Resolve("  "+fakeAPIKey("TrimmedBYOK12345")+"  ", ForVertex("  srv  ", "  global  "))
	if err != nil || !got.IsAIStudio() || got.APIKey != fakeAPIKey("TrimmedBYOK12345") {
		t.Fatalf("unexpected trimmed BYOK resolution: target=%+v err=%v", got, err)
	}

	// ResolveServer mode aliases, casing, and whitespace normalization.
	modeCases := []struct {
		mode       string
		key        string
		proj       string
		loc        string
		wantVertex bool
		wantLoc    string
	}{
		{"  VERTEX  ", "", "  proj-a  ", "  ", true, DefaultVertexLocation},
		{"VertexAI", "", "proj-b", "  GLOBAL ", true, "GLOBAL"},
		{" GEMINI ", fakeAPIKey("ModeGemini"), "", "", false, ""},
		{"api_key", fakeAPIKey("ModeAPIKey"), "", "", false, ""},
		{" AUTO ", fakeAPIKey("ModeAuto"), "proj-c", "", false, ""},
		{"  ", "", "proj-d", "europe-west1", true, "europe-west1"},
	}
	for _, tc := range modeCases {
		res, err := ResolveServer(tc.mode, tc.key, tc.proj, tc.loc)
		if err != nil {
			t.Fatalf("ResolveServer(%q): %v", tc.mode, err)
		}
		if res.IsVertex() != tc.wantVertex {
			t.Fatalf("ResolveServer(%q) IsVertex=%v, want %v", tc.mode, res.IsVertex(), tc.wantVertex)
		}
		if tc.wantVertex && res.Location != tc.wantLoc {
			t.Fatalf("ResolveServer(%q) Location=%q, want %q", tc.mode, res.Location, tc.wantLoc)
		}
	}

	// VertexLiveEndpoint case-insensitive global and whitespace trimming.
	if got := VertexLiveEndpoint("  GLOBAL  "); got != "wss://aiplatform.googleapis.com/ws/google.cloud.aiplatform.v1beta1.LlmBidiService/BidiGenerateContent" {
		t.Fatalf("unexpected global endpoint for trimmed uppercase global: %q", got)
	}
	if got := VertexLiveEndpoint("  europe-west4  "); got != "wss://europe-west4-aiplatform.googleapis.com/ws/google.cloud.aiplatform.v1beta1.LlmBidiService/BidiGenerateContent" {
		t.Fatalf("unexpected regional endpoint: %q", got)
	}
	if got := VertexLiveEndpoint("EUROPE-WEST4"); got != "wss://europe-west4-aiplatform.googleapis.com/ws/google.cloud.aiplatform.v1beta1.LlmBidiService/BidiGenerateContent" {
		t.Fatalf("expected lowercased regional endpoint, got %q", got)
	}
	for _, badLoc := range []string{"us-central1.evil.com", "us-central1/foo", "us-central1?x=1", "us-central1#frag", "-bad", "bad-", strings.Repeat("a", 64)} {
		if got := VertexLiveEndpoint(badLoc); got != "" {
			t.Fatalf("VertexLiveEndpoint(%q) = %q, want empty", badLoc, got)
		}
	}

	// VertexModelResource rejects malformed full resource names, invalid locations, and special URL characters.
	badModels := []string{
		"",
		"   ",
		"models/",
		"publishers/google/models/",
		"gemini-2.5-flash/../../other",
		"gemini-2.5-flash?alt=json",
		"gemini-2.5-flash#frag",
		"gemini-2.5-flash\\extra",
		"projects/my-proj/locations/us-central1/models/gemini-2.5-flash",
		"projects/other-proj/locations/us-central1/publishers/google/models/gemini-2.5-flash",
		"projects/my-proj/locations//publishers/google/models/gemini-2.5-flash",
		"projects/my-proj/locations/a/b/publishers/google/models/gemini-2.5-flash",
		"projects/my-proj/locations/bad_loc/publishers/google/models/gemini-2.5-flash",
	}
	for _, m := range badModels {
		if res := VertexModelResource("my-proj", "us-central1", m); res != "" {
			t.Fatalf("VertexModelResource(%q) = %q, want empty", m, res)
		}
	}
	if res := VertexModelResource("my-proj", "bad/loc", "gemini-2.5-flash"); res != "" {
		t.Fatalf("expected invalid location rejected, got %q", res)
	}

	// AI Studio ModelResource rejects path/query/fragment injection too.
	studio := ForAPIKey(fakeAPIKey("ModelResTestKey1234567890123456"))
	for _, m := range []string{"gemini-2.5-flash/../other", "gemini-2.5-flash?k=v", "gemini-2.5-flash#f", `gemini-2.5-flash\x`} {
		if res := studio.ModelResource(m); res != "" {
			t.Fatalf("AI Studio ModelResource(%q) = %q, want empty", m, res)
		}
	}
}

func TestResolveAndClientConfigConcurrentRace(t *testing.T) {
	serverVertex := ForVertex("concurrent-proj", "")
	key := fakeAPIKey("ConcurrentKey123456789012345678")

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			userKey := ""
			if idx%2 == 0 {
				userKey = key
			}
			tgt, err := Resolve(userKey, serverVertex)
			if err != nil {
				t.Errorf("Resolve failed: %v", err)
				return
			}
			cfg, err := tgt.ClientConfig(genai.HTTPOptions{
				APIVersion: "v1beta",
				Timeout:    durPtr(time.Second),
			})
			if err != nil {
				t.Errorf("ClientConfig failed: %v", err)
				return
			}
			if idx%2 == 0 && cfg.Backend != genai.BackendGeminiAPI {
				t.Errorf("expected BackendGeminiAPI, got %v", cfg.Backend)
			}
			if idx%2 == 1 && (cfg.Backend != genai.BackendVertexAI || cfg.Location != DefaultVertexLocation) {
				t.Errorf("unexpected vertex cfg: %+v", cfg)
			}
		}(i)
	}
	wg.Wait()
}

func TestClientConfigClampsRetryOptionsWithoutMutatingCallerAndNewClientCancel(t *testing.T) {
	shared := &genai.HTTPRetryOptions{
		Attempts:     int32Ptr(99),
		InitialDelay: float64Ptr(999.0),
		MaxDelay:     float64Ptr(-5.0),
	}
	target := ForAPIKey(fakeAPIKey("ClampRetryTestKey12345678901234"))

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cfg, err := target.ClientConfig(genai.HTTPOptions{RetryOptions: shared})
			if err != nil {
				t.Errorf("ClientConfig failed: %v", err)
				return
			}
			ro := cfg.HTTPOptions.RetryOptions
			if ro == shared {
				t.Errorf("expected defensive copy of RetryOptions")
				return
			}
			if *ro.Attempts != maxClientRetryAttempts {
				t.Errorf("Attempts = %d, want %d", *ro.Attempts, maxClientRetryAttempts)
			}
			if *ro.InitialDelay != maxClientRetryDelaySec || *ro.MaxDelay != maxClientRetryDelaySec {
				t.Errorf("delays = (%v, %v), want (%v, %v)", *ro.InitialDelay, *ro.MaxDelay, maxClientRetryDelaySec, maxClientRetryDelaySec)
			}
		}()
	}
	wg.Wait()

	// Caller's shared RetryOptions must remain untouched.
	if *shared.Attempts != 99 || *shared.InitialDelay != 999.0 || *shared.MaxDelay != -5.0 {
		t.Fatalf("shared RetryOptions mutated: attempts=%d init=%v max=%v", *shared.Attempts, *shared.InitialDelay, *shared.MaxDelay)
	}

	// Zero attempts clamped to 1.
	cfgLow, err := target.ClientConfig(genai.HTTPOptions{RetryOptions: &genai.HTTPRetryOptions{Attempts: int32Ptr(0)}})
	if err != nil || *cfgLow.HTTPOptions.RetryOptions.Attempts != 1 {
		t.Fatalf("expected Attempts clamped to 1, got cfg=%+v err=%v", cfgLow, err)
	}

	// NewClient fails immediately on canceled context.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := target.NewClient(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from NewClient, got %v", err)
	}
}

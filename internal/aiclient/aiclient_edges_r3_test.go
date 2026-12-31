package aiclient

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/genai"
)

type r3RoundTripFunc func(*http.Request) (*http.Response, error)

func (f r3RoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func r3HTTPResp(status int, contentType, body string) *http.Response {
	h := make(http.Header)
	if contentType != "" {
		h.Set("Content-Type", contentType)
	}
	return &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:     h,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func r3NewMockClient(tb testing.TB, target Target, rt http.RoundTripper, retry *genai.HTTPRetryOptions) *genai.Client {
	tb.Helper()
	opts := genai.HTTPOptions{
		BaseURL:      "https://genai.offline.test",
		RetryOptions: retry,
	}
	cfg, err := target.ClientConfig(opts)
	if err != nil {
		tb.Fatalf("ClientConfig: %v", err)
	}
	cfg.HTTPClient = &http.Client{Transport: rt}
	client, err := genai.NewClient(context.Background(), cfg)
	if err != nil {
		tb.Fatalf("genai.NewClient: %v", err)
	}
	return client
}

func TestAIClientEdgesR3_ResolveAndTargetValidation(t *testing.T) {
	t.Run("ResolveServer case trimming and invalid modes", func(t *testing.T) {
		cases := []struct {
			name       string
			mode       string
			apiKey     string
			project    string
			location   string
			wantErr    bool
			wantErrIs  error
			wantVertex bool
			wantStudio bool
			wantLoc    string
			wantKey    string
			wantProj   string
		}{
			{
				name:       "VERTEX uppercase trimmed",
				mode:       "  VERTEX  ",
				project:    "  proj-v1  ",
				location:   "  europe-west4  ",
				wantVertex: true,
				wantLoc:    "europe-west4",
				wantProj:   "proj-v1",
			},
			{
				name:       "vertexai mixed case defaults location",
				mode:       "VertexAI",
				project:    "proj-v2",
				location:   "   ",
				wantVertex: true,
				wantLoc:    DefaultVertexLocation,
				wantProj:   "proj-v2",
			},
			{
				name:    "vertex whitespace project rejected",
				mode:    "vertex",
				project: " \t\n ",
				wantErr: true,
			},
			{
				name:       "GEMINI uppercase trimmed",
				mode:       "  GEMINI ",
				apiKey:     "  " + fakeAPIKey("R3Resolve01") + "  ",
				wantStudio: true,
				wantKey:    fakeAPIKey("R3Resolve01"),
			},
			{
				name:       "api_key alias",
				mode:       "API_KEY",
				apiKey:     fakeAPIKey("R3Resolve02"),
				wantStudio: true,
				wantKey:    fakeAPIKey("R3Resolve02"),
			},
			{
				name:    "aistudio whitespace key rejected",
				mode:    "aistudio",
				apiKey:  "   ",
				wantErr: true,
			},
			{
				name:       "empty mode auto prefers key over project",
				mode:       "   ",
				apiKey:     fakeAPIKey("R3AutoKey01"),
				project:    "proj-auto",
				wantStudio: true,
				wantKey:    fakeAPIKey("R3AutoKey01"),
			},
			{
				name:       "AUTO falls back to vertex when key whitespace",
				mode:       "AUTO",
				apiKey:     "  ",
				project:    "proj-auto-v",
				location:   "global",
				wantVertex: true,
				wantProj:   "proj-auto-v",
				wantLoc:    "global",
			},
			{
				name:      "auto whitespace key and project returns ErrNoBackendConfigured",
				mode:      "auto",
				apiKey:    "  ",
				project:   "  ",
				wantErr:   true,
				wantErrIs: ErrNoBackendConfigured,
			},
			{
				name:    "unsupported mode with control char",
				mode:    "vertex\x00bad",
				project: "proj-x",
				wantErr: true,
			},
			{
				name:    "unsupported mode injection",
				mode:    "aistudio/../vertex",
				apiKey:  fakeAPIKey("R3Ignored"),
				wantErr: true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got, err := ResolveServer(tc.mode, tc.apiKey, tc.project, tc.location)
				if tc.wantErr {
					if err == nil {
						t.Fatalf("expected error, got %+v", got)
					}
					if tc.wantErrIs != nil && !errors.Is(err, tc.wantErrIs) {
						t.Fatalf("err = %v, want %v", err, tc.wantErrIs)
					}
					return
				}
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if got.IsVertex() != tc.wantVertex || got.IsAIStudio() != tc.wantStudio {
					t.Fatalf("unexpected backend: %+v", got)
				}
				if tc.wantVertex && (got.Project != tc.wantProj || got.Location != tc.wantLoc) {
					t.Fatalf("got vertex (%q, %q), want (%q, %q)", got.Project, got.Location, tc.wantProj, tc.wantLoc)
				}
				if tc.wantStudio && got.APIKey != tc.wantKey {
					t.Fatalf("got apiKey %q, want %q", got.APIKey, tc.wantKey)
				}
			})
		}
	})

	t.Run("Resolve rejects unconfigured or unknown server backend", func(t *testing.T) {
		badServers := []Target{
			{},
			{Backend: genai.BackendGeminiAPI, APIKey: "   "},
			{Backend: genai.BackendVertexAI, Project: "   ", Location: "us-central1"},
			{Backend: genai.Backend(99), APIKey: fakeAPIKey("R3Unpinned"), Project: "proj"},
		}
		for _, srv := range badServers {
			if _, err := Resolve("   ", srv); !errors.Is(err, ErrNoBackendConfigured) {
				t.Fatalf("Resolve(whitespace, %+v) err = %v, want ErrNoBackendConfigured", srv, err)
			}
			// BYOK still overrides even an invalid/unpinned server target.
			byok := fakeAPIKey("R3OverrideKey0123")
			got, err := Resolve("  "+byok+"  ", srv)
			if err != nil {
				t.Fatalf("Resolve(byok, %+v) unexpected err: %v", srv, err)
			}
			if !got.IsAIStudio() || got.APIKey != byok {
				t.Fatalf("expected pinned BYOK target, got %+v", got)
			}
		}
	})

	t.Run("NewClient handles nil context pre-expired deadline and invalid targets", func(t *testing.T) {
		// Nil context defaults to context.Background().
		studio := ForAPIKey(fakeAPIKey("R3NilCtxKey01234567"))
		//nolint:staticcheck // intentionally testing nil context guard in NewClient
		client, err := studio.NewClient(nil)
		if err != nil {
			t.Fatalf("NewClient(nil): %v", err)
		}
		if client.ClientConfig().Backend != genai.BackendGeminiAPI {
			t.Fatalf("expected BackendGeminiAPI, got %v", client.ClientConfig().Backend)
		}

		// Already-expired deadline fails immediately without sleeping.
		expiredCtx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		if _, err := studio.NewClient(expiredCtx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded, got %v", err)
		}

		// Unpinned or empty targets fail cleanly.
		for _, bad := range []Target{
			{},
			{Backend: genai.Backend(42)},
			{Backend: genai.BackendGeminiAPI, APIKey: "\t "},
			{Backend: genai.BackendVertexAI, Project: "\n "},
		} {
			if bad.IsConfigured() {
				t.Fatalf("expected IsConfigured()=false for %+v", bad)
			}
			if _, err := bad.ClientConfig(); err == nil {
				t.Fatalf("expected ClientConfig error for %+v", bad)
			}
			if _, err := bad.NewClient(context.Background()); err == nil {
				t.Fatalf("expected NewClient error for %+v", bad)
			}
		}
		if _, err := (Target{Backend: genai.Backend(42)}).ClientConfig(); !errors.Is(err, ErrInvalidBackend) {
			t.Fatalf("expected ErrInvalidBackend for unknown backend")
		}
	})
}

func TestAIClientEdgesR3_ClientConfigRetryBounds(t *testing.T) {
	target := ForVertex("proj-retry", "  ")

	t.Run("uses only first HTTPOptions and preserves empty RetryOptions copy", func(t *testing.T) {
		emptyRO := &genai.HTTPRetryOptions{}
		cfg, err := target.ClientConfig(
			genai.HTTPOptions{APIVersion: "v1", RetryOptions: emptyRO},
			genai.HTTPOptions{APIVersion: "v1beta"},
		)
		if err != nil {
			t.Fatalf("ClientConfig: %v", err)
		}
		if cfg.HTTPOptions.APIVersion != "v1" {
			t.Fatalf("APIVersion = %q, want v1", cfg.HTTPOptions.APIVersion)
		}
		if cfg.Location != DefaultVertexLocation {
			t.Fatalf("Location = %q, want %q", cfg.Location, DefaultVertexLocation)
		}
		if cfg.HTTPOptions.RetryOptions == emptyRO {
			t.Fatal("expected defensive copy of empty RetryOptions")
		}
		ro := cfg.HTTPOptions.RetryOptions
		if ro.Attempts != nil || ro.InitialDelay != nil || ro.MaxDelay != nil {
			t.Fatalf("expected nil pointers preserved, got %+v", ro)
		}
	})

	cases := []struct {
		name     string
		inAtt    *int32
		inInit   *float64
		inMax    *float64
		wantAtt  *int32
		wantInit *float64
		wantMax  *float64
	}{
		{
			name:    "negative attempts clamped to 1",
			inAtt:   int32Ptr(-100),
			wantAtt: int32Ptr(1),
		},
		{
			name:    "exact max attempts preserved",
			inAtt:   int32Ptr(maxClientRetryAttempts),
			wantAtt: int32Ptr(maxClientRetryAttempts),
		},
		{
			name:    "over max attempts clamped to max",
			inAtt:   int32Ptr(maxClientRetryAttempts + 1),
			wantAtt: int32Ptr(maxClientRetryAttempts),
		},
		{
			name:     "negative delays clamped to zero",
			inInit:   float64Ptr(-2.5),
			inMax:    float64Ptr(-10.0),
			wantInit: float64Ptr(0),
			wantMax:  float64Ptr(0),
		},
		{
			name:     "max delay raised to match initial delay",
			inInit:   float64Ptr(20.0),
			inMax:    float64Ptr(5.0),
			wantInit: float64Ptr(20.0),
			wantMax:  float64Ptr(20.0),
		},
		{
			name:     "both delays above max clamped",
			inInit:   float64Ptr(45.0),
			inMax:    float64Ptr(1.0),
			wantInit: float64Ptr(maxClientRetryDelaySec),
			wantMax:  float64Ptr(maxClientRetryDelaySec),
		},
		{
			name:     "only initial delay set",
			inInit:   float64Ptr(5.0),
			wantInit: float64Ptr(5.0),
		},
		{
			name:    "only max delay set and clamped",
			inMax:   float64Ptr(50.0),
			wantMax: float64Ptr(maxClientRetryDelaySec),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := &genai.HTTPRetryOptions{
				Attempts:     tc.inAtt,
				InitialDelay: tc.inInit,
				MaxDelay:     tc.inMax,
			}
			origAtt := copyInt32Ptr(tc.inAtt)
			origInit := copyFloat64Ptr(tc.inInit)
			origMax := copyFloat64Ptr(tc.inMax)

			cfg, err := target.ClientConfig(genai.HTTPOptions{RetryOptions: in})
			if err != nil {
				t.Fatalf("ClientConfig: %v", err)
			}
			got := cfg.HTTPOptions.RetryOptions
			if got == in {
				t.Fatal("expected cloned RetryOptions")
			}
			assertInt32PtrEq(t, "Attempts", got.Attempts, tc.wantAtt)
			assertFloat64PtrEq(t, "InitialDelay", got.InitialDelay, tc.wantInit)
			assertFloat64PtrEq(t, "MaxDelay", got.MaxDelay, tc.wantMax)

			// Caller inputs must remain unmutated.
			assertInt32PtrEq(t, "orig Attempts", in.Attempts, origAtt)
			assertFloat64PtrEq(t, "orig InitialDelay", in.InitialDelay, origInit)
			assertFloat64PtrEq(t, "orig MaxDelay", in.MaxDelay, origMax)
		})
	}
}

func copyInt32Ptr(p *int32) *int32 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func copyFloat64Ptr(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func assertInt32PtrEq(t *testing.T, label string, got, want *int32) {
	t.Helper()
	if (got == nil) != (want == nil) {
		t.Fatalf("%s nil mismatch: got=%v want=%v", label, got, want)
	}
	if got != nil && *got != *want {
		t.Fatalf("%s = %d, want %d", label, *got, *want)
	}
}

func assertFloat64PtrEq(t *testing.T, label string, got, want *float64) {
	t.Helper()
	if (got == nil) != (want == nil) {
		t.Fatalf("%s nil mismatch: got=%v want=%v", label, got, want)
	}
	if got != nil && *got != *want {
		t.Fatalf("%s = %v, want %v", label, *got, *want)
	}
}

func TestAIClientEdgesR3_EndpointsAndModelResources(t *testing.T) {
	loc63 := strings.Repeat("a", 63)
	loc64 := strings.Repeat("a", 64)

	endpointCases := []struct {
		loc  string
		want string
	}{
		{"", "wss://us-central1-aiplatform.googleapis.com/ws/google.cloud.aiplatform.v1beta1.LlmBidiService/BidiGenerateContent"},
		{"   ", "wss://us-central1-aiplatform.googleapis.com/ws/google.cloud.aiplatform.v1beta1.LlmBidiService/BidiGenerateContent"},
		{"global", "wss://aiplatform.googleapis.com/ws/google.cloud.aiplatform.v1beta1.LlmBidiService/BidiGenerateContent"},
		{"  GlObAl  ", "wss://aiplatform.googleapis.com/ws/google.cloud.aiplatform.v1beta1.LlmBidiService/BidiGenerateContent"},
		{"US-West1", "wss://us-west1-aiplatform.googleapis.com/ws/google.cloud.aiplatform.v1beta1.LlmBidiService/BidiGenerateContent"},
		{loc63, "wss://" + loc63 + "-aiplatform.googleapis.com/ws/google.cloud.aiplatform.v1beta1.LlmBidiService/BidiGenerateContent"},
		{loc64, ""},
		{"-us-central1", ""},
		{"us-central1-", ""},
		{"-", ""},
		{"us_central1", ""},
		{"us-central1.evil", ""},
		{"us-central1:443", ""},
		{"us-central1?x=1", ""},
		{"us-central1#frag", ""},
		{"us-central1/path", ""},
		{"us-central1\\path", ""},
		{"us-central1\r\n", "wss://us-central1-aiplatform.googleapis.com/ws/google.cloud.aiplatform.v1beta1.LlmBidiService/BidiGenerateContent"},
		{"us-central1\r\ninjected", ""},
		{"us-central1\x00", ""},
	}
	for _, tc := range endpointCases {
		if got := VertexLiveEndpoint(tc.loc); got != tc.want {
			t.Errorf("VertexLiveEndpoint(%q) = %q, want %q", tc.loc, got, tc.want)
		}
	}

	if got := ForAPIKey(fakeAPIKey("R3LiveStudio")).LiveEndpoint(); got != AIStudioLiveEndpoint {
		t.Fatalf("AI Studio LiveEndpoint = %q, want %q", got, AIStudioLiveEndpoint)
	}
	if got := ForVertex("p1", "global").LiveEndpoint(); !strings.HasPrefix(got, "wss://aiplatform.googleapis.com/") {
		t.Fatalf("Vertex global LiveEndpoint = %q", got)
	}

	vTarget := ForVertex("my-proj", "us-central1")
	sTarget := ForAPIKey(fakeAPIKey("R3ModelStudio"))

	resourceCases := []struct {
		name   string
		target Target
		model  string
		want   string
	}{
		{
			name:   "vertex bare model",
			target: vTarget,
			model:  "gemini-2.5-flash",
			want:   "projects/my-proj/locations/us-central1/publishers/google/models/gemini-2.5-flash",
		},
		{
			name:   "vertex strips models prefix",
			target: vTarget,
			model:  "  models/gemini-2.5-pro  ",
			want:   "projects/my-proj/locations/us-central1/publishers/google/models/gemini-2.5-pro",
		},
		{
			name:   "vertex strips publishers prefix",
			target: vTarget,
			model:  "publishers/google/models/gemini-2.5-pro",
			want:   "projects/my-proj/locations/us-central1/publishers/google/models/gemini-2.5-pro",
		},
		{
			name:   "vertex accepts matching project full resource and rewrites to target location",
			target: vTarget,
			model:  "projects/my-proj/locations/europe-west4/publishers/google/models/gemini-2.5-flash",
			want:   "projects/my-proj/locations/us-central1/publishers/google/models/gemini-2.5-flash",
		},
		{
			name:   "vertex rejects cross-project full resource",
			target: vTarget,
			model:  "projects/other-proj/locations/us-central1/publishers/google/models/gemini-2.5-flash",
			want:   "",
		},
		{
			name:   "vertex rejects full resource missing publisher segment",
			target: vTarget,
			model:  "projects/my-proj/locations/us-central1/models/gemini-2.5-flash",
			want:   "",
		},
		{
			name:   "vertex rejects full resource empty model",
			target: vTarget,
			model:  "projects/my-proj/locations/us-central1/publishers/google/models/",
			want:   "",
		},
		{
			name:   "vertex rejects full resource invalid location chars",
			target: vTarget,
			model:  "projects/my-proj/locations/-bad/publishers/google/models/gemini-2.5-flash",
			want:   "",
		},
		{
			name:   "vertex rejects full resource query injection in model",
			target: vTarget,
			model:  "projects/my-proj/locations/us-central1/publishers/google/models/gemini?x=1",
			want:   "",
		},
		{
			name:   "vertex rejects empty model",
			target: vTarget,
			model:  "models/   ",
			want:   "",
		},
		{
			name:   "studio bare model",
			target: sTarget,
			model:  "  gemini-2.5-flash  ",
			want:   "models/gemini-2.5-flash",
		},
		{
			name:   "studio strips publishers prefix",
			target: sTarget,
			model:  "publishers/google/models/gemini-2.5-pro",
			want:   "models/gemini-2.5-pro",
		},
		{
			name:   "studio rejects empty after prefix",
			target: sTarget,
			model:  "models/",
			want:   "",
		},
		{
			name:   "studio rejects injection chars",
			target: sTarget,
			model:  "gemini-2.5-flash#frag",
			want:   "",
		},
	}
	for _, tc := range resourceCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.target.ModelResource(tc.model); got != tc.want {
				t.Fatalf("ModelResource(%q) = %q, want %q", tc.model, got, tc.want)
			}
		})
	}
}

func TestAIClientEdgesR3_OfflineHTTPMalformedAndRetryBounds(t *testing.T) {
	zeroRetry := func(attempts int32) *genai.HTTPRetryOptions {
		return &genai.HTTPRetryOptions{
			Attempts:     int32Ptr(attempts),
			InitialDelay: float64Ptr(0),
			MaxDelay:     float64Ptr(0),
			Jitter:       float64Ptr(0),
		}
	}

	target := ForAPIKey(fakeAPIKey("R3OfflineHTTPKey0123456"))

	t.Run("malformed and mismatched 200 responses fail without retry", func(t *testing.T) {
		cases := []struct {
			name        string
			contentType string
			body        string
		}{
			{"truncated json", "application/json", `{"models": [{"name": "models/x"`},
			{"html error page with 200", "text/html", `<html><body>bad gateway</body></html>`},
			{"trailing garbage after json", "application/json", `{"models": []} trailing`},
			{"binary garbage", "application/octet-stream", "\x00\xff\xfe\xfd"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var calls atomic.Int32
				rt := r3RoundTripFunc(func(req *http.Request) (*http.Response, error) {
					calls.Add(1)
					return r3HTTPResp(http.StatusOK, tc.contentType, tc.body), nil
				})
				client := r3NewMockClient(t, target, rt, zeroRetry(5))
				if _, err := client.Models.List(context.Background(), nil); err == nil {
					t.Fatal("expected error for malformed 200 response")
				}
				if got := calls.Load(); got != 1 {
					t.Fatalf("expected 1 call (no retry on 200 parse failure), got %d", got)
				}
			})
		}
	})

	t.Run("retry bounds clamp high and low attempts with zero delay", func(t *testing.T) {
		cases := []struct {
			name      string
			attempts  int32
			status    int
			wantCalls int32
		}{
			{"negative attempts clamped to 1", -5, http.StatusServiceUnavailable, 1},
			{"exact 3 attempts on 500", 3, http.StatusInternalServerError, 3},
			{"excessive attempts clamped to maxClientRetryAttempts", 50, http.StatusServiceUnavailable, maxClientRetryAttempts},
			{"401 unauthorized not retried", 5, http.StatusUnauthorized, 1},
			{"403 forbidden not retried", 5, http.StatusForbidden, 1},
			{"404 not found not retried", 5, http.StatusNotFound, 1},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var calls atomic.Int32
				rt := r3RoundTripFunc(func(req *http.Request) (*http.Response, error) {
					calls.Add(1)
					return r3HTTPResp(tc.status, "application/json",
						fmt.Sprintf(`{"error":{"code":%d,"message":"mock fail","status":"ERROR"}}`, tc.status)), nil
				})
				client := r3NewMockClient(t, target, rt, zeroRetry(tc.attempts))
				_, err := client.Models.List(context.Background(), nil)
				if err == nil {
					t.Fatalf("expected APIError for status %d", tc.status)
				}
				var apiErr genai.APIError
				if !errors.As(err, &apiErr) || apiErr.Code != tc.status {
					t.Fatalf("expected genai.APIError code=%d, got %T: %v", tc.status, err, err)
				}
				if got := calls.Load(); got != tc.wantCalls {
					t.Fatalf("calls = %d, want %d", got, tc.wantCalls)
				}
			})
		}
	})

	t.Run("transient 503 then 502 then 200 succeeds", func(t *testing.T) {
		var calls atomic.Int32
		rt := r3RoundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch calls.Add(1) {
			case 1:
				return r3HTTPResp(http.StatusServiceUnavailable, "application/json", `{"error":{"code":503,"message":"unavailable"}}`), nil
			case 2:
				return r3HTTPResp(http.StatusBadGateway, "application/json", `{"error":{"code":502,"message":"bad gateway"}}`), nil
			default:
				return r3HTTPResp(http.StatusOK, "application/json", `{"models":[{"name":"models/gemini-2.5-flash"}]}`), nil
			}
		})
		client := r3NewMockClient(t, target, rt, zeroRetry(4))
		page, err := client.Models.List(context.Background(), nil)
		if err != nil {
			t.Fatalf("expected recovery after retries, got %v", err)
		}
		if got := calls.Load(); got != 3 {
			t.Fatalf("calls = %d, want 3", got)
		}
		if len(page.Items) != 1 || page.Items[0].Name != "models/gemini-2.5-flash" {
			t.Fatalf("unexpected models: %+v", page.Items)
		}
	})

	t.Run("context canceled mid-retry halts immediately", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var calls atomic.Int32
		rt := r3RoundTripFunc(func(req *http.Request) (*http.Response, error) {
			n := calls.Add(1)
			if n == 2 {
				cancel()
			}
			return r3HTTPResp(http.StatusServiceUnavailable, "application/json", `{"error":{"code":503,"message":"retry me"}}`), nil
		})
		client := r3NewMockClient(t, target, rt, zeroRetry(maxClientRetryAttempts))
		if _, err := client.Models.List(ctx, nil); err == nil {
			t.Fatal("expected cancellation error")
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("expected retry loop to stop after cancellation on call 2, got %d", got)
		}
	})

	t.Run("transport error propagates cleanly", func(t *testing.T) {
		sentinel := errors.New("offline transport reset")
		var calls atomic.Int32
		rt := r3RoundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls.Add(1)
			return nil, sentinel
		})
		client := r3NewMockClient(t, target, rt, zeroRetry(1))
		_, err := client.Models.List(context.Background(), nil)
		if err == nil || (!errors.Is(err, sentinel) && !strings.Contains(err.Error(), sentinel.Error())) {
			t.Fatalf("expected transport error, got %v", err)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("calls = %d, want 1", got)
		}
	})

	t.Run("large valid JSON response decoded deterministically", func(t *testing.T) {
		var buf bytes.Buffer
		buf.WriteString(`{"models":[`)
		const count = 128
		for i := 0; i < count; i++ {
			if i > 0 {
				buf.WriteByte(',')
			}
			fmt.Fprintf(&buf, `{"name":"models/gemini-test-%03d"}`, i)
		}
		buf.WriteString(`]}`)
		body := buf.String()

		rt := r3RoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return r3HTTPResp(http.StatusOK, "application/json", body), nil
		})
		client := r3NewMockClient(t, target, rt, zeroRetry(1))
		page, err := client.Models.List(context.Background(), nil)
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if len(page.Items) != count {
			t.Fatalf("got %d models, want %d", len(page.Items), count)
		}
	})
}

func TestAIClientEdgesR3_ConcurrentMultiTenantRace(t *testing.T) {
	sharedRetry := &genai.HTTPRetryOptions{
		Attempts:     int32Ptr(99),
		InitialDelay: float64Ptr(-3.0),
		MaxDelay:     float64Ptr(99.0),
		Jitter:       float64Ptr(0),
	}
	serverVertex := ForVertex("shared-vertex-proj", "us-central1")

	const workers = 12
	const iters = 25

	var totalHTTP atomic.Int64
	var wg sync.WaitGroup
	errCh := make(chan error, workers*iters)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			byok := fakeAPIKey(fmt.Sprintf("R3RaceKey%02d000000000000", id))
			target, err := Resolve(byok, serverVertex)
			if err != nil {
				errCh <- fmt.Errorf("worker %d Resolve: %w", id, err)
				return
			}

			// Verify defensive retry option cloning concurrently.
			cfg, err := target.ClientConfig(genai.HTTPOptions{
				BaseURL:      "https://genai.offline.test",
				RetryOptions: sharedRetry,
			})
			if err != nil {
				errCh <- fmt.Errorf("worker %d ClientConfig: %w", id, err)
				return
			}
			ro := cfg.HTTPOptions.RetryOptions
			if ro == sharedRetry || *ro.Attempts != maxClientRetryAttempts || *ro.InitialDelay != 0 || *ro.MaxDelay != maxClientRetryDelaySec {
				errCh <- fmt.Errorf("worker %d unexpected clamped retry options: %+v", id, ro)
				return
			}

			// Override delays to zero for zero-sleep HTTP execution.
			localRetry := &genai.HTTPRetryOptions{
				Attempts:     int32Ptr(2),
				InitialDelay: float64Ptr(0),
				MaxDelay:     float64Ptr(0),
				Jitter:       float64Ptr(0),
			}

			var localCalls atomic.Int32
			rt := r3RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				totalHTTP.Add(1)
				if gotKey := req.Header.Get("X-Goog-Api-Key"); gotKey != byok {
					return nil, fmt.Errorf("worker %d api key leaked/mismatch: got %q", id, gotKey)
				}
				switch localCalls.Add(1) % 4 {
				case 1:
					return r3HTTPResp(http.StatusServiceUnavailable, "application/json", `{"error":{"code":503,"message":"transient"}}`), nil
				case 2:
					return r3HTTPResp(http.StatusOK, "application/json", fmt.Sprintf(`{"models":[{"name":"models/worker-%d"}]}`, id)), nil
				case 3:
					return r3HTTPResp(http.StatusOK, "application/json", `{bad-json`), nil
				default:
					return r3HTTPResp(http.StatusOK, "application/json", fmt.Sprintf(`{"models":[{"name":"models/worker-%d"}]}`, id)), nil
				}
			})

			client := r3NewMockClient(t, target, rt, localRetry)
			for i := 0; i < iters; i++ {
				if got := target.LiveEndpoint(); got != AIStudioLiveEndpoint {
					errCh <- fmt.Errorf("worker %d unexpected endpoint %q", id, got)
				}
				if got := target.ModelResource("gemini-2.5-flash"); got != "models/gemini-2.5-flash" {
					errCh <- fmt.Errorf("worker %d unexpected resource %q", id, got)
				}
				if got := VertexLiveEndpoint("europe-west4"); !strings.HasPrefix(got, "wss://europe-west4-") {
					errCh <- fmt.Errorf("worker %d unexpected vertex endpoint %q", id, got)
				}
				_, _ = client.Models.List(context.Background(), nil)
			}
		}(w)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
	if totalHTTP.Load() == 0 {
		t.Fatal("expected non-zero offline HTTP calls")
	}
	if *sharedRetry.Attempts != 99 || *sharedRetry.InitialDelay != -3.0 || *sharedRetry.MaxDelay != 99.0 {
		t.Fatalf("sharedRetry mutated concurrently: attempts=%d init=%v max=%v",
			*sharedRetry.Attempts, *sharedRetry.InitialDelay, *sharedRetry.MaxDelay)
	}
}

func BenchmarkR3LiveEndpoint(b *testing.B) {
	b.ReportAllocs()
	inputs := []string{"", "global", "us-central1", "EUROPE-WEST4", "bad_loc!"}
	for i := 0; i < b.N; i++ {
		_ = VertexLiveEndpoint(inputs[i%len(inputs)])
	}
}

func BenchmarkR3ModelResourceVertexAndStudio(b *testing.B) {
	vTarget := ForVertex("shelfbox-bench", "us-central1")
	sTarget := ForAPIKey(fakeAPIKey("R3BenchStudioKey0123456"))
	models := []string{
		"gemini-2.5-flash",
		"models/gemini-2.5-pro",
		"projects/shelfbox-bench/locations/europe-west4/publishers/google/models/gemini-2.5-flash",
		"projects/other-proj/locations/us-central1/publishers/google/models/gemini-2.5-flash",
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m := models[i%len(models)]
		_ = vTarget.ModelResource(m)
		_ = sTarget.ModelResource(m)
	}
}

func BenchmarkR3ClientConfigRetryClamp(b *testing.B) {
	target := ForVertex("shelfbox-bench", "us-central1")
	opts := genai.HTTPOptions{
		RetryOptions: &genai.HTTPRetryOptions{
			Attempts:     int32Ptr(25),
			InitialDelay: float64Ptr(40.0),
			MaxDelay:     float64Ptr(1.0),
		},
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = target.ClientConfig(opts)
	}
}

func BenchmarkR3TargetResolveMatrix(b *testing.B) {
	srvVertex := ForVertex("bench-proj", "us-central1")
	srvStudio := ForAPIKey(fakeAPIKey("R3BenchSrvKey012345678"))
	byok := fakeAPIKey("R3BenchBYOKKey01234567")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		switch i & 3 {
		case 0:
			_, _ = Resolve(byok, srvVertex)
		case 1:
			_, _ = Resolve("", srvVertex)
		case 2:
			_, _ = Resolve("", srvStudio)
		default:
			_, _ = Resolve("", Target{})
		}
	}
}

func BenchmarkR3OfflineHTTPList(b *testing.B) {
	target := ForAPIKey(fakeAPIKey("R3BenchHTTPKey01234567"))
	body := `{"models":[{"name":"models/gemini-2.5-flash"}]}`
	rt := r3RoundTripFunc(func(req *http.Request) (*http.Response, error) {
		return r3HTTPResp(http.StatusOK, "application/json", body), nil
	})
	client := r3NewMockClient(b, target, rt, &genai.HTTPRetryOptions{
		Attempts:     int32Ptr(1),
		InitialDelay: float64Ptr(0),
		MaxDelay:     float64Ptr(0),
		Jitter:       float64Ptr(0),
	})
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := client.Models.List(ctx, nil); err != nil {
			b.Fatalf("List: %v", err)
		}
	}
}

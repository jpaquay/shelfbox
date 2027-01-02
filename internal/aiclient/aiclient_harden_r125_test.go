package aiclient

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/genai"
)

func TestAIClientHardenR125_CleanModelIDNoDoubleStripAndCanonicalPort(t *testing.T) {
	t.Parallel()

	aiTarget := ForAPIKey("dummy-aistudio-key-r125")
	vxTarget := ForVertex("proj-r125", "us-central1")

	// Single prefixes normalize cleanly.
	if got := aiTarget.ModelResource("models/gemini-2.5-flash"); got != "models/gemini-2.5-flash" {
		t.Fatalf("AIStudio ModelResource(models/...) = %q, want models/gemini-2.5-flash", got)
	}
	if got := aiTarget.ModelResource("publishers/google/models/gemini-2.5-flash"); got != "models/gemini-2.5-flash" {
		t.Fatalf("AIStudio ModelResource(publishers/...) = %q, want models/gemini-2.5-flash", got)
	}
	wantVertex := "projects/proj-r125/locations/us-central1/publishers/google/models/gemini-2.5-flash"
	if got := vxTarget.ModelResource("models/gemini-2.5-flash"); got != wantVertex {
		t.Fatalf("Vertex ModelResource(models/...) = %q, want %q", got, wantVertex)
	}
	if got := vxTarget.ModelResource("publishers/google/models/gemini-2.5-flash"); got != wantVertex {
		t.Fatalf("Vertex ModelResource(publishers/...) = %q, want %q", got, wantVertex)
	}

	// Nested/double prefixes must NOT be silently double-stripped.
	doublePrefixed := []string{
		"publishers/google/models/models/gemini-2.5-flash",
		"publishers/google/models/publishers/google/models/gemini-2.5-flash",
		"models/models/gemini-2.5-flash",
		"models/publishers/google/models/gemini-2.5-flash",
		"publishers/google/models/gemini-2.5-flash\n",
		"models/gemini-2.5-flash/extra",
	}
	for _, m := range doublePrefixed {
		if got := aiTarget.ModelResource(m); got != "" {
			t.Errorf("AIStudio ModelResource(%q) = %q, want empty", m, got)
		}
		if got := vxTarget.ModelResource(m); got != "" {
			t.Errorf("Vertex ModelResource(%q) = %q, want empty", m, got)
		}
	}

	// Canonical port checks on BaseURL.
	badBaseURLs := []string{
		"https://example.test:0443",
		"http://example.test:08080",
		"https://example.test:0",
		"https://example.test:65536",
		"https://example.test:",
		"https://example.test:abc",
		"https://user:pass@example.test:443",
		"https://example.test/v1?x=1",
		"https://example.test/v1#frag",
		"https://example.test\\evil",
		"https://example.test%2fbad",
		"https://example.test\x00",
		"ftp://example.test",
	}
	for _, raw := range badBaseURLs {
		if _, err := aiTarget.ClientConfig(genai.HTTPOptions{BaseURL: raw}); err == nil {
			t.Errorf("ClientConfig(BaseURL=%q) = nil error, want error", raw)
		}
	}
	goodBaseURLs := []string{
		"https://example.test:443",
		"http://[::1]:8080",
		"https://generativelanguage.googleapis.com",
		"   ",
	}
	for _, raw := range goodBaseURLs {
		cfg, err := aiTarget.ClientConfig(genai.HTTPOptions{BaseURL: raw})
		if err != nil {
			t.Errorf("ClientConfig(BaseURL=%q) unexpected err: %v", raw, err)
			continue
		}
		if strings.TrimSpace(raw) == "" && cfg.HTTPOptions.BaseURL != "" {
			t.Errorf("expected whitespace BaseURL to normalize empty, got %q", cfg.HTTPOptions.BaseURL)
		}
	}

	// VertexLiveEndpoint location sanitization.
	if got := VertexLiveEndpoint("GLOBAL"); got != "wss://aiplatform.googleapis.com/ws/google.cloud.aiplatform.v1beta1.LlmBidiService/BidiGenerateContent" {
		t.Fatalf("VertexLiveEndpoint(GLOBAL) = %q", got)
	}
	if got := VertexLiveEndpoint(""); !strings.HasPrefix(got, "wss://us-central1-aiplatform.googleapis.com/") {
		t.Fatalf("VertexLiveEndpoint(empty) = %q", got)
	}
	for _, badLoc := range []string{"-us-central1", "us-central1-", "us_central1", "us.central1", "us/evil", "us\ncentral1", strings.Repeat("a", 64)} {
		if got := VertexLiveEndpoint(badLoc); got != "" {
			t.Errorf("VertexLiveEndpoint(%q) = %q, want empty", badLoc, got)
		}
	}
}

func TestAIClientHardenR125_ConcurrentResolveAndClientConfigSanitizationRace(t *testing.T) {
	t.Parallel()

	serverVertex := ForVertex("srv-proj-r125", "europe-west1")
	serverKey := ForAPIKey("dummy-srv-key-r125")
	timeout := 3 * time.Second
	attempts := int32(4)
	initDelay := 1.0
	maxDelay := 2.0
	expBase := 2.0
	jitter := 0.5
	sharedOpts := genai.HTTPOptions{
		BaseURL:    "https://generativelanguage.googleapis.com:443",
		APIVersion: "v1beta",
		Headers:    http.Header{"X-R125": {"orig"}},
		Timeout:    &timeout,
		RetryOptions: &genai.HTTPRetryOptions{
			Attempts:        &attempts,
			InitialDelay:    &initDelay,
			MaxDelay:        &maxDelay,
			ExpBase:         &expBase,
			Jitter:          &jitter,
			HTTPStatusCodes: []int32{429, 503},
		},
		ExtraBody: map[string]any{
			"nested": map[string]any{"flag": true},
			"nums":   []int64{1, 2, 3},
		},
	}

	const workers = 20
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(id int) {
			defer wg.Done()

			// BYOK always resolves to AI Studio pinned to BackendGeminiAPI even with Vertex server target.
			byok := fmt.Sprintf("dummy-byok-r125-%d", id)
			target, err := Resolve(byok, serverVertex)
			if err != nil {
				t.Errorf("worker %d Resolve(byok): %v", id, err)
				return
			}
			if !target.IsAIStudio() || target.APIKey != byok {
				t.Errorf("worker %d BYOK hijacked: %+v", id, target)
				return
			}

			// Empty BYOK falls back to server target.
			if srvT, err := Resolve("  ", serverVertex); err != nil || !srvT.IsVertex() {
				t.Errorf("worker %d Resolve(vertex) = (%+v, %v)", id, srvT, err)
			}
			if srvT, err := Resolve("", serverKey); err != nil || !srvT.IsAIStudio() {
				t.Errorf("worker %d Resolve(key) = (%+v, %v)", id, srvT, err)
			}

			cfg, err := target.ClientConfig(sharedOpts)
			if err != nil {
				t.Errorf("worker %d ClientConfig: %v", id, err)
				return
			}
			cfg.HTTPOptions.Headers.Set("X-R125", fmt.Sprintf("mut-%d", id))
			*cfg.HTTPOptions.Timeout = time.Duration(id+1) * time.Second
			*cfg.HTTPOptions.RetryOptions.Attempts = int32(id%3 + 1)
			cfg.HTTPOptions.RetryOptions.HTTPStatusCodes[0] = 500
			cfg.HTTPOptions.ExtraBody["nested"].(map[string]any)["flag"] = false
			cfg.HTTPOptions.ExtraBody["nums"].([]int64)[0] = int64(id + 100)

			if ep := target.LiveEndpoint(); ep != AIStudioLiveEndpoint {
				t.Errorf("worker %d LiveEndpoint = %q", id, ep)
			}
			if res := target.ModelResource("publishers/google/models/models/gemini-2.5"); res != "" {
				t.Errorf("worker %d expected double prefix rejected, got %q", id, res)
			}
		}(i)
	}
	wg.Wait()

	if sharedOpts.Headers.Get("X-R125") != "orig" {
		t.Fatalf("shared Headers mutated: %q", sharedOpts.Headers.Get("X-R125"))
	}
	if *sharedOpts.Timeout != 3*time.Second {
		t.Fatalf("shared Timeout mutated: %v", *sharedOpts.Timeout)
	}
	if *sharedOpts.RetryOptions.Attempts != 4 {
		t.Fatalf("shared Attempts mutated: %d", *sharedOpts.RetryOptions.Attempts)
	}
	if sharedOpts.RetryOptions.HTTPStatusCodes[0] != 429 {
		t.Fatalf("shared HTTPStatusCodes mutated: %v", sharedOpts.RetryOptions.HTTPStatusCodes)
	}
	if !sharedOpts.ExtraBody["nested"].(map[string]any)["flag"].(bool) {
		t.Fatalf("shared ExtraBody nested map mutated")
	}
	if sharedOpts.ExtraBody["nums"].([]int64)[0] != 1 {
		t.Fatalf("shared ExtraBody slice mutated")
	}
}

func TestAIClientHardenR125_RetryBoundsAndCanceledContextIsolation(t *testing.T) {
	t.Parallel()

	target := ForAPIKey("dummy-retry-r125")

	// Attempts < 1 clamps to 1, InitialDelay > MaxDelay bumps MaxDelay up, ExpBase +Inf clamps.
	att := int32(0)
	initDelay := 12.5
	maxDelay := 2.0
	expBase := math.Inf(1)
	jitter := math.Inf(-1)
	cfg, err := target.ClientConfig(genai.HTTPOptions{
		RetryOptions: &genai.HTTPRetryOptions{
			Attempts:     &att,
			InitialDelay: &initDelay,
			MaxDelay:     &maxDelay,
			ExpBase:      &expBase,
			Jitter:       &jitter,
		},
	})
	if err != nil {
		t.Fatalf("ClientConfig: %v", err)
	}
	ro := cfg.HTTPOptions.RetryOptions
	if *ro.Attempts != 1 {
		t.Fatalf("Attempts = %d, want 1", *ro.Attempts)
	}
	if *ro.MaxDelay != initDelay {
		t.Fatalf("MaxDelay = %v, want %v (bumped to InitialDelay)", *ro.MaxDelay, initDelay)
	}
	if *ro.ExpBase != maxClientRetryExpBase {
		t.Fatalf("ExpBase = %v, want %v", *ro.ExpBase, maxClientRetryExpBase)
	}
	if *ro.Jitter != 0 {
		t.Fatalf("Jitter = %v, want 0", *ro.Jitter)
	}

	// Pre-expired context fails fast before creating SDK client.
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if _, err := target.NewClient(expired); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("NewClient(expired) err = %v, want context.DeadlineExceeded", err)
	}
}

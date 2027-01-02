package aiclient

import (
	"context"
	"errors"
	"math"
	"net/http"
	"sync"
	"testing"
	"time"

	"google.golang.org/genai"
)

func TestAIClientHardenR121_ValidateTargetAndCleanURLHostEdges(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		target  Target
		wantErr error
		wantAny bool
	}{
		{name: "valid gemini", target: ForAPIKey("dummy-key-r121")},
		{name: "valid vertex", target: ForVertex("dummy-project-r121", "us-central1")},
		{name: "gemini empty key", target: Target{Backend: genai.BackendGeminiAPI}, wantAny: true},
		{name: "gemini whitespace key", target: Target{Backend: genai.BackendGeminiAPI, APIKey: " \t\n "}, wantAny: true},
		{name: "vertex empty project", target: Target{Backend: genai.BackendVertexAI}, wantAny: true},
		{name: "vertex whitespace project", target: Target{Backend: genai.BackendVertexAI, Project: "  "}, wantAny: true},
		{name: "unspecified backend", target: Target{}, wantErr: ErrInvalidBackend},
		{name: "unknown backend", target: Target{Backend: genai.Backend(99)}, wantErr: ErrInvalidBackend},
	}

	for _, tc := range cases {
		err := tc.target.ValidateTarget()
		switch {
		case tc.wantErr != nil:
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("%s: ValidateTarget() = %v, want %v", tc.name, err, tc.wantErr)
			}
		case tc.wantAny:
			if err == nil {
				t.Errorf("%s: ValidateTarget() = nil, want error", tc.name)
			}
		default:
			if err != nil {
				t.Errorf("%s: ValidateTarget() = %v, want nil", tc.name, err)
			}
		}
	}

	hostCases := []struct {
		host string
		port string
		want bool
	}{
		{host: "example.com", port: "", want: true},
		{host: "example.com:443", port: "443", want: true},
		{host: "[::1]:8080", port: "8080", want: true},
		{host: "example.com:", port: "", want: false},
		{host: "example\\bad.com", port: "", want: false},
		{host: "example%2ecom", port: "", want: false},
		{host: "example.com\n", port: "", want: false},
		{host: "example.com\x00", port: "", want: false},
		{host: "example.com bad", port: "", want: false},
		{host: "example.com:0", port: "0", want: false},
		{host: "example.com:65536", port: "65536", want: false},
		{host: "example.com:abc", port: "abc", want: false},
	}

	for _, tc := range hostCases {
		if got := isCleanURLHost(tc.host, tc.port); got != tc.want {
			t.Errorf("isCleanURLHost(%q, %q) = %v, want %v", tc.host, tc.port, got, tc.want)
		}
	}
}

func TestAIClientHardenR121_CloneExtraBodyNilAndDepthGuard(t *testing.T) {
	t.Parallel()

	if got := cloneExtraBodyMap(nil, 0); got != nil {
		t.Fatalf("cloneExtraBodyMap(nil, 0) = %v, want nil", got)
	}

	// Verify depth limit stops recursion cleanly while returning a distinct outer map.
	deepSrc := map[string]any{"leaf": "val"}
	deepDst := cloneExtraBodyMap(deepSrc, maxExtraBodyCloneDepth)
	if deepDst["leaf"] != "val" {
		t.Fatalf("deepDst[leaf] = %v, want val", deepDst["leaf"])
	}
	deepDst["leaf"] = "mutated"
	if deepSrc["leaf"] != "val" {
		t.Fatalf("mutating deepDst mutated deepSrc: %v", deepSrc["leaf"])
	}

	// Verify nil elements inside map[string][]any and [][]any are preserved safely.
	src := map[string]any{
		"nilSliceMap": map[string][]any{
			"empty": nil,
			"items": {map[string]any{"k": "v"}},
		},
		"matrix": [][]any{
			nil,
			{"a"},
		},
		"u32":   map[string]uint32{"one": 1},
		"u64":   map[string]uint64{"two": 2},
		"flags": []map[string]bool{{"ok": true}},
	}
	var nilBoolMaps []map[string]bool
	src["nilFlags"] = nilBoolMaps

	cloned := cloneExtraBodyMap(src, 0)

	// Mutate cloned containers and confirm originals remain unchanged.
	clonedNilSliceMap := cloned["nilSliceMap"].(map[string][]any)
	if clonedNilSliceMap["empty"] != nil {
		t.Fatalf("expected nil slice preserved in map[string][]any")
	}
	clonedNilSliceMap["items"][0].(map[string]any)["k"] = "changed"
	if orig := src["nilSliceMap"].(map[string][]any)["items"][0].(map[string]any)["k"]; orig != "v" {
		t.Fatalf("original nested map mutated: %v", orig)
	}

	clonedMatrix := cloned["matrix"].([][]any)
	if clonedMatrix[0] != nil {
		t.Fatalf("expected nil row preserved in [][]any")
	}
	clonedMatrix[1][0] = "z"
	if orig := src["matrix"].([][]any)[1][0]; orig != "a" {
		t.Fatalf("original matrix mutated: %v", orig)
	}

	cloned["u32"].(map[string]uint32)["one"] = 99
	if orig := src["u32"].(map[string]uint32)["one"]; orig != 1 {
		t.Fatalf("original map[string]uint32 mutated: %v", orig)
	}

	cloned["u64"].(map[string]uint64)["two"] = 88
	if orig := src["u64"].(map[string]uint64)["two"]; orig != 2 {
		t.Fatalf("original map[string]uint64 mutated: %v", orig)
	}

	cloned["flags"].([]map[string]bool)[0]["ok"] = false
	if orig := src["flags"].([]map[string]bool)[0]["ok"]; !orig {
		t.Fatalf("original []map[string]bool mutated: %v", orig)
	}
	if cloned["nilFlags"].([]map[string]bool) != nil {
		t.Fatalf("expected nil []map[string]bool preserved")
	}
}

func TestAIClientHardenR121_SharedHTTPOptionsConcurrentMutationRace(t *testing.T) {
	t.Parallel()

	timeout := 5 * time.Second
	attempts := int32(99)
	initDelay := math.Inf(1)
	maxDelay := -1.0
	expBase := math.NaN()
	jitter := 100.0
	codes := []int32{429, 503}

	shared := genai.HTTPOptions{
		BaseURL:    "https://generativelanguage.googleapis.com",
		APIVersion: "v1beta",
		Headers:    http.Header{"X-Test": {"orig"}},
		Timeout:    &timeout,
		RetryOptions: &genai.HTTPRetryOptions{
			Attempts:        &attempts,
			InitialDelay:    &initDelay,
			MaxDelay:        &maxDelay,
			ExpBase:         &expBase,
			Jitter:          &jitter,
			HTTPStatusCodes: codes,
		},
		ExtraBody: map[string]any{
			"u32":   map[string]uint32{"a": 1},
			"u64":   map[string]uint64{"b": 2},
			"flags": []map[string]bool{{"enabled": true}},
			"nested": map[string][]any{
				"empty": nil,
				"list":  {map[string]any{"v": 1}},
			},
			"rows": [][]any{nil, {"x"}},
		},
	}

	target := ForAPIKey("dummy-key-race-r121")
	const workers = 24
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(id int) {
			defer wg.Done()
			cfg, err := target.ClientConfig(shared)
			if err != nil {
				t.Errorf("worker %d ClientConfig: %v", id, err)
				return
			}

			// Mutate every cloned field on the caller-owned copy.
			cfg.HTTPOptions.Headers.Set("X-Test", "mutated")
			*cfg.HTTPOptions.Timeout = time.Duration(id+1) * time.Second
			*cfg.HTTPOptions.RetryOptions.Attempts = int32(id%5 + 1)
			cfg.HTTPOptions.RetryOptions.HTTPStatusCodes[0] = 500
			cfg.HTTPOptions.ExtraBody["u32"].(map[string]uint32)["a"] = uint32(id)
			cfg.HTTPOptions.ExtraBody["u64"].(map[string]uint64)["b"] = uint64(id)
			cfg.HTTPOptions.ExtraBody["flags"].([]map[string]bool)[0]["enabled"] = false
			cfg.HTTPOptions.ExtraBody["nested"].(map[string][]any)["list"][0].(map[string]any)["v"] = id
			cfg.HTTPOptions.ExtraBody["rows"].([][]any)[1][0] = id

			if *cfg.HTTPOptions.RetryOptions.InitialDelay != maxClientRetryDelaySec {
				t.Errorf("worker %d InitialDelay = %v, want %v", id, *cfg.HTTPOptions.RetryOptions.InitialDelay, maxClientRetryDelaySec)
			}
			if *cfg.HTTPOptions.RetryOptions.MaxDelay != maxClientRetryDelaySec {
				t.Errorf("worker %d MaxDelay = %v, want %v", id, *cfg.HTTPOptions.RetryOptions.MaxDelay, maxClientRetryDelaySec)
			}
			if *cfg.HTTPOptions.RetryOptions.ExpBase != 0 {
				t.Errorf("worker %d ExpBase = %v, want 0", id, *cfg.HTTPOptions.RetryOptions.ExpBase)
			}
			if *cfg.HTTPOptions.RetryOptions.Jitter != maxClientRetryJitter {
				t.Errorf("worker %d Jitter = %v, want %v", id, *cfg.HTTPOptions.RetryOptions.Jitter, maxClientRetryJitter)
			}
		}(i)
	}
	wg.Wait()

	if shared.Headers.Get("X-Test") != "orig" {
		t.Fatalf("shared Headers mutated: %q", shared.Headers.Get("X-Test"))
	}
	if *shared.Timeout != 5*time.Second {
		t.Fatalf("shared Timeout mutated: %v", *shared.Timeout)
	}
	if *shared.RetryOptions.Attempts != 99 {
		t.Fatalf("shared Attempts mutated: %d", *shared.RetryOptions.Attempts)
	}
	if shared.RetryOptions.HTTPStatusCodes[0] != 429 {
		t.Fatalf("shared HTTPStatusCodes mutated: %v", shared.RetryOptions.HTTPStatusCodes)
	}
	if shared.ExtraBody["u32"].(map[string]uint32)["a"] != 1 {
		t.Fatalf("shared u32 mutated")
	}
	if shared.ExtraBody["u64"].(map[string]uint64)["b"] != 2 {
		t.Fatalf("shared u64 mutated")
	}
	if !shared.ExtraBody["flags"].([]map[string]bool)[0]["enabled"] {
		t.Fatalf("shared flags mutated")
	}
}

func TestAIClientHardenR121_NewClientCanceledContextAndNegativeTimeout(t *testing.T) {
	t.Parallel()

	target := ForAPIKey("dummy-key-ctx-r121")
	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := target.NewClient(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("NewClient(canceled) err = %v, want context.Canceled", err)
	}

	neg := -time.Millisecond
	if _, err := target.ClientConfig(genai.HTTPOptions{Timeout: &neg}); err == nil {
		t.Fatalf("ClientConfig with negative timeout returned nil error")
	}
}

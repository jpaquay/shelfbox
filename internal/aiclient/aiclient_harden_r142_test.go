package aiclient

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/genai"
)

func TestAIClientHardenR142_TypedNilUintSlicesAndDeepMapIsolationRace(t *testing.T) {
	t.Parallel()

	target := ForAPIKey("dummy-aiclient-r142-key")

	var (
		nilMapUint   map[string][]uint
		nilMapUint32 map[string][]uint32
		nilMapUint64 map[string][]uint64
		nilNestedAny [][]any
		nilInnerMap  map[string]map[string]any
		nilMapSlice  map[string][]any
	)

	sharedExtra := map[string]any{
		"nil_u":      nilMapUint,
		"nil_u32":    nilMapUint32,
		"nil_u64":    nilMapUint64,
		"nil_nested": nilNestedAny,
		"nil_inner":  nilInnerMap,
		"nil_ms":     nilMapSlice,
		"pop_u":      map[string][]uint{"a": {1, 2}},
		"pop_u32":    map[string][]uint32{"b": {3, 4}},
		"pop_u64":    map[string][]uint64{"c": {5, 6}},
		"nested_any": [][]any{nil, {map[string]any{"k": "v"}}, {}},
		"inner_map":  map[string]map[string]any{"nil": nil, "ok": {"x": []uint{7, 8}}},
		"map_slice":  map[string][]any{"nil": nil, "ok": {[]uint32{9, 10}}},
	}

	opt := genai.HTTPOptions{ExtraBody: sharedExtra}
	const workers = 16
	var wg sync.WaitGroup
	errs := make(chan error, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			cfg, err := target.ClientConfig(opt)
			if err != nil {
				errs <- err
				return
			}
			eb := cfg.HTTPOptions.ExtraBody
			if got := eb["nil_u"].(map[string][]uint); got != nil {
				errs <- errors.New("expected nil map[string][]uint")
				return
			}
			if got := eb["nil_u32"].(map[string][]uint32); got != nil {
				errs <- errors.New("expected nil map[string][]uint32")
				return
			}
			if got := eb["nil_u64"].(map[string][]uint64); got != nil {
				errs <- errors.New("expected nil map[string][]uint64")
				return
			}
			if got := eb["nil_nested"].([][]any); got != nil {
				errs <- errors.New("expected nil [][]any")
				return
			}
			if got := eb["nil_inner"].(map[string]map[string]any); got != nil {
				errs <- errors.New("expected nil map[string]map[string]any")
				return
			}
			if got := eb["nil_ms"].(map[string][]any); got != nil {
				errs <- errors.New("expected nil map[string][]any")
				return
			}

			// Mutate cloned slices and nested maps; caller's sharedExtra must stay untouched.
			pu := eb["pop_u"].(map[string][]uint)
			pu["a"][0] = uint(100 + id)
			pu32 := eb["pop_u32"].(map[string][]uint32)
			pu32["b"][0] = uint32(200 + id)
			pu64 := eb["pop_u64"].(map[string][]uint64)
			pu64["c"][0] = uint64(300 + id)

			nested := eb["nested_any"].([][]any)
			if nested[0] != nil {
				errs <- errors.New("expected preserved nil inner slice in [][]any")
				return
			}
			nested[1][0].(map[string]any)["k"] = "mutated"

			inner := eb["inner_map"].(map[string]map[string]any)
			if inner["nil"] != nil {
				errs <- errors.New("expected preserved nil inner map")
				return
			}
			inner["ok"]["x"].([]uint)[0] = uint(400 + id)

			ms := eb["map_slice"].(map[string][]any)
			if ms["nil"] != nil {
				errs <- errors.New("expected preserved nil inner []any")
				return
			}
			ms["ok"][0].([]uint32)[0] = uint32(500 + id)
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent clone error: %v", err)
	}

	if got := sharedExtra["pop_u"].(map[string][]uint)["a"][0]; got != 1 {
		t.Fatalf("shared pop_u mutated: %d", got)
	}
	if got := sharedExtra["pop_u32"].(map[string][]uint32)["b"][0]; got != 3 {
		t.Fatalf("shared pop_u32 mutated: %d", got)
	}
	if got := sharedExtra["pop_u64"].(map[string][]uint64)["c"][0]; got != 5 {
		t.Fatalf("shared pop_u64 mutated: %d", got)
	}
	if got := sharedExtra["nested_any"].([][]any)[1][0].(map[string]any)["k"]; got != "v" {
		t.Fatalf("shared nested_any mutated: %v", got)
	}
	if got := sharedExtra["inner_map"].(map[string]map[string]any)["ok"]["x"].([]uint)[0]; got != 7 {
		t.Fatalf("shared inner_map mutated: %d", got)
	}
	if got := sharedExtra["map_slice"].(map[string][]any)["ok"][0].([]uint32)[0]; got != 9 {
		t.Fatalf("shared map_slice mutated: %d", got)
	}
}

func TestAIClientHardenR142_ClientConfigSchemeTimeoutStatusCodesAndRetryBounds(t *testing.T) {
	t.Parallel()

	target := ForAPIKey("dummy-aiclient-r142-key")
	ptrF64 := func(v float64) *float64 { return &v }
	ptrI32 := func(v int32) *int32 { return &v }

	// Valid edge BaseURLs: uppercase scheme, IPv6 bracketed host with valid port, trailing slash.
	for _, good := range []string{
		"HTTPS://example.test",
		"http://[::1]:8080/v1/",
		"  https://api.example.test:443/proxy  ",
	} {
		cfg, err := target.ClientConfig(genai.HTTPOptions{BaseURL: good})
		if err != nil {
			t.Errorf("ClientConfig(%q) unexpected error: %v", good, err)
			continue
		}
		if cfg.HTTPOptions.BaseURL != strings.TrimSpace(good) {
			t.Errorf("BaseURL = %q, want %q", cfg.HTTPOptions.BaseURL, strings.TrimSpace(good))
		}
	}

	// Leading-zero port and negative timeout must fail closed.
	if _, err := target.ClientConfig(genai.HTTPOptions{BaseURL: "http://example.test:080"}); err == nil {
		t.Fatal("expected leading-zero port to be rejected")
	}
	negTimeout := -1 * time.Millisecond
	if _, err := target.ClientConfig(genai.HTTPOptions{Timeout: &negTimeout}); err == nil {
		t.Fatal("expected negative timeout to be rejected")
	}

	// Zero timeout is accepted and cloned to a distinct pointer.
	zeroTimeout := time.Duration(0)
	emptyCodes := []int32{}
	sharedOpt := genai.HTTPOptions{
		Timeout: &zeroTimeout,
		Headers: http.Header{"X-Test": {"r142"}},
		RetryOptions: &genai.HTTPRetryOptions{
			Attempts:        ptrI32(0),
			InitialDelay:    ptrF64(999),
			MaxDelay:        ptrF64(5),
			ExpBase:         ptrF64(math.Inf(1)),
			Jitter:          ptrF64(math.Inf(1)),
			HTTPStatusCodes: emptyCodes,
		},
	}

	var wg sync.WaitGroup
	errs := make(chan error, 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cfg, err := target.ClientConfig(sharedOpt)
			if err != nil {
				errs <- err
				return
			}
			if cfg.HTTPOptions.Timeout == nil || cfg.HTTPOptions.Timeout == &zeroTimeout || *cfg.HTTPOptions.Timeout != 0 {
				errs <- errors.New("expected isolated zero Timeout pointer")
				return
			}
			ro := cfg.HTTPOptions.RetryOptions
			if ro.Attempts == nil || *ro.Attempts != 1 {
				errs <- errors.New("expected Attempts clamped to 1")
				return
			}
			if ro.InitialDelay == nil || *ro.InitialDelay != maxClientRetryDelaySec {
				errs <- errors.New("expected InitialDelay clamped to maxClientRetryDelaySec")
				return
			}
			if ro.MaxDelay == nil || *ro.MaxDelay != maxClientRetryDelaySec {
				errs <- errors.New("expected MaxDelay raised to clamped InitialDelay")
				return
			}
			if ro.ExpBase == nil || *ro.ExpBase != maxClientRetryExpBase {
				errs <- errors.New("expected ExpBase clamped to maxClientRetryExpBase")
				return
			}
			if ro.Jitter == nil || *ro.Jitter != maxClientRetryJitter {
				errs <- errors.New("expected Jitter clamped to maxClientRetryJitter")
				return
			}
			if ro.HTTPStatusCodes == nil || len(ro.HTTPStatusCodes) != 0 {
				errs <- errors.New("expected cloned non-nil empty HTTPStatusCodes")
				return
			}
			// Mutate cloned Header and Timeout; shared input must not change.
			cfg.HTTPOptions.Headers.Set("X-Test", "changed")
			*cfg.HTTPOptions.Timeout = time.Second
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent ClientConfig error: %v", err)
	}
	if zeroTimeout != 0 || sharedOpt.Headers.Get("X-Test") != "r142" {
		t.Fatal("shared HTTPOptions was mutated")
	}

	// InitialDelay > max with nil MaxDelay leaves MaxDelay nil.
	cfgNilMax, err := target.ClientConfig(genai.HTTPOptions{
		RetryOptions: &genai.HTTPRetryOptions{InitialDelay: ptrF64(math.Inf(1))},
	})
	if err != nil {
		t.Fatalf("ClientConfig nil MaxDelay: %v", err)
	}
	if cfgNilMax.HTTPOptions.RetryOptions.MaxDelay != nil || *cfgNilMax.HTTPOptions.RetryOptions.InitialDelay != maxClientRetryDelaySec {
		t.Fatalf("unexpected retry clamping: %+v", cfgNilMax.HTTPOptions.RetryOptions)
	}
}

func TestAIClientHardenR142_ResolveAliasesValidateTargetAndVertexCaseBounds(t *testing.T) {
	t.Parallel()

	// ResolveServer mode aliases and precedence.
	tAPI, err := ResolveServer("  API_KEY  ", "  dummy-k-142  ", "ignored-proj", "us-east1")
	if err != nil || !tAPI.IsAIStudio() || tAPI.APIKey != "dummy-k-142" {
		t.Fatalf("ResolveServer api_key = (%+v, %v)", tAPI, err)
	}
	tGem, err := ResolveServer("GEMINI", "dummy-k-gem", "", "")
	if err != nil || !tGem.IsAIStudio() {
		t.Fatalf("ResolveServer GEMINI = (%+v, %v)", tGem, err)
	}
	tVert, err := ResolveServer("vertexai", "ignored-key", "  demo-proj  ", "  ")
	if err != nil || !tVert.IsVertex() || tVert.EffectiveLocation() != DefaultVertexLocation {
		t.Fatalf("ResolveServer vertexai = (%+v, %v)", tVert, err)
	}
	tAuto, err := ResolveServer("AUTO", "dummy-k-auto", "demo-proj", "europe-west1")
	if err != nil || !tAuto.IsAIStudio() {
		t.Fatalf("ResolveServer AUTO should prefer API key: (%+v, %v)", tAuto, err)
	}

	// Resolve with whitespace-only userAPIKey falls back to server or returns ErrNoBackendConfigured.
	if got, err := Resolve("   \t ", tVert); err != nil || !got.IsVertex() {
		t.Fatalf("Resolve fallback vertex = (%+v, %v)", got, err)
	}
	if _, err := Resolve("  ", Target{Backend: genai.BackendGeminiAPI, APIKey: "   "}); !errors.Is(err, ErrNoBackendConfigured) {
		t.Fatalf("Resolve unconfigured = %v, want ErrNoBackendConfigured", err)
	}
	if got, err := Resolve("dummy-byok-r142", Target{Backend: genai.Backend(99)}); err != nil || !got.IsAIStudio() {
		t.Fatalf("Resolve BYOK over invalid server = (%+v, %v)", got, err)
	}

	// ValidateTarget matrix.
	for _, tc := range []struct {
		name    string
		target  Target
		wantErr bool
	}{
		{"unspecified", Target{}, true},
		{"unknown", Target{Backend: genai.Backend(42)}, true},
		{"gemini_ws_key", Target{Backend: genai.BackendGeminiAPI, APIKey: "   "}, true},
		{"vertex_ws_proj", Target{Backend: genai.BackendVertexAI, Project: "\t"}, true},
		{"gemini_ok", ForAPIKey("dummy-valid-r142"), false},
		{"vertex_ok", ForVertex("demo-proj", ""), false},
	} {
		err := tc.target.ValidateTarget()
		if (err != nil) != tc.wantErr {
			t.Errorf("ValidateTarget(%s) err=%v, wantErr=%v", tc.name, err, tc.wantErr)
		}
	}

	// VertexLiveEndpoint length and casing bounds (63 allowed, 64 rejected).
	loc63 := strings.Repeat("a", 63)
	loc64 := strings.Repeat("a", 64)
	if got := VertexLiveEndpoint("  GlObAl  "); !strings.HasPrefix(got, "wss://aiplatform.googleapis.com/") {
		t.Fatalf("VertexLiveEndpoint global = %q", got)
	}
	if got := VertexLiveEndpoint(loc63); !strings.HasPrefix(got, "wss://"+loc63+"-aiplatform.googleapis.com/") {
		t.Fatalf("VertexLiveEndpoint 63-char = %q", got)
	}
	if got := VertexLiveEndpoint(loc64); got != "" {
		t.Fatalf("VertexLiveEndpoint 64-char should be rejected, got %q", got)
	}
	if got := VertexLiveEndpoint("bad-"); got != "" {
		t.Fatalf("VertexLiveEndpoint trailing dash should be rejected, got %q", got)
	}

	// VertexModelResource full path casing, mismatch, and double-publisher rejection.
	wantRes := "projects/demo-proj/locations/europe-west1/publishers/google/models/gemini-2.5-flash"
	if got := VertexModelResource("demo-proj", "EUROPE-WEST1", "projects/demo-proj/locations/GLOBAL/publishers/google/models/gemini-2.5-flash"); got != wantRes {
		t.Fatalf("VertexModelResource normalized = %q, want %q", got, wantRes)
	}
	for _, badModel := range []string{
		"projects/other-proj/locations/us-central1/publishers/google/models/gemini-2.5-flash",
		"projects/demo-proj/locations/us-central1/publishers/google/models/a/publishers/google/models/b",
		"projects/demo-proj/locations/us-central1/publishers/google/models/models/gemini-2.5-flash",
		"projects/demo-proj/locations/-bad/publishers/google/models/gemini-2.5-flash",
	} {
		if got := VertexModelResource("demo-proj", "us-central1", badModel); got != "" {
			t.Errorf("VertexModelResource(%q) = %q, want empty", badModel, got)
		}
	}

	// Target.ModelResource strips single publishers prefix and rejects nested models/.
	if got := tAPI.ModelResource("publishers/google/models/gemini-2.5-flash"); got != "models/gemini-2.5-flash" {
		t.Fatalf("AI Studio ModelResource = %q", got)
	}
	if got := tAPI.ModelResource("models/models/gemini-2.5-flash"); got != "" {
		t.Fatalf("AI Studio nested models/ should be rejected, got %q", got)
	}
	if got := (Target{}).ModelResource("gemini-2.5-flash"); got != "" {
		t.Fatalf("unpinned ModelResource should be empty, got %q", got)
	}

	// NewClient offline checks: nil ctx with invalid target (no panic) and deadline-exceeded ctx.
	var nilCtx context.Context
	if _, err := (Target{}).NewClient(nilCtx); !errors.Is(err, ErrInvalidBackend) {
		t.Fatalf("NewClient(nil) = %v, want ErrInvalidBackend", err)
	}
	expiredCtx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if _, err := tAPI.NewClient(expiredCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("NewClient(expired) = %v, want DeadlineExceeded", err)
	}
}

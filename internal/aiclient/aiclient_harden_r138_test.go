package aiclient

import (
	"errors"
	"math"
	"net/http"
	"strings"
	"sync"
	"testing"

	"google.golang.org/genai"
)

func TestAIClientHardenR138_RetryPartialNilAndBaseURLUnicodeEdges(t *testing.T) {
	t.Parallel()

	ptrI32 := func(v int32) *int32 { return &v }
	ptrF64 := func(v float64) *float64 { return &v }

	target := ForAPIKey("dummy-aiclient-r138-key")

	// Unicode whitespace-only BaseURL and APIVersion normalize to empty strings.
	cfgWS, err := target.ClientConfig(genai.HTTPOptions{
		BaseURL:    "\u00a0\u2003",
		APIVersion: "\u3000",
		Headers:    http.Header{},
	})
	if err != nil {
		t.Fatalf("unicode whitespace HTTPOptions unexpected err: %v", err)
	}
	if cfgWS.HTTPOptions.BaseURL != "" || cfgWS.HTTPOptions.APIVersion != "" {
		t.Fatalf("expected empty BaseURL/APIVersion, got (%q, %q)", cfgWS.HTTPOptions.BaseURL, cfgWS.HTTPOptions.APIVersion)
	}
	if cfgWS.HTTPOptions.Headers == nil {
		t.Fatal("expected cloned non-nil empty Headers map")
	}

	// Additional BaseURL rejections (scheme-only, negative port, IPv6 zone percent, trailing colon).
	for _, bad := range []string{
		"https://",
		"http://example.com:-1",
		"http://[fe80::1%25eth0]:8080",
		"https://example.com:",
		"http://[::1]:0/v1",
		"http://example.com:99999",
		"https://user:pass@example.com",
	} {
		if _, err := target.ClientConfig(genai.HTTPOptions{BaseURL: bad}); err == nil {
			t.Errorf("expected BaseURL %q to be rejected", bad)
		}
	}

	// Empty non-nil RetryOptions produces a distinct pointer with all nil fields.
	emptyRO := &genai.HTTPRetryOptions{}
	cfgEmptyRO, err := target.ClientConfig(genai.HTTPOptions{RetryOptions: emptyRO})
	if err != nil {
		t.Fatalf("empty RetryOptions unexpected err: %v", err)
	}
	if cfgEmptyRO.HTTPOptions.RetryOptions == nil || cfgEmptyRO.HTTPOptions.RetryOptions == emptyRO {
		t.Fatal("expected cloned distinct non-nil RetryOptions pointer")
	}
	ro := cfgEmptyRO.HTTPOptions.RetryOptions
	if ro.Attempts != nil || ro.InitialDelay != nil || ro.MaxDelay != nil || ro.ExpBase != nil || ro.Jitter != nil || ro.HTTPStatusCodes != nil {
		t.Fatalf("expected all RetryOptions fields nil, got %+v", ro)
	}

	// Partial-nil pointer combinations and extreme integer/float bounds under -race.
	partialCases := []struct {
		name    string
		in      genai.HTTPRetryOptions
		checkFn func(t *testing.T, got *genai.HTTPRetryOptions)
	}{
		{
			name: "min_max_int32_attempts",
			in:   genai.HTTPRetryOptions{Attempts: ptrI32(math.MinInt32)},
			checkFn: func(t *testing.T, got *genai.HTTPRetryOptions) {
				if got.Attempts == nil || *got.Attempts != 1 {
					t.Errorf("Attempts = %v, want 1", got.Attempts)
				}
			},
		},
		{
			name: "max_int32_attempts",
			in:   genai.HTTPRetryOptions{Attempts: ptrI32(math.MaxInt32)},
			checkFn: func(t *testing.T, got *genai.HTTPRetryOptions) {
				if got.Attempts == nil || *got.Attempts != maxClientRetryAttempts {
					t.Errorf("Attempts = %v, want %d", got.Attempts, maxClientRetryAttempts)
				}
			},
		},
		{
			name: "nil_initial_nan_max",
			in:   genai.HTTPRetryOptions{MaxDelay: ptrF64(math.NaN())},
			checkFn: func(t *testing.T, got *genai.HTTPRetryOptions) {
				if got.InitialDelay != nil {
					t.Errorf("expected nil InitialDelay, got %v", *got.InitialDelay)
				}
				if got.MaxDelay == nil || *got.MaxDelay != 0 {
					t.Errorf("MaxDelay = %v, want 0", got.MaxDelay)
				}
			},
		},
		{
			name: "neg_inf_initial_nil_max",
			in:   genai.HTTPRetryOptions{InitialDelay: ptrF64(math.Inf(-1))},
			checkFn: func(t *testing.T, got *genai.HTTPRetryOptions) {
				if got.InitialDelay == nil || *got.InitialDelay != 0 {
					t.Errorf("InitialDelay = %v, want 0", got.InitialDelay)
				}
				if got.MaxDelay != nil {
					t.Errorf("expected nil MaxDelay, got %v", *got.MaxDelay)
				}
			},
		},
		{
			name: "neg_zero_delay_and_nil_codes",
			in: genai.HTTPRetryOptions{
				InitialDelay: ptrF64(math.Copysign(0, -1)),
				MaxDelay:     ptrF64(math.Copysign(0, -1)),
				ExpBase:      ptrF64(-0.5),
				Jitter:       ptrF64(math.Inf(-1)),
			},
			checkFn: func(t *testing.T, got *genai.HTTPRetryOptions) {
				if got.InitialDelay == nil || *got.InitialDelay != 0 || got.MaxDelay == nil || *got.MaxDelay != 0 {
					t.Errorf("delays = (%v, %v), want (0, 0)", got.InitialDelay, got.MaxDelay)
				}
				if got.ExpBase == nil || *got.ExpBase != 0 || got.Jitter == nil || *got.Jitter != 0 {
					t.Errorf("exp/jit = (%v, %v), want (0, 0)", got.ExpBase, got.Jitter)
				}
				if got.HTTPStatusCodes != nil {
					t.Errorf("expected nil HTTPStatusCodes, got %#v", got.HTTPStatusCodes)
				}
			},
		},
	}

	var wg sync.WaitGroup
	for _, tc := range partialCases {
		tc := tc
		wg.Add(1)
		go func() {
			defer wg.Done()
			shared := tc.in
			for i := 0; i < 8; i++ {
				cfg, err := target.ClientConfig(genai.HTTPOptions{RetryOptions: &shared})
				if err != nil {
					t.Errorf("%s: unexpected err: %v", tc.name, err)
					return
				}
				tc.checkFn(t, cfg.HTTPOptions.RetryOptions)
			}
		}()
	}
	wg.Wait()
}

func TestAIClientHardenR138_ExtraBodyRemainingTypesAndDepthBoundaryRace(t *testing.T) {
	t.Parallel()

	target := ForVertex("proj-r138", "us-central1")

	buildNested := func(depth int) map[string]any {
		leaf := map[string]any{"v": "orig"}
		cur := leaf
		for i := 0; i < depth; i++ {
			cur = map[string]any{"next": cur}
		}
		return cur
	}

	shared := map[string]any{
		"m_str_str": map[string]map[string]string{"a": {"k": "orig"}},
		"m_str_any": map[string]map[string]any{"a": {"k": "orig"}, "nil": nil},
		"m_i32":     map[string][]int32{"a": {1, 2}},
		"m_i64":     map[string][]int64{"a": {3, 4}},
		"m_u":       map[string][]uint{"a": {5, 6}},
		"m_u32":     map[string][]uint32{"a": {7, 8}},
		"m_u64":     map[string][]uint64{"a": {9, 10}},
		"m_f32":     map[string][]float32{"a": {1.5}},
		"m_f64":     map[string][]float64{"a": {2.5}},
		"m_bool":    map[string][]bool{"a": {true}},
		"m_bytes":   map[string][]byte{"a": []byte("ab")},
		"ss_int":    [][]int{{1, 2}},
		"ss_f64":    [][]float64{{1.25}},
		"ss_byte":   [][]byte{[]byte("xy")},
		"ss_any":    [][]any{nil, {"elem"}},
		"sm_int":    []map[string]int{{"k": 1}},
		"sm_f64":    []map[string]float64{{"k": 1.5}},
		"sm_bool":   []map[string]bool{{"k": true}},
		"s_u":       []uint{1},
		"s_u32":     []uint32{2},
		"s_u64":     []uint64{3},
		"s_f32":     []float32{4.5},
		"s_i32":     []int32{5},
		"s_i64":     []int64{6},
		"deep_ok":   buildNested(maxExtraBodyCloneDepth - 3),
	}

	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			cfg, err := target.ClientConfig(genai.HTTPOptions{ExtraBody: shared})
			if err != nil {
				t.Errorf("worker %d err: %v", id, err)
				return
			}
			eb := cfg.HTTPOptions.ExtraBody
			eb["m_str_str"].(map[string]map[string]string)["a"]["k"] = "mut"
			eb["m_str_any"].(map[string]map[string]any)["a"]["k"] = "mut"
			if eb["m_str_any"].(map[string]map[string]any)["nil"] != nil {
				t.Errorf("expected nil inner map preserved")
			}
			eb["m_i32"].(map[string][]int32)["a"][0] = 99
			eb["m_i64"].(map[string][]int64)["a"][0] = 99
			eb["m_u"].(map[string][]uint)["a"][0] = 99
			eb["m_u32"].(map[string][]uint32)["a"][0] = 99
			eb["m_u64"].(map[string][]uint64)["a"][0] = 99
			eb["m_f32"].(map[string][]float32)["a"][0] = 99
			eb["m_f64"].(map[string][]float64)["a"][0] = 99
			eb["m_bool"].(map[string][]bool)["a"][0] = false
			eb["m_bytes"].(map[string][]byte)["a"][0] = 'Z'
			eb["ss_int"].([][]int)[0][0] = 99
			eb["ss_f64"].([][]float64)[0][0] = 99
			eb["ss_byte"].([][]byte)[0][0] = 'Z'
			if eb["ss_any"].([][]any)[0] != nil {
				t.Errorf("expected nil inner []any preserved")
			}
			eb["ss_any"].([][]any)[1][0] = "mut"
			eb["sm_int"].([]map[string]int)[0]["k"] = 99
			eb["sm_f64"].([]map[string]float64)[0]["k"] = 99
			eb["sm_bool"].([]map[string]bool)[0]["k"] = false
			eb["s_u"].([]uint)[0] = 99
			eb["s_u32"].([]uint32)[0] = 99
			eb["s_u64"].([]uint64)[0] = 99
			eb["s_f32"].([]float32)[0] = 99
			eb["s_i32"].([]int32)[0] = 99
			eb["s_i64"].([]int64)[0] = 99

			cur := eb["deep_ok"].(map[string]any)
			for i := 0; i < maxExtraBodyCloneDepth-3; i++ {
				cur = cur["next"].(map[string]any)
			}
			cur["v"] = "mut"
		}(w)
	}
	wg.Wait()

	if shared["m_str_str"].(map[string]map[string]string)["a"]["k"] != "orig" {
		t.Fatal("m_str_str mutated")
	}
	if shared["m_bool"].(map[string][]bool)["a"][0] != true {
		t.Fatal("m_bool mutated")
	}
	if shared["m_u"].(map[string][]uint)["a"][0] != 5 ||
		shared["m_u32"].(map[string][]uint32)["a"][0] != 7 ||
		shared["m_u64"].(map[string][]uint64)["a"][0] != 9 {
		t.Fatal("unsigned slice map mutated")
	}
	if string(shared["m_bytes"].(map[string][]byte)["a"]) != "ab" {
		t.Fatal("m_bytes mutated")
	}
	if shared["ss_any"].([][]any)[1][0] != "elem" {
		t.Fatal("ss_any mutated")
	}
	cur := shared["deep_ok"].(map[string]any)
	for i := 0; i < maxExtraBodyCloneDepth-3; i++ {
		cur = cur["next"].(map[string]any)
	}
	if cur["v"] != "orig" {
		t.Fatalf("deep_ok mutated: %v", cur["v"])
	}
}

func TestAIClientHardenR138_VertexPrefixCollisionAndResolveEdges(t *testing.T) {
	t.Parallel()

	// Project prefix collision must be rejected ("proj-a" vs "proj-a-2").
	if got := VertexModelResource("proj-a", "us-central1", "projects/proj-a-2/locations/us-central1/publishers/google/models/gemini-2.5-flash"); got != "" {
		t.Fatalf("prefix collision accepted: %q", got)
	}
	// Empty model after publisher prefix rejected.
	if got := VertexModelResource("proj-a", "us-central1", "projects/proj-a/locations/us-central1/publishers/google/models/   "); got != "" {
		t.Fatalf("empty model accepted: %q", got)
	}
	// Trailing extra segment rejected.
	if got := VertexModelResource("proj-a", "us-central1", "projects/proj-a/locations/us-central1/publishers/google/models/gemini-2.5-flash/extra"); got != "" {
		t.Fatalf("extra trailing segment accepted: %q", got)
	}
	// Trimmed project and uppercase location normalized.
	want := "projects/proj-a/locations/us-east1/publishers/google/models/gemini-2.5-flash"
	if got := VertexModelResource("  proj-a  ", " US-EAST1 ", "projects/proj-a/locations/EU-WEST1/publishers/google/models/gemini-2.5-flash"); got != want {
		t.Fatalf("VertexModelResource = %q, want %q", got, want)
	}
	// Empty location defaults to DefaultVertexLocation.
	wantDef := "projects/proj-a/locations/" + DefaultVertexLocation + "/publishers/google/models/gemini-2.5-flash"
	if got := VertexModelResource("proj-a", "   ", "projects/proj-a/locations/us-east1/publishers/google/models/gemini-2.5-flash"); got != wantDef {
		t.Fatalf("default location resource = %q, want %q", got, wantDef)
	}

	// ResolveServer rejects whitespace-only required fields in explicit modes.
	if _, err := ResolveServer("vertex", "dummy-key", "   ", "us-central1"); err == nil {
		t.Fatal("expected vertex mode with whitespace project to fail")
	}
	if _, err := ResolveServer("gemini", "   ", "proj-a", "us-central1"); err == nil {
		t.Fatal("expected gemini mode with whitespace key to fail")
	}
	// Auto mode prefers API key when both API key and Vertex project are present.
	if tgt, err := ResolveServer("auto", "  dummy-auto-r138  ", "proj-a", "us-central1"); err != nil || !tgt.IsAIStudio() || tgt.APIKey != "dummy-auto-r138" {
		t.Fatalf("auto preference = (%+v, %v)", tgt, err)
	}
	// Resolve trims configured AI Studio server APIKey and handles missing server config.
	if tgt, err := Resolve("", Target{Backend: genai.BackendGeminiAPI, APIKey: "  dummy-srv-r138  "}); err != nil || !tgt.IsAIStudio() || tgt.APIKey != "dummy-srv-r138" {
		t.Fatalf("configured server resolve = (%+v, %v)", tgt, err)
	}
	if _, err := Resolve("   ", Target{}); !errors.Is(err, ErrNoBackendConfigured) {
		t.Fatalf("empty resolve err = %v, want ErrNoBackendConfigured", err)
	}

	// Unconfigured Vertex/AI Studio helpers.
	emptyVertex := ForVertex("", "   ")
	if emptyVertex.IsConfigured() {
		t.Fatal("empty Vertex target must not be configured")
	}
	if got := emptyVertex.ModelResource("gemini-2.5-flash"); got != "" {
		t.Fatalf("empty Vertex ModelResource = %q, want empty", got)
	}
	if got := emptyVertex.EffectiveLocation(); got != DefaultVertexLocation {
		t.Fatalf("empty Vertex EffectiveLocation = %q, want %q", got, DefaultVertexLocation)
	}
	if !strings.HasPrefix(emptyVertex.LiveEndpoint(), "wss://"+DefaultVertexLocation+"-aiplatform.googleapis.com/") {
		t.Fatalf("empty Vertex LiveEndpoint = %q", emptyVertex.LiveEndpoint())
	}
	emptyAI := ForAPIKey("   ")
	if emptyAI.IsConfigured() {
		t.Fatal("empty AI Studio target must not be configured")
	}
	if got := emptyAI.LiveEndpoint(); got != AIStudioLiveEndpoint {
		t.Fatalf("AI Studio LiveEndpoint = %q", got)
	}
	if got := emptyAI.ModelResource("gemini-2.5-flash"); got != "models/gemini-2.5-flash" {
		t.Fatalf("AI Studio ModelResource = %q", got)
	}
}

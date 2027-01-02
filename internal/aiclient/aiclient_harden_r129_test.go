package aiclient

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/genai"
)

func TestAIClientHardenR129_ExtraBodyDeepCloneIsolationRace(t *testing.T) {
	t.Parallel()

	// Build a deeply nested map exceeding maxExtraBodyCloneDepth to cover the depth cutoff.
	deepLeaf := map[string]any{"leaf": "orig"}
	deepRoot := deepLeaf
	for i := 0; i < maxExtraBodyCloneDepth+2; i++ {
		deepRoot = map[string]any{"next": deepRoot}
	}

	var nilAnyMatrix [][]any
	sharedExtra := map[string]any{
		"deep": deepRoot,
		"mapMapAny": map[string]map[string]any{
			"a": {"k": "orig"},
		},
		"mapMapStr": map[string]map[string]string{
			"a": {"k": "orig"},
		},
		"mapSliceBytes": map[string][]byte{
			"a": []byte("orig"),
		},
		"mapSliceAny": map[string][]any{
			"a":   {"orig", map[string]string{"x": "orig"}},
			"nil": nil,
		},
		"matrixBytes": [][]byte{[]byte("orig")},
		"matrixAny":   [][]any{nil, {map[string]int{"n": 1}}},
		"nilMatrix":   nilAnyMatrix,
		"sliceMapStr": []map[string]string{{"k": "orig"}},
		"sliceMapInt": []map[string]int{{"k": 1}},
		"sliceMapF64": []map[string]float64{{"k": 1.5}},
		"sliceMapBol": []map[string]bool{{"k": true}},
		"sliceStr":    []string{"orig"},
		"sliceBytes":  []byte("orig"),
		"sliceF32":    []float32{1.25},
		"sliceU64":    []uint64{42},
	}

	opts := genai.HTTPOptions{ExtraBody: sharedExtra}
	target := ForVertex("proj-r129", "us-central1")

	const workers = 12
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(id int) {
			defer wg.Done()
			cfg, err := target.ClientConfig(opts)
			if err != nil {
				t.Errorf("worker %d ClientConfig: %v", id, err)
				return
			}
			eb := cfg.HTTPOptions.ExtraBody
			eb["mapMapAny"].(map[string]map[string]any)["a"]["k"] = fmt.Sprintf("m-%d", id)
			eb["mapMapStr"].(map[string]map[string]string)["a"]["k"] = fmt.Sprintf("m-%d", id)
			eb["mapSliceBytes"].(map[string][]byte)["a"][0] = byte('A' + id%26)
			eb["mapSliceAny"].(map[string][]any)["a"][0] = id
			eb["mapSliceAny"].(map[string][]any)["a"][1].(map[string]string)["x"] = fmt.Sprintf("x-%d", id)
			eb["matrixBytes"].([][]byte)[0][0] = byte('a' + id%26)
			eb["matrixAny"].([][]any)[1][0].(map[string]int)["n"] = id + 100
			eb["sliceMapStr"].([]map[string]string)[0]["k"] = fmt.Sprintf("s-%d", id)
			eb["sliceMapInt"].([]map[string]int)[0]["k"] = id + 10
			eb["sliceMapF64"].([]map[string]float64)[0]["k"] = float64(id) + 0.5
			eb["sliceMapBol"].([]map[string]bool)[0]["k"] = false
			eb["sliceStr"].([]string)[0] = fmt.Sprintf("str-%d", id)
			eb["sliceBytes"].([]byte)[0] = byte('Z' - id%26)
			eb["sliceF32"].([]float32)[0] = float32(id + 2)
			eb["sliceU64"].([]uint64)[0] = uint64(id + 99)
		}(i)
	}
	wg.Wait()

	if got := sharedExtra["mapMapAny"].(map[string]map[string]any)["a"]["k"]; got != "orig" {
		t.Fatalf("mapMapAny mutated: %v", got)
	}
	if got := sharedExtra["mapMapStr"].(map[string]map[string]string)["a"]["k"]; got != "orig" {
		t.Fatalf("mapMapStr mutated: %v", got)
	}
	if got := string(sharedExtra["mapSliceBytes"].(map[string][]byte)["a"]); got != "orig" {
		t.Fatalf("mapSliceBytes mutated: %q", got)
	}
	if got := sharedExtra["mapSliceAny"].(map[string][]any)["a"][0]; got != "orig" {
		t.Fatalf("mapSliceAny mutated: %v", got)
	}
	if got := sharedExtra["mapSliceAny"].(map[string][]any)["a"][1].(map[string]string)["x"]; got != "orig" {
		t.Fatalf("mapSliceAny nested map mutated: %q", got)
	}
	if got := string(sharedExtra["matrixBytes"].([][]byte)[0]); got != "orig" {
		t.Fatalf("matrixBytes mutated: %q", got)
	}
	if got := sharedExtra["matrixAny"].([][]any)[1][0].(map[string]int)["n"]; got != 1 {
		t.Fatalf("matrixAny mutated: %d", got)
	}
	if got := sharedExtra["sliceMapStr"].([]map[string]string)[0]["k"]; got != "orig" {
		t.Fatalf("sliceMapStr mutated: %q", got)
	}
	if got := sharedExtra["sliceMapInt"].([]map[string]int)[0]["k"]; got != 1 {
		t.Fatalf("sliceMapInt mutated: %d", got)
	}
	if got := sharedExtra["sliceMapF64"].([]map[string]float64)[0]["k"]; got != 1.5 {
		t.Fatalf("sliceMapF64 mutated: %v", got)
	}
	if got := sharedExtra["sliceMapBol"].([]map[string]bool)[0]["k"]; got != true {
		t.Fatalf("sliceMapBol mutated: %v", got)
	}
	if got := sharedExtra["sliceStr"].([]string)[0]; got != "orig" {
		t.Fatalf("sliceStr mutated: %q", got)
	}
	if got := string(sharedExtra["sliceBytes"].([]byte)); got != "orig" {
		t.Fatalf("sliceBytes mutated: %q", got)
	}
	if got := sharedExtra["sliceF32"].([]float32)[0]; got != 1.25 {
		t.Fatalf("sliceF32 mutated: %v", got)
	}
	if got := sharedExtra["sliceU64"].([]uint64)[0]; got != 42 {
		t.Fatalf("sliceU64 mutated: %d", got)
	}
}

func TestAIClientHardenR129_ResolveServerAndTargetInvariants(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		mode     string
		key      string
		proj     string
		loc      string
		wantErr  error
		wantVtx  bool
		wantAI   bool
		wantLoc  string
		anyError bool
	}{
		{"vertex explicit", " VertexAI ", "", "proj-r129", "  ", nil, true, false, DefaultVertexLocation, false},
		{"vertex missing proj", "vertex", "dummy-key-r129", "  ", "us-east1", nil, false, false, "", true},
		{"aistudio explicit", "api_key", " dummy-key-r129 ", "proj-r129", "", nil, false, true, "", false},
		{"aistudio missing key", "gemini", "  ", "proj-r129", "", nil, false, false, "", true},
		{"auto prefers key", "auto", "dummy-key-r129", "proj-r129", "europe-west1", nil, false, true, "", false},
		{"auto falls back to vertex", "", "  ", "proj-r129", "europe-west1", nil, true, false, "europe-west1", false},
		{"auto none configured", "auto", "", "", "", ErrNoBackendConfigured, false, false, "", true},
		{"unsupported mode", "bedrock", "dummy-key-r129", "proj-r129", "", nil, false, false, "", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ResolveServer(tc.mode, tc.key, tc.proj, tc.loc)
			if tc.anyError {
				if err == nil {
					t.Fatalf("expected error, got target=%+v", got)
				}
				if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if got.IsVertex() != tc.wantVtx || got.IsAIStudio() != tc.wantAI {
				t.Fatalf("target=%+v wantVtx=%v wantAI=%v", got, tc.wantVtx, tc.wantAI)
			}
			if tc.wantVtx && got.EffectiveLocation() != tc.wantLoc {
				t.Fatalf("EffectiveLocation = %q, want %q", got.EffectiveLocation(), tc.wantLoc)
			}
			if !got.IsConfigured() || got.ValidateTarget() != nil {
				t.Fatalf("expected configured valid target, got %+v err=%v", got, got.ValidateTarget())
			}
		})
	}

	// Unpinned and incomplete targets fail closed across helpers.
	unpinned := Target{Backend: genai.BackendUnspecified}
	if unpinned.IsConfigured() || !errors.Is(unpinned.ValidateTarget(), ErrInvalidBackend) {
		t.Fatalf("unpinned target should fail validation with ErrInvalidBackend")
	}
	if unpinned.LiveEndpoint() != "" || unpinned.ModelResource("gemini-2.5-flash") != "" {
		t.Fatalf("unpinned target must return empty endpoint/resource")
	}
	if _, err := unpinned.ClientConfig(); !errors.Is(err, ErrInvalidBackend) {
		t.Fatalf("unpinned ClientConfig err = %v, want ErrInvalidBackend", err)
	}
	emptyAI := ForAPIKey("   ")
	if emptyAI.IsConfigured() || emptyAI.ValidateTarget() == nil {
		t.Fatalf("blank AI Studio key must fail validation")
	}
	if _, err := emptyAI.ClientConfig(); err == nil {
		t.Fatalf("blank AI Studio ClientConfig must fail")
	}
	emptyVtx := ForVertex("   ", "")
	if emptyVtx.IsConfigured() || emptyVtx.ValidateTarget() == nil {
		t.Fatalf("blank Vertex project must fail validation")
	}
	if _, err := emptyVtx.ClientConfig(); err == nil {
		t.Fatalf("blank Vertex ClientConfig must fail")
	}

	// Resolve with unconfigured server returns ErrNoBackendConfigured.
	if _, err := Resolve("   ", unpinned); !errors.Is(err, ErrNoBackendConfigured) {
		t.Fatalf("Resolve(blank, unpinned) err = %v, want ErrNoBackendConfigured", err)
	}

	// Full Vertex resource name passed to AI Studio target must be rejected.
	ai := ForAPIKey("dummy-aistudio-r129")
	if got := ai.ModelResource("projects/proj-r129/locations/us-central1/publishers/google/models/gemini-2.5-flash"); got != "" {
		t.Fatalf("AI Studio accepted Vertex resource name: %q", got)
	}

	// Negative timeout and bad APIVersion rejected by ClientConfig.
	negTimeout := -time.Second
	if _, err := ai.ClientConfig(genai.HTTPOptions{Timeout: &negTimeout}); err == nil {
		t.Fatalf("expected negative timeout error")
	}
	if _, err := ai.NewClient(context.Background(), genai.HTTPOptions{Timeout: &negTimeout}); err == nil {
		t.Fatalf("expected NewClient negative timeout error")
	}
	if _, err := ai.ClientConfig(genai.HTTPOptions{APIVersion: "v1/../../evil"}); err == nil {
		t.Fatalf("expected invalid APIVersion error")
	}
	if _, err := ai.ClientConfig(genai.HTTPOptions{APIVersion: "v1\x00beta"}); err == nil {
		t.Fatalf("expected control char APIVersion error")
	}
	if cfg, err := ai.ClientConfig(genai.HTTPOptions{APIVersion: "   "}); err != nil || cfg.HTTPOptions.APIVersion != "" {
		t.Fatalf("whitespace APIVersion = (%q, %v), want empty nil", cfg.HTTPOptions.APIVersion, err)
	}
}

func TestAIClientHardenR129_VertexModelResourceRescopeAndRejection(t *testing.T) {
	t.Parallel()

	want := "projects/proj-r129/locations/europe-west4/publishers/google/models/gemini-2.5-flash"

	// Valid full resource name from another valid location re-scopes to target location.
	validInputs := []string{
		"gemini-2.5-flash",
		"  models/gemini-2.5-flash  ",
		"publishers/google/models/gemini-2.5-flash",
		"projects/proj-r129/locations/GLOBAL/publishers/google/models/gemini-2.5-flash",
		"projects/proj-r129/locations/us-central1/publishers/google/models/ gemini-2.5-flash ",
	}
	rejectedInputs := []string{
		"",
		"   ",
		".",
		"..",
		"projects/other-proj/locations/us-central1/publishers/google/models/gemini-2.5-flash",
		"projects/proj-r129/locations/-bad/publishers/google/models/gemini-2.5-flash",
		"projects/proj-r129/locations/us/bad/publishers/google/models/gemini-2.5-flash",
		"projects/proj-r129/locations/us-central1/publishers/other/models/gemini-2.5-flash",
		"projects/proj-r129/locations/us-central1/publishers/google/models/models/gemini-2.5-flash",
		"projects/proj-r129/locations/us-central1/publishers/google/models/gemini-2.5/extra",
		"projects/proj-r129/locations/us-central1/publishers/google/models/gemini-2.5\xff",
		"projects/proj-r129/locations/us-central1/publishers/google/models/gemini-2.5\n",
		"models/gemini-2.5?x=1",
		"models/gemini-2.5%2fbad",
	}

	const workers = 10
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for _, in := range validInputs {
				if got := VertexModelResource("proj-r129", "EUROPE-WEST4", in); got != want {
					t.Errorf("VertexModelResource(%q) = %q, want %q", in, got, want)
				}
			}
			for _, bad := range rejectedInputs {
				if got := VertexModelResource("proj-r129", "europe-west4", bad); got != "" {
					t.Errorf("VertexModelResource(%q) = %q, want empty", bad, got)
				}
			}
			if got := VertexModelResource("bad/proj", "us-central1", "gemini-2.5-flash"); got != "" {
				t.Errorf("invalid project accepted: %q", got)
			}
			if got := VertexModelResource("proj-r129", "bad.loc", "gemini-2.5-flash"); got != "" {
				t.Errorf("invalid location accepted: %q", got)
			}
			if got := VertexModelResource("proj-r129", "us-central1\x00", "gemini-2.5-flash"); got != "" {
				t.Errorf("control char in location accepted: %q", got)
			}
			if got := VertexModelResource("proj-r129", strings.Repeat("a", 64), "gemini-2.5-flash"); got != "" {
				t.Errorf("oversized location accepted: %q", got)
			}
		}()
	}
	wg.Wait()
}

package aiclient

import (
	"fmt"
	"sync"
	"testing"

	"google.golang.org/genai"
)

func TestAIClientHardenR71_PercentEncodedPathInjectionAndCanonicalLocation(t *testing.T) {
	t.Parallel()

	studio := ForAPIKey("dummy-key-r71")
	vertex := ForVertex("proj-r71", "GLOBAL")

	badSegments := []string{
		"gemini-2.5-flash%2f..%2fother",
		"gemini-2.5-flash%2Fother",
		"gemini-2.5-flash%3ffoo=bar",
		"gemini-2.5-flash%23frag",
		"models/gemini%2e%2e",
		"projects/proj-r71/locations/us-central1/publishers/google/models/gemini%2fbad",
	}
	for _, seg := range badSegments {
		if got := studio.ModelResource(seg); got != "" {
			t.Errorf("studio.ModelResource(%q) = %q, want empty", seg, got)
		}
		if got := vertex.ModelResource(seg); got != "" {
			t.Errorf("vertex.ModelResource(%q) = %q, want empty", seg, got)
		}
	}
	if got := VertexModelResource("proj%2fother", "us-central1", "gemini-2.5-flash"); got != "" {
		t.Errorf("VertexModelResource(encoded proj) = %q, want empty", got)
	}

	// Uppercase location must canonicalize to lowercase matching VertexLiveEndpoint.
	want := "projects/proj-r71/locations/global/publishers/google/models/gemini-2.5-flash"
	if got := vertex.ModelResource("gemini-2.5-flash"); got != want {
		t.Fatalf("vertex.ModelResource = %q, want %q", got, want)
	}
	if got := VertexModelResource("proj-r71", "  US-Central1 ", "gemini-2.5-flash"); got != "projects/proj-r71/locations/us-central1/publishers/google/models/gemini-2.5-flash" {
		t.Fatalf("VertexModelResource canonical location mismatch: got %q", got)
	}
}

func TestAIClientHardenR71_ExtraBodyAdditionalTypedCollectionsCloneRace(t *testing.T) {
	t.Parallel()

	target := ForAPIKey("dummy-key-r71")
	sharedOpt := genai.HTTPOptions{
		ExtraBody: map[string]any{
			"intMap":   map[string]int{"limit": 10},
			"floatMap": map[string]float64{"temp": 0.5},
			"boolMap":  map[string]bool{"strict": true},
			"raw":      []byte("seed"),
			"flags":    []bool{false, true},
			"i32":      []int32{1, 2},
			"i64":      []int64{3, 4},
			"f32":      []float32{1.25, 2.5},
		},
	}

	const workers = 24
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(id int) {
			defer wg.Done()
			cfg, err := target.ClientConfig(sharedOpt)
			if err != nil {
				t.Errorf("worker %d: ClientConfig error: %v", id, err)
				return
			}
			eb := cfg.HTTPOptions.ExtraBody
			eb["intMap"].(map[string]int)["limit"] = id + 100
			eb["floatMap"].(map[string]float64)["temp"] = float64(id)
			eb["boolMap"].(map[string]bool)["strict"] = false
			eb["raw"].([]byte)[0] = byte('A' + (id % 26))
			eb["flags"].([]bool)[0] = true
			eb["i32"].([]int32)[0] = int32(id + 10)
			eb["i64"].([]int64)[0] = int64(id + 20)
			eb["f32"].([]float32)[0] = float32(id) + 0.75
			eb[fmt.Sprintf("k-%d", id)] = id
		}(i)
	}
	wg.Wait()

	eb := sharedOpt.ExtraBody
	if got := eb["intMap"].(map[string]int)["limit"]; got != 10 {
		t.Fatalf("intMap mutated: got %d, want 10", got)
	}
	if got := eb["floatMap"].(map[string]float64)["temp"]; got != 0.5 {
		t.Fatalf("floatMap mutated: got %v, want 0.5", got)
	}
	if got := eb["boolMap"].(map[string]bool)["strict"]; !got {
		t.Fatalf("boolMap mutated: got %v, want true", got)
	}
	if got := string(eb["raw"].([]byte)); got != "seed" {
		t.Fatalf("raw mutated: got %q, want seed", got)
	}
	if got := eb["flags"].([]bool)[0]; got {
		t.Fatalf("flags[0] mutated: got %v, want false", got)
	}
	if got := eb["i32"].([]int32)[0]; got != 1 {
		t.Fatalf("i32[0] mutated: got %d, want 1", got)
	}
	if got := eb["i64"].([]int64)[0]; got != 3 {
		t.Fatalf("i64[0] mutated: got %d, want 3", got)
	}
	if got := eb["f32"].([]float32)[0]; got != 1.25 {
		t.Fatalf("f32[0] mutated: got %v, want 1.25", got)
	}
}

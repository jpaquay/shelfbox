package aiclient

import (
	"fmt"
	"sync"
	"testing"

	"google.golang.org/genai"
)

func TestAIClientHardenR66_CleanPathSegmentUnicodeControlsAndWhitespace(t *testing.T) {
	t.Parallel()

	studio := ForAPIKey("dummy-key-r66")
	vertex := ForVertex("proj-r66", "us-central1")

	badSegments := []string{
		"model\u0085r66",
		"\u0085model-r66",
		"model\u009b[31m",
		"model\u0080r66",
		"model\u00a0r66",
		"model\u2003r66",
		"model\u3000r66",
		"model with space",
	}
	for _, seg := range badSegments {
		if got := studio.ModelResource(seg); got != "" {
			t.Errorf("studio.ModelResource(%q) = %q, want empty", seg, got)
		}
		if got := vertex.ModelResource(seg); got != "" {
			t.Errorf("vertex.ModelResource(%q) = %q, want empty", seg, got)
		}
		if got := VertexModelResource(seg, "us-central1", "gemini-2.5-flash"); got != "" {
			t.Errorf("VertexModelResource(proj=%q) = %q, want empty", seg, got)
		}
	}

	if got := vertex.ModelResource("gemini-2.5-flash"); got != "projects/proj-r66/locations/us-central1/publishers/google/models/gemini-2.5-flash" {
		t.Fatalf("unexpected valid vertex resource: %q", got)
	}
}

func TestAIClientHardenR66_ExtraBodyTypedCollectionsCloneRace(t *testing.T) {
	t.Parallel()

	target := ForAPIKey("dummy-key-r66")
	sharedOpt := genai.HTTPOptions{
		ExtraBody: map[string]any{
			"labels": map[string]string{"env": "base"},
			"ids":    []string{"id-0", "id-1"},
			"counts": []int{10, 20},
			"scores": []float64{1.5, 2.5},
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
			labels := cfg.HTTPOptions.ExtraBody["labels"].(map[string]string)
			labels["env"] = fmt.Sprintf("worker-%d", id)
			ids := cfg.HTTPOptions.ExtraBody["ids"].([]string)
			ids[0] = fmt.Sprintf("w-%d", id)
			counts := cfg.HTTPOptions.ExtraBody["counts"].([]int)
			counts[0] = id + 100
			scores := cfg.HTTPOptions.ExtraBody["scores"].([]float64)
			scores[0] = float64(id) + 0.25
		}(i)
	}
	wg.Wait()

	if got := sharedOpt.ExtraBody["labels"].(map[string]string)["env"]; got != "base" {
		t.Fatalf("sharedOpt labels mutated: got %q, want base", got)
	}
	if got := sharedOpt.ExtraBody["ids"].([]string)[0]; got != "id-0" {
		t.Fatalf("sharedOpt ids[0] mutated: got %q, want id-0", got)
	}
	if got := sharedOpt.ExtraBody["counts"].([]int)[0]; got != 10 {
		t.Fatalf("sharedOpt counts[0] mutated: got %d, want 10", got)
	}
	if got := sharedOpt.ExtraBody["scores"].([]float64)[0]; got != 1.5 {
		t.Fatalf("sharedOpt scores[0] mutated: got %v, want 1.5", got)
	}
}

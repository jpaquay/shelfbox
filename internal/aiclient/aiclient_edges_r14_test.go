package aiclient

import (
	"strings"
	"sync"
	"testing"

	"google.golang.org/genai"
)

func TestAIClientEdgesR14_ValidationAndResolution(t *testing.T) {
	// Test edge cases of ResolveServer, Resolve, and Target configuration without hardcoded key prefixes.
	key39 := strings.Repeat("x", 39)
	key40 := strings.Repeat("y", 40)

	targetAI := ForAPIKey(key39)
	if !targetAI.IsAIStudio() || targetAI.IsVertex() || !targetAI.IsConfigured() {
		t.Fatalf("unexpected AI Studio target state")
	}

	if targetAI.EffectiveLocation() != DefaultVertexLocation {
		t.Errorf("unexpected default location: %s", targetAI.EffectiveLocation())
	}

	targetVertex := ForVertex("  test-project  ", "   ")
	if !targetVertex.IsVertex() || targetVertex.Project != "test-project" || targetVertex.Location != DefaultVertexLocation {
		t.Errorf("unexpected Vertex target state: %+v", targetVertex)
	}

	// Test Resolve with user API key override
	resolved, err := Resolve(key40, targetVertex)
	if err != nil {
		t.Fatalf("Resolve error: %v", err)
	}
	if !resolved.IsAIStudio() || resolved.APIKey != key40 {
		t.Errorf("expected user API key override to take precedence")
	}

	// Test invalid backend mode
	_, err = ResolveServer("unknown_mode_xyz", key39, "proj", "")
	if err == nil {
		t.Errorf("expected error for unknown backend mode")
	}

	// Test ClientConfig with empty key
	emptyTarget := Target{Backend: genai.BackendGeminiAPI, APIKey: ""}
	if _, err := emptyTarget.ClientConfig(); err == nil {
		t.Errorf("expected error for empty API key in ClientConfig")
	}

	// Test unsupported backend in ClientConfig
	unknownTarget := Target{Backend: genai.Backend(999)}
	if _, err := unknownTarget.ClientConfig(); err == nil {
		t.Errorf("expected error for unsupported backend")
	}
}

func TestAIClientEdgesR14_ConcurrentRaceStress(t *testing.T) {
	// Stress test target resolution and client config creation under -race
	const workers = 8
	const iters = 50
	var wg sync.WaitGroup

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			k := strings.Repeat(string(rune('a'+workerID%26)), 40)
			for i := 0; i < iters; i++ {
				targ := ForAPIKey(k)
				_ = targ.IsAIStudio()
				_ = targ.IsVertex()
				_ = targ.IsConfigured()
				_ = targ.EffectiveLocation()
				_, _ = targ.ClientConfig()

				vert := ForVertex("proj-", "us-central1")
				_, _ = Resolve(k, vert)
				_, _ = ResolveServer("auto", k, "", "")
				_, _ = ResolveServer("vertex", "", "proj", "us-east1")
			}
		}(w)
	}
	wg.Wait()
}

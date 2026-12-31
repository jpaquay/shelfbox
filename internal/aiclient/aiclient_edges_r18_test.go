package aiclient

import (
	"strings"
	"sync"
	"testing"

	"google.golang.org/genai"
)

func TestAIClientEdgesR18_AdditionalEdgeCases(t *testing.T) {
	keyStr := strings.Repeat("a", 40)

	_, err := ResolveServer("invalid_mode_test", keyStr, "proj", "us-central1")
	if err == nil {
		t.Fatal("expected error for invalid backend mode")
	}

	_, err = ResolveServer("vertex", "", "", "")
	if err == nil {
		t.Fatal("expected error for vertex without project")
	}

	_, err = ResolveServer("aistudio", "", "", "")
	if err == nil {
		t.Fatal("expected error for aistudio without key")
	}

	_, err = ResolveServer("auto", "", "", "")
	if err == nil || err != ErrNoBackendConfigured {
		t.Fatalf("expected ErrNoBackendConfigured, got %v", err)
	}

	serverTarg := ForAPIKey(keyStr)
	res, err := Resolve("", serverTarg)
	if err != nil {
		t.Fatalf("Resolve error: %v", err)
	}
	if res.APIKey != keyStr {
		t.Errorf("expected server API key to be preserved")
	}

	vertexTarg := ForVertex("my-proj", "us-central1")
	cfg, err := vertexTarg.ClientConfig()
	if err != nil {
		t.Fatalf("Vertex ClientConfig error: %v", err)
	}
	if cfg.Backend != genai.BackendVertexAI {
		t.Errorf("expected BackendVertexAI")
	}
}

func TestAIClientEdgesR18_RaceConcurrency(t *testing.T) {
	const workers = 10
	const iterations = 100
	var wg sync.WaitGroup

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			k := strings.Repeat(string(rune('b'+id%24)), 40)
			for i := 0; i < iterations; i++ {
				targ := ForAPIKey(k)
				_ = targ.IsAIStudio()
				_ = targ.IsVertex()
				_ = targ.IsConfigured()
				_ = targ.EffectiveLocation()

				vert := ForVertex("proj-"+k[:5], "us-central1")
				_, _ = Resolve(k, vert)
				_, _ = ResolveServer("vertex", "", "proj-"+k[:5], "us-central1")
				_, _ = ResolveServer("gemini", k, "", "")
				_, _ = targ.ClientConfig()
			}
		}(w)
	}
	wg.Wait()
}

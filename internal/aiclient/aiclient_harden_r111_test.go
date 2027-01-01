package aiclient

import (
	"fmt"
	"sync"
	"testing"

	"google.golang.org/genai"
)

func TestAIClientHardenR111_ConcurrentResolveAndModelResolutionRace(t *testing.T) {
	t.Parallel()

	const workers = 16
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(id int) {
			defer wg.Done()
			mode := "aistudio"
			if id%3 == 1 {
				mode = "vertex"
			} else if id%3 == 2 {
				mode = "auto"
			}

			key := fmt.Sprintf("dummy-key-r111-%d", id)
			proj := fmt.Sprintf("dummy-project-r111-%d", id)
			loc := "us-central1"

			target, err := ResolveServer(mode, key, proj, loc)
			if err != nil && mode != "auto" {
				t.Errorf("worker %d ResolveServer mode=%s: %v", id, mode, err)
				return
			}
			if err == nil {
				if err := target.ValidateTarget(); err != nil && target.Backend != genai.BackendUnspecified {
					t.Errorf("worker %d ValidateTarget: %v", id, err)
					return
				}
				modelRes := target.ModelResource("gemini-2.5-flash")
				if target.Backend == genai.BackendVertexAI && modelRes == "" {
					t.Errorf("worker %d expected non-empty model resource for vertex", id)
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestAIClientHardenR111_LiveEndpointAndRetryValidation(t *testing.T) {
	t.Parallel()

	if AIStudioLiveEndpoint == "" {
		t.Fatal("AIStudioLiveEndpoint is empty")
	}

	target := ForAPIKey("dummy-key-live-r111")
	cfg, err := target.ClientConfig(genai.HTTPOptions{
		BaseURL:    "https://generativelanguage.googleapis.com/v1beta",
		APIVersion: "v1beta",
	})
	if err != nil {
		t.Fatalf("ClientConfig: %v", err)
	}
	if cfg.Backend != genai.BackendGeminiAPI {
		t.Fatalf("Backend = %v, want BackendGeminiAPI", cfg.Backend)
	}
	if cfg.APIKey != "dummy-key-live-r111" {
		t.Fatalf("APIKey = %q, want dummy-key-live-r111", cfg.APIKey)
	}
}

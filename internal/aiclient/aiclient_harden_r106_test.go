package aiclient

import (
	"fmt"
	"sync"
	"testing"

	"google.golang.org/genai"
)

func TestAIClientHardenR106_ConcurrentTargetResolutionAndVertexModelValidation(t *testing.T) {
	t.Parallel()

	const workers = 16
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(id int) {
			defer wg.Done()
			mode := "aistudio"
			if id%2 == 1 {
				mode = "vertex"
			}
			key := fmt.Sprintf("dummy-api-key-r106-%d", id)
			proj := fmt.Sprintf("dummy-project-r106-%d", id)
			target, err := ResolveServer(mode, key, proj, "us-central1")
			if err != nil {
				t.Errorf("worker %d ResolveServer: %v", id, err)
				return
			}
			if err := target.ValidateTarget(); err != nil {
				t.Errorf("worker %d ValidateTarget: %v", id, err)
				return
			}
			if mode == "vertex" && target.Project != proj {
				t.Errorf("worker %d Vertex project = %q, want %q", id, target.Project, proj)
			}
			if mode == "aistudio" && target.APIKey != key {
				t.Errorf("worker %d AIStudio APIKey = %q, want %q", id, target.APIKey, key)
			}

			cfg, err := target.ClientConfig(genai.HTTPOptions{
				BaseURL:    fmt.Sprintf("https://api-%d.example.test/v1", id),
				APIVersion: "v1beta",
			})
			if err != nil {
				t.Errorf("worker %d ClientConfig: %v", id, err)
				return
			}
			if cfg.HTTPOptions.APIVersion != "v1beta" {
				t.Errorf("worker %d APIVersion = %q, want v1beta", id, cfg.HTTPOptions.APIVersion)
			}
		}(i)
	}
	wg.Wait()
}

func TestAIClientHardenR106_VertexModelResourceEdgeCases(t *testing.T) {
	t.Parallel()

	target := ForVertex("proj-r106", "europe-west1")
	validRes := target.ModelResource("gemini-2.5-flash")
	wantRes := "projects/proj-r106/locations/europe-west1/publishers/google/models/gemini-2.5-flash"
	if validRes != wantRes {
		t.Fatalf("ModelResource = %q, want %q", validRes, wantRes)
	}

	emptyRes := target.ModelResource("")
	if emptyRes != "" {
		t.Fatalf("ModelResource(empty) = %q, want empty", emptyRes)
	}
}

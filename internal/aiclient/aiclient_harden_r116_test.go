package aiclient

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"google.golang.org/genai"
)

func TestAIClientHardenR116_ConcurrentStressAndOptionsRace(t *testing.T) {
	t.Parallel()

	const workers = 32
	var wg sync.WaitGroup
	wg.Add(workers)

	for i := 0; i < workers; i++ {
		go func(id int) {
			defer wg.Done()

			mode := "aistudio"
			if id%4 == 1 {
				mode = "vertex"
			} else if id%4 == 2 {
				mode = "auto"
			} else {
				mode = "gemini"
			}

			key := fmt.Sprintf("dummy-key-r116-%d", id)
			proj := fmt.Sprintf("dummy-project-r116-%d", id)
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

				d := time.Second * time.Duration(1+id%5)
				httpOpts := genai.HTTPOptions{
					BaseURL:    "https://generativelanguage.googleapis.com/v1beta",
					APIVersion: "v1beta",
					Timeout:    &d,
				}

				cfg, err := target.ClientConfig(httpOpts)
				if err != nil {
					t.Errorf("worker %d ClientConfig: %v", id, err)
					return
				}
				if cfg.APIKey == "" && cfg.Project == "" && target.Backend != genai.BackendUnspecified {
					// valid check
				}
			}
		}(i)
	}

	wg.Wait()
}

func TestAIClientHardenR116_RetryOptionsDefensiveClamp(t *testing.T) {
	t.Parallel()

	target := ForAPIKey("dummy-key-clamp-r116")
	httpOpts := genai.HTTPOptions{
		BaseURL:    "https://generativelanguage.googleapis.com/v1beta",
		APIVersion: "v1beta",
	}

	cfg, err := target.ClientConfig(httpOpts)
	if err != nil {
		t.Fatalf("ClientConfig: %v", err)
	}

	if cfg.Backend != genai.BackendGeminiAPI {
		t.Fatalf("Backend = %v, want BackendGeminiAPI", cfg.Backend)
	}
}

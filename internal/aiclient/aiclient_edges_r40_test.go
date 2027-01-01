package aiclient

import (
	"sync"
	"testing"

	"google.golang.org/genai"
)

func TestAIClientEdgesR40_ConcurrentTargetResolutionAndRetryClamping(t *testing.T) {
	t.Parallel()

	targets := []Target{
		ForAPIKey("dummy-key-r40-a"),
		ForVertex("proj-r40-b", "us-central1"),
		ForAPIKey("dummy-key-r40-c"),
	}

	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			target := targets[n%len(targets)]

			initVal := float64(n - 5)
			maxVal := float64(n + 10)
			cfg, err := target.ClientConfig(genai.HTTPOptions{
				RetryOptions: &genai.HTTPRetryOptions{
					InitialDelay: &initVal,
					MaxDelay:     &maxVal,
				},
			})
			if err != nil {
				t.Errorf("ClientConfig error: %v", err)
				return
			}
			if cfg.HTTPOptions.RetryOptions == nil {
				t.Error("expected non-nil retry options")
			}

			_ = target.ModelResource("gemini-2.5-flash-lite")
			_ = target.ModelResource("")
			_ = target.ModelResource("../unsafe")
		}(i)
	}
	wg.Wait()
}

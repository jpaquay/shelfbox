package aiclient

import (
	"strings"
	"sync"
	"testing"
)

func TestAIClientEdgesR22_ConcurrencyAndResolution(t *testing.T) {
	const workers = 10
	const iterations = 80
	var wg sync.WaitGroup

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			token := strings.Repeat("k", 35)
			for i := 0; i < iterations; i++ {
				targ := ForAPIKey(token)
				_ = targ.IsAIStudio()
				_ = targ.IsVertex()
				_ = targ.IsConfigured()
				_ = targ.EffectiveLocation()

				_, _ = Resolve(token, targ)
				_, _ = ResolveServer("auto", token, "project-r22", "us-central1")
				_, _ = ResolveServer("gemini", token, "", "")
				_, _ = targ.ClientConfig()
			}
		}(w)
	}
	wg.Wait()
}

func TestAIClientEdgesR22_InvalidConfigs(t *testing.T) {
	_, err := ResolveServer("unsupported_backend_r22", strings.Repeat("x", 30), "proj", "us-central1")
	if err == nil {
		t.Fatal("expected error for unsupported backend mode")
	}

	_, err = ResolveServer("vertex", "", "", "")
	if err == nil {
		t.Fatal("expected error for vertex without project ID")
	}
}

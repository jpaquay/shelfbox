package aiclient

import (
	"strings"
	"sync"
	"testing"
)

func TestAIClientEdgesR9KeyFormatAndRepeat(t *testing.T) {
	// Use strings.Repeat for testing key length/format per instructions
	sampleKey := strings.Repeat("a", 39)
	target := ForAPIKey(sampleKey)
	if !target.IsAIStudio() || target.APIKey != sampleKey {
		t.Fatalf("unexpected target state for repeated key")
	}

	cfg, err := target.ClientConfig()
	if err != nil {
		t.Fatalf("ClientConfig error: %v", err)
	}
	if cfg.APIKey != sampleKey {
		t.Fatalf("expected APIKey to match repeated string")
	}
}

func TestAIClientEdgesR9ConcurrentRace(t *testing.T) {
	const workers = 6
	const iters = 20
	var wg sync.WaitGroup
	sampleKey := strings.Repeat("b", 40)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				targ := ForAPIKey(sampleKey)
				_ = targ.IsAIStudio()
				_ = targ.IsVertex()
				_ = targ.IsConfigured()
				_, _ = targ.ClientConfig()
				_, _ = ResolveServer("auto", sampleKey, "", "")
				_, _ = Resolve(sampleKey, targ)
			}
		}()
	}
	wg.Wait()
}

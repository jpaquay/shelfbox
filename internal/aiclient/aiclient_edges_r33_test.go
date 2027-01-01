package aiclient

import (
	"context"
	"sync"
	"testing"

	"google.golang.org/genai"
)

func TestAIClientEdgesR33_ExtraEdgeCasesAndRace(t *testing.T) {
	t.Parallel()

	// Test VertexLiveEndpoint with edge locations
	if ep := VertexLiveEndpoint("global"); ep == "" {
		t.Fatalf("expected non-empty endpoint for global")
	}
	if ep := VertexLiveEndpoint("INVALID_LOC_WITH_CAPS_OR_SPECIAL!"); ep != "" {
		t.Fatalf("expected empty endpoint for invalid location, got %q", ep)
	}

	// Test invalid backend ClientConfig
	invalidTarget := Target{Backend: genai.Backend(999), APIKey: "dummy-key-placeholder-12345"}
	if _, err := invalidTarget.ClientConfig(); err == nil {
		t.Fatalf("expected error for invalid backend")
	}

	// Test concurrent access under race detector
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			_, _ = ResolveServer("auto", "dummy-key-placeholder-12345", "", "")
			_, _ = ResolveServer("vertex", "", "my-proj", "us-central1")
			_ = invalidTarget.ModelResource("gemini-2.5-flash")
			_ = ForVertex("my-proj", "").EffectiveLocation()
		}(i)
	}
	wg.Wait()

	// Test NewClient with pre-canceled context
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	target := ForAPIKey("dummy-key-placeholder-12345")
	if _, err := target.NewClient(ctx); err == nil {
		t.Fatalf("expected error with canceled context")
	}
}

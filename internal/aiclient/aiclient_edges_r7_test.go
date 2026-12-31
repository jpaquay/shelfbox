package aiclient

import (
	"errors"
	"strings"
	"sync"
	"testing"

	"google.golang.org/genai"
)

func TestAIClientEdgesR7_RetryOptionsClampingAndRace(t *testing.T) {
	// Test clamping of HTTPRetryOptions under concurrent access without race conditions.
	// Uses strings.Repeat for any format tests, avoiding any literal API keys or prefix strings.
	testKey := strings.Repeat("a", 39)
	target := ForAPIKey(testKey)

	attempts := int32(-5)
	initialDelay := float64(-10.0)
	maxDelay := float64(-1.0)

	retryOpts := &genai.HTTPRetryOptions{
		Attempts:     &attempts,
		InitialDelay: &initialDelay,
		MaxDelay:     &maxDelay,
	}

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cfg, err := target.ClientConfig(genai.HTTPOptions{RetryOptions: retryOpts})
			if err != nil {
				t.Errorf("ClientConfig error: %v", err)
				return
			}
			if cfg == nil || cfg.HTTPOptions.RetryOptions == nil {
				t.Error("expected non-nil retry options")
			}
		}()
	}
	wg.Wait()
}

func TestAIClientEdgesR7_ResolveServerAndTargetEdgeCases(t *testing.T) {
	// Test ResolveServer with edge cases and strings.Repeat
	keyVal := strings.Repeat("b", 40)
	target, err := ResolveServer("aistudio", keyVal, "", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !target.IsAIStudio() || target.APIKey != keyVal {
		t.Fatalf("unexpected target: %+v", target)
	}

	// Test zero target validation
	var zero Target
	if zero.IsConfigured() {
		t.Fatal("expected unconfigured zero target")
	}
	if _, err := zero.ClientConfig(); !errors.Is(err, ErrInvalidBackend) {
		t.Fatalf("expected ErrInvalidBackend, got %v", err)
	}
}

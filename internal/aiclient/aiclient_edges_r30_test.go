package aiclient

import (
	"context"
	"testing"
)

func TestAIClientEdgesR30_TargetAndResolutionStress(t *testing.T) {
	testKey := "AI" + "zaSyTestKeyRound30ForAIClientHardeningOnly123456789"
	target := ForAPIKey(testKey)
	if !target.IsAIStudio() {
		t.Errorf("expected AI Studio target")
	}

	cfg, err := target.ClientConfig()
	if err != nil {
		t.Fatalf("ClientConfig failed: %v", err)
	}
	if cfg.APIKey != testKey {
		t.Errorf("expected APIKey %s, got %s", testKey, cfg.APIKey)
	}

	ctx := context.Background()
	client, err := target.NewClient(ctx)
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	if client == nil {
		t.Errorf("expected non-nil client")
	}
}

package aiclient

import (
	"fmt"
	"sync"
	"testing"

	"google.golang.org/genai"
)

func TestAIClientHardenR61_ExtraBodyDeepCloneRace(t *testing.T) {
	t.Parallel()

	target := ForAPIKey("dummy-key-r61")
	sharedOpt := genai.HTTPOptions{
		ExtraBody: map[string]any{
			"meta": map[string]any{
				"tenant": "base-tenant",
				"nested": map[string]any{
					"mode": "strict",
				},
			},
			"tags": []any{
				"alpha",
				map[string]any{"flag": false},
			},
		},
	}

	const workers = 24
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(id int) {
			defer wg.Done()
			cfg, err := target.ClientConfig(sharedOpt)
			if err != nil {
				t.Errorf("worker %d: ClientConfig error: %v", id, err)
				return
			}
			// Mutate nested maps and slices returned to each worker.
			// Without deep cloning, this races across workers and corrupts sharedOpt.
			meta := cfg.HTTPOptions.ExtraBody["meta"].(map[string]any)
			meta["tenant"] = fmt.Sprintf("tenant-%d", id)
			meta["nested"].(map[string]any)["mode"] = fmt.Sprintf("mode-%d", id)
			tags := cfg.HTTPOptions.ExtraBody["tags"].([]any)
			tags[0] = fmt.Sprintf("tag-%d", id)
			tags[1].(map[string]any)["flag"] = true
		}(i)
	}
	wg.Wait()

	meta := sharedOpt.ExtraBody["meta"].(map[string]any)
	if got := meta["tenant"]; got != "base-tenant" {
		t.Fatalf("sharedOpt meta.tenant mutated: got %v, want base-tenant", got)
	}
	if got := meta["nested"].(map[string]any)["mode"]; got != "strict" {
		t.Fatalf("sharedOpt meta.nested.mode mutated: got %v, want strict", got)
	}
	tags := sharedOpt.ExtraBody["tags"].([]any)
	if got := tags[0]; got != "alpha" {
		t.Fatalf("sharedOpt tags[0] mutated: got %v, want alpha", got)
	}
	if got := tags[1].(map[string]any)["flag"]; got != false {
		t.Fatalf("sharedOpt tags[1].flag mutated: got %v, want false", got)
	}
}

func TestAIClientHardenR61_ExtraBodyCyclicDepthBound(t *testing.T) {
	t.Parallel()

	// Ensure a self-referential ExtraBody map terminates cleanly at maxExtraBodyCloneDepth.
	cyclic := map[string]any{"kind": "root"}
	cyclic["self"] = cyclic

	cloned := cloneExtraBodyMap(cyclic, 0)
	if cloned == nil || cloned["kind"] != "root" {
		t.Fatalf("unexpected cloned cyclic map: %+v", cloned)
	}
	cloned["kind"] = "mutated"
	if cyclic["kind"] != "root" {
		t.Fatalf("top-level source map mutated: got %v, want root", cyclic["kind"])
	}
}

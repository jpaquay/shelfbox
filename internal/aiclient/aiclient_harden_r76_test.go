package aiclient

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"google.golang.org/genai"
)

func TestAIClientHardenR76_NegativeTimeoutRejectedAndZeroPreserved(t *testing.T) {
	t.Parallel()

	target := ForAPIKey("dummy-key-r76")

	neg := -5 * time.Second
	if _, err := target.ClientConfig(genai.HTTPOptions{Timeout: &neg}); err == nil {
		t.Fatal("expected error for negative HTTPOptions.Timeout, got nil")
	}

	negNano := -1 * time.Nanosecond
	if _, err := target.ClientConfig(genai.HTTPOptions{Timeout: &negNano}); err == nil {
		t.Fatal("expected error for -1ns HTTPOptions.Timeout, got nil")
	}

	zero := time.Duration(0)
	cfgZero, err := target.ClientConfig(genai.HTTPOptions{Timeout: &zero})
	if err != nil {
		t.Fatalf("unexpected error for zero timeout: %v", err)
	}
	if cfgZero.HTTPOptions.Timeout == nil || *cfgZero.HTTPOptions.Timeout != 0 {
		t.Fatalf("expected cloned zero timeout, got %v", cfgZero.HTTPOptions.Timeout)
	}
	if cfgZero.HTTPOptions.Timeout == &zero {
		t.Fatal("expected defensive pointer copy for timeout")
	}
}

func TestAIClientHardenR76_ModelResourceRejectsUnpinnedAndInvalidBackend(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		target Target
	}{
		{name: "zero_value_target", target: Target{}},
		{name: "unknown_backend", target: Target{Backend: genai.Backend(999), APIKey: "dummy-key-r76"}},
	}
	for _, tc := range cases {
		if got := tc.target.ModelResource("gemini-2.5-flash"); got != "" {
			t.Errorf("%s: ModelResource = %q, want empty", tc.name, got)
		}
	}

	studio := ForAPIKey("dummy-key-r76")
	if got := studio.ModelResource("gemini-2.5-flash"); got != "models/gemini-2.5-flash" {
		t.Fatalf("studio ModelResource = %q, want models/gemini-2.5-flash", got)
	}
}

func TestAIClientHardenR76_ExtraBodyNestedMapSliceCollectionsCloneRace(t *testing.T) {
	t.Parallel()

	target := ForAPIKey("dummy-key-r76")
	sharedOpt := genai.HTTPOptions{
		ExtraBody: map[string]any{
			"safetySettings": []map[string]any{
				{"category": "base-cat", "nested": map[string]string{"mode": "strict"}},
			},
			"pairs": []map[string]string{
				{"key": "base-val"},
			},
			"headers": map[string][]string{
				"x-tag": {"seed-a", "seed-b"},
			},
			"items": map[string][]any{
				"list": {"seed", map[string]any{"flag": false}},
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
			eb := cfg.HTTPOptions.ExtraBody

			ss := eb["safetySettings"].([]map[string]any)
			ss[0]["category"] = fmt.Sprintf("cat-%d", id)
			ss[0]["nested"].(map[string]string)["mode"] = fmt.Sprintf("mode-%d", id)

			pairs := eb["pairs"].([]map[string]string)
			pairs[0]["key"] = fmt.Sprintf("val-%d", id)

			headers := eb["headers"].(map[string][]string)
			headers["x-tag"][0] = fmt.Sprintf("tag-%d", id)

			items := eb["items"].(map[string][]any)
			items["list"][0] = fmt.Sprintf("item-%d", id)
			items["list"][1].(map[string]any)["flag"] = true
		}(i)
	}
	wg.Wait()

	eb := sharedOpt.ExtraBody
	ss := eb["safetySettings"].([]map[string]any)
	if got := ss[0]["category"]; got != "base-cat" {
		t.Fatalf("safetySettings[0].category mutated: got %v, want base-cat", got)
	}
	if got := ss[0]["nested"].(map[string]string)["mode"]; got != "strict" {
		t.Fatalf("safetySettings[0].nested.mode mutated: got %v, want strict", got)
	}
	if got := eb["pairs"].([]map[string]string)[0]["key"]; got != "base-val" {
		t.Fatalf("pairs[0].key mutated: got %v, want base-val", got)
	}
	if got := eb["headers"].(map[string][]string)["x-tag"][0]; got != "seed-a" {
		t.Fatalf("headers[x-tag][0] mutated: got %v, want seed-a", got)
	}
	list := eb["items"].(map[string][]any)["list"]
	if got := list[0]; got != "seed" {
		t.Fatalf("items.list[0] mutated: got %v, want seed", got)
	}
	if got := list[1].(map[string]any)["flag"]; got != false {
		t.Fatalf("items.list[1].flag mutated: got %v, want false", got)
	}
}

package aiclient

import (
	"fmt"
	"sync"
	"testing"

	"google.golang.org/genai"
)

func TestAIClientHardenR86_ClientConfigRejectsUnsafeBaseURLAndAPIVersion(t *testing.T) {
	t.Parallel()

	target := ForAPIKey("dummy-key-r86")

	badBaseURLs := []string{
		"https://:8080",
		"https://api.example.test?key=override",
		"https://api.example.test#fragment",
		`https://api.example.test\@evil.test`,
		"https://api.example.test /path",
	}
	for _, bad := range badBaseURLs {
		if _, err := target.ClientConfig(genai.HTTPOptions{BaseURL: bad}); err == nil {
			t.Errorf("ClientConfig(BaseURL=%q) = nil error, want error", bad)
		}
	}

	badAPIVersions := []string{
		"..",
		".",
		"../v1",
		"v1/beta",
		`v1\beta`,
		"v1?x=1",
		"v1#frag",
		"v1%2fbeta",
		"v1 beta",
	}
	for _, bad := range badAPIVersions {
		if _, err := target.ClientConfig(genai.HTTPOptions{APIVersion: bad}); err == nil {
			t.Errorf("ClientConfig(APIVersion=%q) = nil error, want error", bad)
		}
	}

	cfgWS, err := target.ClientConfig(genai.HTTPOptions{APIVersion: "   "})
	if err != nil {
		t.Fatalf("ClientConfig whitespace APIVersion: %v", err)
	}
	if cfgWS.HTTPOptions.APIVersion != "" {
		t.Fatalf("whitespace APIVersion = %q, want empty", cfgWS.HTTPOptions.APIVersion)
	}

	cfgOK, err := target.ClientConfig(genai.HTTPOptions{BaseURL: "https://api.example.test/v1", APIVersion: "  v1beta  "})
	if err != nil {
		t.Fatalf("ClientConfig valid options: %v", err)
	}
	if cfgOK.HTTPOptions.APIVersion != "v1beta" {
		t.Fatalf("trimmed APIVersion = %q, want v1beta", cfgOK.HTTPOptions.APIVersion)
	}
}

func TestAIClientHardenR86_ExtraBodyAdditionalNestedCollectionsCloneRace(t *testing.T) {
	t.Parallel()

	target := ForAPIKey("dummy-key-r86")
	sharedOpt := genai.HTTPOptions{
		ExtraBody: map[string]any{
			"i32":   map[string]int32{"a": 1},
			"i64":   map[string]int64{"a": 2},
			"u":     map[string]uint{"a": 3},
			"f32":   map[string]float32{"a": 1.5},
			"mmAny": map[string]map[string]any{"outer": {"inner": "seed"}},
			"mmStr": map[string]map[string]string{"outer": {"inner": "seed"}},
			"mInts": map[string][]int{"k": {10, 20}},
			"mF64":  map[string][]float64{"k": {1.25}},
			"mByte": map[string][]byte{"k": []byte("seed")},
			"s2Str": [][]string{{"a", "b"}},
			"s2Any": [][]any{{"seed", map[string]any{"flag": false}}},
			"smInt": []map[string]int{{"n": 7}},
			"smF64": []map[string]float64{{"x": 2.5}},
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
				t.Errorf("worker %d ClientConfig error: %v", id, err)
				return
			}
			eb := cfg.HTTPOptions.ExtraBody

			eb["i32"].(map[string]int32)["a"] = int32(id + 100)
			eb["i64"].(map[string]int64)["a"] = int64(id + 100)
			eb["u"].(map[string]uint)["a"] = uint(id + 100)
			eb["f32"].(map[string]float32)["a"] = float32(id + 100)
			eb["mmAny"].(map[string]map[string]any)["outer"]["inner"] = fmt.Sprintf("w-%d", id)
			eb["mmStr"].(map[string]map[string]string)["outer"]["inner"] = fmt.Sprintf("w-%d", id)
			eb["mInts"].(map[string][]int)["k"][0] = id + 100
			eb["mF64"].(map[string][]float64)["k"][0] = float64(id + 100)
			eb["mByte"].(map[string][]byte)["k"][0] = 'X'
			eb["s2Str"].([][]string)[0][0] = fmt.Sprintf("w-%d", id)
			eb["s2Any"].([][]any)[0][0] = fmt.Sprintf("w-%d", id)
			eb["s2Any"].([][]any)[0][1].(map[string]any)["flag"] = true
			eb["smInt"].([]map[string]int)[0]["n"] = id + 100
			eb["smF64"].([]map[string]float64)[0]["x"] = float64(id + 100)
		}(i)
	}
	wg.Wait()

	eb := sharedOpt.ExtraBody
	if got := eb["i32"].(map[string]int32)["a"]; got != 1 {
		t.Fatalf("i32 mutated: %v", got)
	}
	if got := eb["i64"].(map[string]int64)["a"]; got != 2 {
		t.Fatalf("i64 mutated: %v", got)
	}
	if got := eb["u"].(map[string]uint)["a"]; got != 3 {
		t.Fatalf("u mutated: %v", got)
	}
	if got := eb["f32"].(map[string]float32)["a"]; got != 1.5 {
		t.Fatalf("f32 mutated: %v", got)
	}
	if got := eb["mmAny"].(map[string]map[string]any)["outer"]["inner"]; got != "seed" {
		t.Fatalf("mmAny mutated: %v", got)
	}
	if got := eb["mmStr"].(map[string]map[string]string)["outer"]["inner"]; got != "seed" {
		t.Fatalf("mmStr mutated: %v", got)
	}
	if got := eb["mInts"].(map[string][]int)["k"][0]; got != 10 {
		t.Fatalf("mInts mutated: %v", got)
	}
	if got := eb["mF64"].(map[string][]float64)["k"][0]; got != 1.25 {
		t.Fatalf("mF64 mutated: %v", got)
	}
	if got := string(eb["mByte"].(map[string][]byte)["k"]); got != "seed" {
		t.Fatalf("mByte mutated: %q", got)
	}
	if got := eb["s2Str"].([][]string)[0][0]; got != "a" {
		t.Fatalf("s2Str mutated: %q", got)
	}
	if got := eb["s2Any"].([][]any)[0][0]; got != "seed" {
		t.Fatalf("s2Any[0][0] mutated: %v", got)
	}
	if got := eb["s2Any"].([][]any)[0][1].(map[string]any)["flag"]; got != false {
		t.Fatalf("s2Any[0][1].flag mutated: %v", got)
	}
	if got := eb["smInt"].([]map[string]int)[0]["n"]; got != 7 {
		t.Fatalf("smInt mutated: %v", got)
	}
	if got := eb["smF64"].([]map[string]float64)[0]["x"]; got != 2.5 {
		t.Fatalf("smF64 mutated: %v", got)
	}
}

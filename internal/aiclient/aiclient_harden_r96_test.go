package aiclient

import (
	"fmt"
	"sync"
	"testing"

	"google.golang.org/genai"
)

func TestAIClientHardenR96_BaseURLRejectsTrailingColonEmptyPort(t *testing.T) {
	t.Parallel()

	target := ForAPIKey("dummy-key-r96")

	badBaseURLs := []string{
		"https://api.example.test:",
		"https://api.example.test:/v1",
		"http://localhost:",
		"http://localhost:/v1",
		"https://[::1]:",
		"https://[::1]:/v1",
	}
	for _, bad := range badBaseURLs {
		if _, err := target.ClientConfig(genai.HTTPOptions{BaseURL: bad}); err == nil {
			t.Errorf("ClientConfig(BaseURL=%q) = nil error, want error", bad)
		}
	}

	validBaseURLs := []string{
		"https://api.example.test",
		"https://api.example.test:443/v1",
		"https://[::1]/v1",
		"https://[::1]:8443/v1",
	}
	for _, okURL := range validBaseURLs {
		if _, err := target.ClientConfig(genai.HTTPOptions{BaseURL: okURL}); err != nil {
			t.Errorf("ClientConfig(BaseURL=%q) unexpected error: %v", okURL, err)
		}
	}
}

func TestAIClientHardenR96_ExtraBodyPreservesNilCollectionsAndClonesNestedTypesRace(t *testing.T) {
	t.Parallel()

	target := ForAPIKey("dummy-key-r96")

	var (
		nilMapMapAny   map[string]map[string]any
		nilMapMapStr   map[string]map[string]string
		nilMapSliceStr map[string][]string
		nilMapSliceInt map[string][]int
		nilMapSliceI32 map[string][]int32
		nilMapSliceI64 map[string][]int64
		nilMapSliceF32 map[string][]float32
		nilMapSliceF64 map[string][]float64
		nilMapSliceB   map[string][]bool
		nilMapSliceByt map[string][]byte
		nilMapSliceAny map[string][]any
		nilAnySlice    []any
		nilS2Str       [][]string
		nilS2Int       [][]int
		nilS2F64       [][]float64
		nilS2Byt       [][]byte
		nilS2Any       [][]any
		nilSMMapAny    []map[string]any
		nilSMMapStr    []map[string]string
		nilSMMapInt    []map[string]int
		nilSMMapF64    []map[string]float64
	)

	nilOpt := genai.HTTPOptions{
		ExtraBody: map[string]any{
			"nilMapMapAny":   nilMapMapAny,
			"nilMapMapStr":   nilMapMapStr,
			"nilMapSliceStr": nilMapSliceStr,
			"nilMapSliceInt": nilMapSliceInt,
			"nilMapSliceI32": nilMapSliceI32,
			"nilMapSliceI64": nilMapSliceI64,
			"nilMapSliceF32": nilMapSliceF32,
			"nilMapSliceF64": nilMapSliceF64,
			"nilMapSliceB":   nilMapSliceB,
			"nilMapSliceByt": nilMapSliceByt,
			"nilMapSliceAny": nilMapSliceAny,
			"nilAnySlice":    nilAnySlice,
			"nilS2Str":       nilS2Str,
			"nilS2Int":       nilS2Int,
			"nilS2F64":       nilS2F64,
			"nilS2Byt":       nilS2Byt,
			"nilS2Any":       nilS2Any,
			"nilSMMapAny":    nilSMMapAny,
			"nilSMMapStr":    nilSMMapStr,
			"nilSMMapInt":    nilSMMapInt,
			"nilSMMapF64":    nilSMMapF64,
		},
	}

	cfgNil, err := target.ClientConfig(nilOpt)
	if err != nil {
		t.Fatalf("ClientConfig(nilOpt): %v", err)
	}
	ebNil := cfgNil.HTTPOptions.ExtraBody
	if ebNil["nilMapMapAny"].(map[string]map[string]any) != nil {
		t.Errorf("nilMapMapAny lost nil")
	}
	if ebNil["nilMapMapStr"].(map[string]map[string]string) != nil {
		t.Errorf("nilMapMapStr lost nil")
	}
	if ebNil["nilMapSliceStr"].(map[string][]string) != nil {
		t.Errorf("nilMapSliceStr lost nil")
	}
	if ebNil["nilMapSliceInt"].(map[string][]int) != nil {
		t.Errorf("nilMapSliceInt lost nil")
	}
	if ebNil["nilMapSliceI32"].(map[string][]int32) != nil {
		t.Errorf("nilMapSliceI32 lost nil")
	}
	if ebNil["nilMapSliceI64"].(map[string][]int64) != nil {
		t.Errorf("nilMapSliceI64 lost nil")
	}
	if ebNil["nilMapSliceF32"].(map[string][]float32) != nil {
		t.Errorf("nilMapSliceF32 lost nil")
	}
	if ebNil["nilMapSliceF64"].(map[string][]float64) != nil {
		t.Errorf("nilMapSliceF64 lost nil")
	}
	if ebNil["nilMapSliceB"].(map[string][]bool) != nil {
		t.Errorf("nilMapSliceB lost nil")
	}
	if ebNil["nilMapSliceByt"].(map[string][]byte) != nil {
		t.Errorf("nilMapSliceByt lost nil")
	}
	if ebNil["nilMapSliceAny"].(map[string][]any) != nil {
		t.Errorf("nilMapSliceAny lost nil")
	}
	if ebNil["nilAnySlice"].([]any) != nil {
		t.Errorf("nilAnySlice lost nil")
	}
	if ebNil["nilS2Str"].([][]string) != nil {
		t.Errorf("nilS2Str lost nil")
	}
	if ebNil["nilS2Int"].([][]int) != nil {
		t.Errorf("nilS2Int lost nil")
	}
	if ebNil["nilS2F64"].([][]float64) != nil {
		t.Errorf("nilS2F64 lost nil")
	}
	if ebNil["nilS2Byt"].([][]byte) != nil {
		t.Errorf("nilS2Byt lost nil")
	}
	if ebNil["nilS2Any"].([][]any) != nil {
		t.Errorf("nilS2Any lost nil")
	}
	if ebNil["nilSMMapAny"].([]map[string]any) != nil {
		t.Errorf("nilSMMapAny lost nil")
	}
	if ebNil["nilSMMapStr"].([]map[string]string) != nil {
		t.Errorf("nilSMMapStr lost nil")
	}
	if ebNil["nilSMMapInt"].([]map[string]int) != nil {
		t.Errorf("nilSMMapInt lost nil")
	}
	if ebNil["nilSMMapF64"].([]map[string]float64) != nil {
		t.Errorf("nilSMMapF64 lost nil")
	}

	sharedOpt := genai.HTTPOptions{
		ExtraBody: map[string]any{
			"mI32":  map[string][]int32{"k": {1, 2}},
			"mI64":  map[string][]int64{"k": {3, 4}},
			"mF32":  map[string][]float32{"k": {1.5}},
			"mBool": map[string][]bool{"k": {false}},
			"s2Int": [][]int{{10, 20}},
			"s2F64": [][]float64{{2.5}},
			"s2Byt": [][]byte{[]byte("seed")},
			"u":     []uint{7},
			"u32":   []uint32{8},
			"u64":   []uint64{9},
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
			eb["mI32"].(map[string][]int32)["k"][0] = int32(id + 100)
			eb["mI64"].(map[string][]int64)["k"][0] = int64(id + 100)
			eb["mF32"].(map[string][]float32)["k"][0] = float32(id + 100)
			eb["mBool"].(map[string][]bool)["k"][0] = true
			eb["s2Int"].([][]int)[0][0] = id + 100
			eb["s2F64"].([][]float64)[0][0] = float64(id + 100)
			eb["s2Byt"].([][]byte)[0][0] = byte('A' + (id % 26))
			eb["u"].([]uint)[0] = uint(id + 100)
			eb["u32"].([]uint32)[0] = uint32(id + 100)
			eb["u64"].([]uint64)[0] = uint64(id + 100)
			eb[fmt.Sprintf("extra-%d", id)] = true
		}(i)
	}
	wg.Wait()

	eb := sharedOpt.ExtraBody
	if got := eb["mI32"].(map[string][]int32)["k"][0]; got != 1 {
		t.Fatalf("mI32 mutated: %v", got)
	}
	if got := eb["mI64"].(map[string][]int64)["k"][0]; got != 3 {
		t.Fatalf("mI64 mutated: %v", got)
	}
	if got := eb["mF32"].(map[string][]float32)["k"][0]; got != 1.5 {
		t.Fatalf("mF32 mutated: %v", got)
	}
	if got := eb["mBool"].(map[string][]bool)["k"][0]; got != false {
		t.Fatalf("mBool mutated: %v", got)
	}
	if got := eb["s2Int"].([][]int)[0][0]; got != 10 {
		t.Fatalf("s2Int mutated: %v", got)
	}
	if got := eb["s2F64"].([][]float64)[0][0]; got != 2.5 {
		t.Fatalf("s2F64 mutated: %v", got)
	}
	if got := string(eb["s2Byt"].([][]byte)[0]); got != "seed" {
		t.Fatalf("s2Byt mutated: %q", got)
	}
	if got := eb["u"].([]uint)[0]; got != 7 {
		t.Fatalf("u mutated: %v", got)
	}
	if got := eb["u32"].([]uint32)[0]; got != 8 {
		t.Fatalf("u32 mutated: %v", got)
	}
	if got := eb["u64"].([]uint64)[0]; got != 9 {
		t.Fatalf("u64 mutated: %v", got)
	}
}

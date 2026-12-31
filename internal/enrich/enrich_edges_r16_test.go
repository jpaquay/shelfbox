package enrich

import (
	"bytes"
	"strings"
	"sync"
	"testing"
)

func TestEnrichEdgesR16_DecodeBoundedJSONAndNormalization(t *testing.T) {
	// Test decodeBoundedJSON edge cases
	validJSON := []byte(`{"title":"Test Book"}`)
	var target map[string]any
	if err := decodeBoundedJSON(bytes.NewReader(validJSON), 1024, &target); err != nil {
		t.Errorf("expected valid JSON decode: %v", err)
	}

	// Nil reader
	if err := decodeBoundedJSON(nil, 1024, &target); err == nil {
		t.Errorf("expected error for nil reader")
	}

	// Oversized JSON
	oversized := strings.Repeat(`{"a":1},`, 100)
	if err := decodeBoundedJSON(strings.NewReader(oversized), 10, &target); err == nil {
		t.Errorf("expected error for oversized JSON")
	}

	// Empty JSON
	if err := decodeBoundedJSON(strings.NewReader("   "), 1024, &target); err == nil {
		t.Errorf("expected error for empty JSON")
	}
}

func TestEnrichEdgesR16_ConcurrentStress(t *testing.T) {
	const workers = 8
	const iters = 50
	var wg sync.WaitGroup

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				r := strings.NewReader(`{"title":"Book ` + strings.Repeat("x", id) + `"}`)
				var m map[string]any
				_ = decodeBoundedJSON(r, 2048, &m)
			}
		}(w)
	}
	wg.Wait()
}

package aiclient

import (
	"math"
	"sync"
	"testing"

	"google.golang.org/genai"
)

func TestAIClientHardenR37_RetryOptionsNonFiniteClamping(t *testing.T) {
	t.Parallel()

	target := ForAPIKey("dummy-key-r37")
	cases := []struct {
		name     string
		init     float64
		max      float64
		wantInit float64
		wantMax  float64
	}{
		{name: "nan both", init: math.NaN(), max: math.NaN(), wantInit: 0, wantMax: 0},
		{name: "nan init positive max", init: math.NaN(), max: 5, wantInit: 0, wantMax: 5},
		{name: "positive init nan max", init: 7, max: math.NaN(), wantInit: 7, wantMax: 7},
		{name: "pos inf both", init: math.Inf(1), max: math.Inf(1), wantInit: maxClientRetryDelaySec, wantMax: maxClientRetryDelaySec},
		{name: "neg inf both", init: math.Inf(-1), max: math.Inf(-1), wantInit: 0, wantMax: 0},
		{name: "pos inf init neg inf max", init: math.Inf(1), max: math.Inf(-1), wantInit: maxClientRetryDelaySec, wantMax: maxClientRetryDelaySec},
	}

	var wg sync.WaitGroup
	for _, tc := range cases {
		tc := tc
		wg.Add(1)
		go func() {
			defer wg.Done()
			initVal := tc.init
			maxVal := tc.max
			cfg, err := target.ClientConfig(genai.HTTPOptions{
				RetryOptions: &genai.HTTPRetryOptions{
					InitialDelay: &initVal,
					MaxDelay:     &maxVal,
				},
			})
			if err != nil {
				t.Errorf("%s: ClientConfig error: %v", tc.name, err)
				return
			}
			ro := cfg.HTTPOptions.RetryOptions
			if ro == nil || ro.InitialDelay == nil || ro.MaxDelay == nil {
				t.Errorf("%s: expected non-nil retry delays", tc.name)
				return
			}
			if *ro.InitialDelay != tc.wantInit || *ro.MaxDelay != tc.wantMax {
				t.Errorf("%s: got (%v, %v), want (%v, %v)", tc.name, *ro.InitialDelay, *ro.MaxDelay, tc.wantInit, tc.wantMax)
			}
		}()
	}
	wg.Wait()
}

func TestAIClientHardenR37_PathTraversalAndControlChars(t *testing.T) {
	t.Parallel()

	studio := ForAPIKey("dummy-key-r37")
	vertex := ForVertex("proj-r37", "us-central1")

	badModels := []string{
		".",
		"..",
		"models/..",
		"models/.",
		"publishers/google/models/..",
		"gemini-2.5-flash\nfoo",
		"gemini-2.5-flash\x00",
		"gemini-2.5-flash\r\nbar",
		"projects/proj-r37/locations/us-central1/publishers/google/models/..",
	}
	for _, m := range badModels {
		if got := studio.ModelResource(m); got != "" {
			t.Errorf("studio.ModelResource(%q) = %q, want empty", m, got)
		}
		if got := vertex.ModelResource(m); got != "" {
			t.Errorf("vertex.ModelResource(%q) = %q, want empty", m, got)
		}
	}

	badProjects := []string{".", "..", "a/b", "a?b", "a#b", "a\\b", "proj\nx", "proj\x00"}
	for _, p := range badProjects {
		if got := VertexModelResource(p, "us-central1", "gemini-2.5-flash"); got != "" {
			t.Errorf("VertexModelResource(%q) = %q, want empty", p, got)
		}
	}

	if got := vertex.ModelResource("gemini-2.5-flash"); got != "projects/proj-r37/locations/us-central1/publishers/google/models/gemini-2.5-flash" {
		t.Fatalf("unexpected valid vertex resource: %q", got)
	}
}

package aiclient

import (
	"fmt"
	"sync"
	"testing"

	"google.golang.org/genai"
)

func TestAIClientHardenR101_BaseURLAndAPIVersionRejectInvalidUTF8BackslashAndInnerSpace(t *testing.T) {
	t.Parallel()

	target := ForAPIKey("dummy-key-r101")

	badBaseURLs := []string{
		"https://api.example.test/\xff",
		"https://api.example.test/v1\\evil",
		"https://api.example.test/v1 segment",
		"https://api.example.test/v1\u00a0segment",
		"https://api.example.test/v1\u0085",
		"https://api.example.test:0/v1",
		"https://api.example.test:/v1",
	}
	for _, bad := range badBaseURLs {
		if _, err := target.ClientConfig(genai.HTTPOptions{BaseURL: bad}); err == nil {
			t.Errorf("ClientConfig(BaseURL=%q) = nil error, want error", bad)
		}
	}

	badAPIVersions := []string{
		"v1\xffbeta",
		"v1\u0085",
		"v1/beta",
		"v1 beta",
	}
	for _, bad := range badAPIVersions {
		if _, err := target.ClientConfig(genai.HTTPOptions{APIVersion: bad}); err == nil {
			t.Errorf("ClientConfig(APIVersion=%q) = nil error, want error", bad)
		}
	}

	validCases := []genai.HTTPOptions{
		{BaseURL: "  https://api.example.test:443/v1  ", APIVersion: "  v1beta  "},
		{BaseURL: "https://[::1]:8443/v1", APIVersion: "v1alpha"},
		{BaseURL: "   ", APIVersion: "   "},
	}
	for _, opt := range validCases {
		if _, err := target.ClientConfig(opt); err != nil {
			t.Errorf("ClientConfig(%+v) unexpected error: %v", opt, err)
		}
	}
}

func TestAIClientHardenR101_ModelResourceAndVertexRejectInvalidUTF8AndDoublePrefix(t *testing.T) {
	t.Parallel()

	aiTarget := ForAPIKey("dummy-key-r101")
	vxTarget := ForVertex("proj-r101", "us-central1")

	badModels := []string{
		"gemini\xff-2.5",
		"models/gemini\xff-2.5",
		"gemini 2.5",
		"../secret",
	}
	for _, m := range badModels {
		if got := aiTarget.ModelResource(m); got != "" {
			t.Errorf("AIStudio ModelResource(%q) = %q, want empty", m, got)
		}
		if got := vxTarget.ModelResource(m); got != "" {
			t.Errorf("Vertex ModelResource(%q) = %q, want empty", m, got)
		}
	}

	doublePrefixed := []string{
		"projects/proj-r101/locations/us-central1/publishers/google/models/models/gemini-2.5",
		"projects/proj-r101/locations/us-central1/publishers/google/models/publishers/google/models/gemini-2.5",
		"projects/proj-r101/locations/us-central1/publishers/google/models/gemini\xff-2.5",
		"projects/other-proj/locations/us-central1/publishers/google/models/gemini-2.5",
	}
	for _, m := range doublePrefixed {
		if got := VertexModelResource("proj-r101", "us-central1", m); got != "" {
			t.Errorf("VertexModelResource(%q) = %q, want empty", m, got)
		}
	}

	if got := VertexModelResource("proj\xff-r101", "us-central1", "gemini-2.5"); got != "" {
		t.Errorf("VertexModelResource invalid UTF-8 project = %q, want empty", got)
	}

	wantFull := "projects/proj-r101/locations/us-central1/publishers/google/models/gemini-2.5"
	if got := VertexModelResource("proj-r101", "us-central1", wantFull); got != wantFull {
		t.Errorf("VertexModelResource valid full = %q, want %q", got, wantFull)
	}
	if got := VertexModelResource("proj-r101", "us-central1", "models/gemini-2.5"); got != wantFull {
		t.Errorf("VertexModelResource short models/ prefix = %q, want %q", got, wantFull)
	}
}

func TestAIClientHardenR101_ConcurrentClientConfigValidationRace(t *testing.T) {
	t.Parallel()

	target := ForVertex("proj-r101", "europe-west1")
	const workers = 24
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(id int) {
			defer wg.Done()
			if id%2 == 0 {
				if _, err := target.ClientConfig(genai.HTTPOptions{
					BaseURL:    fmt.Sprintf("https://worker-%d.example.test/v1\\bad", id),
					APIVersion: "v1beta",
				}); err == nil {
					t.Errorf("worker %d expected backslash BaseURL error", id)
				}
				return
			}
			cfg, err := target.ClientConfig(genai.HTTPOptions{
				BaseURL:    fmt.Sprintf("https://worker-%d.example.test:8443/v1", id),
				APIVersion: "v1beta",
			})
			if err != nil {
				t.Errorf("worker %d unexpected error: %v", id, err)
				return
			}
			if cfg.HTTPOptions.APIVersion != "v1beta" {
				t.Errorf("worker %d APIVersion = %q, want v1beta", id, cfg.HTTPOptions.APIVersion)
			}
		}(i)
	}
	wg.Wait()
}

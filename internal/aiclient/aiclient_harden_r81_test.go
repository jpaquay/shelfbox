package aiclient

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"google.golang.org/genai"
)

func TestAIClientHardenR81_LiveEndpointRejectsUnpinnedAndInvalidBackend(t *testing.T) {
	t.Parallel()

	unpinned := []struct {
		name   string
		target Target
	}{
		{name: "zero_value_target", target: Target{}},
		{name: "unknown_backend", target: Target{Backend: genai.Backend(999), APIKey: "dummy-key-r81"}},
		{name: "negative_backend", target: Target{Backend: genai.Backend(-1), Project: "proj-r81"}},
	}
	for _, tc := range unpinned {
		if got := tc.target.LiveEndpoint(); got != "" {
			t.Errorf("%s: LiveEndpoint() = %q, want empty", tc.name, got)
		}
	}

	studio := ForAPIKey("dummy-key-r81")
	if got := studio.LiveEndpoint(); got != AIStudioLiveEndpoint {
		t.Fatalf("studio LiveEndpoint() = %q, want %q", got, AIStudioLiveEndpoint)
	}

	vertex := ForVertex("proj-r81", "europe-west4")
	if got := vertex.LiveEndpoint(); got != VertexLiveEndpoint("europe-west4") {
		t.Fatalf("vertex LiveEndpoint() = %q, want %q", got, VertexLiveEndpoint("europe-west4"))
	}
}

func TestAIClientHardenR81_ClientConfigValidatesBaseURLAndAPIVersion(t *testing.T) {
	t.Parallel()

	target := ForAPIKey("dummy-key-r81")

	badBaseURLs := []string{
		"https://example.test\r\nX-Injected: 1",
		"https://example.test/\x00path",
		"file:///etc/passwd",
		"ftp://example.test/api",
		"javascript:alert(1)",
		"https://user:pass@example.test",
		"https:///missing-host",
		"://broken",
	}
	for _, bad := range badBaseURLs {
		if _, err := target.ClientConfig(genai.HTTPOptions{BaseURL: bad}); err == nil {
			t.Errorf("ClientConfig(BaseURL=%q) = nil error, want error", bad)
		}
	}

	badAPIVersions := []string{
		"v1\r\nX-Injected: 1",
		"v1\x00beta",
		"v1\n",
	}
	for _, bad := range badAPIVersions {
		if _, err := target.ClientConfig(genai.HTTPOptions{APIVersion: bad}); err == nil {
			t.Errorf("ClientConfig(APIVersion=%q) = nil error, want error", bad)
		}
	}

	// Whitespace-only BaseURL normalizes to empty; valid http/https URLs trim cleanly.
	cfgWS, err := target.ClientConfig(genai.HTTPOptions{BaseURL: "   "})
	if err != nil {
		t.Fatalf("ClientConfig whitespace BaseURL: %v", err)
	}
	if cfgWS.HTTPOptions.BaseURL != "" {
		t.Fatalf("whitespace BaseURL = %q, want empty", cfgWS.HTTPOptions.BaseURL)
	}

	cfgOK, err := target.ClientConfig(genai.HTTPOptions{BaseURL: "  https://api.example.test  ", APIVersion: "v1beta"})
	if err != nil {
		t.Fatalf("ClientConfig valid BaseURL: %v", err)
	}
	if cfgOK.HTTPOptions.BaseURL != "https://api.example.test" {
		t.Fatalf("trimmed BaseURL = %q, want https://api.example.test", cfgOK.HTTPOptions.BaseURL)
	}
	if cfgOK.HTTPOptions.APIVersion != "v1beta" {
		t.Fatalf("APIVersion = %q, want v1beta", cfgOK.HTTPOptions.APIVersion)
	}
}

func TestAIClientHardenR81_ClientConfigAndLiveEndpointConcurrentRace(t *testing.T) {
	t.Parallel()

	const workers = 20
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(id int) {
			defer wg.Done()
			invalid := Target{Backend: genai.Backend(id + 100), APIKey: fmt.Sprintf("dummy-key-%d", id)}
			if got := invalid.LiveEndpoint(); got != "" {
				t.Errorf("worker %d: invalid LiveEndpoint() = %q, want empty", id, got)
			}
			valid := ForAPIKey(fmt.Sprintf("dummy-key-%d", id))
			opt := genai.HTTPOptions{
				BaseURL:    fmt.Sprintf("https://worker-%d.example.test", id),
				APIVersion: "v1beta",
			}
			cfg, err := valid.ClientConfig(opt)
			if err != nil {
				t.Errorf("worker %d: ClientConfig error: %v", id, err)
				return
			}
			if !strings.HasPrefix(cfg.HTTPOptions.BaseURL, "https://worker-") {
				t.Errorf("worker %d: unexpected BaseURL %q", id, cfg.HTTPOptions.BaseURL)
			}
		}(i)
	}
	wg.Wait()
}

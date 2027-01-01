package aiclient

import (
	"net/http"
	"sync"
	"testing"
	"time"

	"google.golang.org/genai"
)

func TestAIClientHardenR91_BaseURLDelimitersWhitespaceAndPortBounds(t *testing.T) {
	t.Parallel()

	target := ForAPIKey("dummy-key-r91")

	badBaseURLs := []string{
		"https://api.example.test?",
		"https://api.example.test#",
		"https://api.example.test/v1?",
		"https://api.example.test/v1#",
		"https://api.example.test%20foo/v1",
		"https://api.example.test\u00a0/v1",
		`https://api.example.test\evil/v1`,
		"https://api.example.test:0/v1",
		"https://api.example.test:65536/v1",
		"https://api.example.test:99999/v1",
		"https://[::1]:70000/v1",
	}
	for _, bad := range badBaseURLs {
		if _, err := target.ClientConfig(genai.HTTPOptions{BaseURL: bad}); err == nil {
			t.Errorf("ClientConfig(BaseURL=%q) = nil error, want error", bad)
		}
	}

	validBaseURLs := []string{
		"",
		"   ",
		"https://api.example.test",
		"https://api.example.test:443/v1",
		"http://localhost:8080/v1",
		"https://api.example.test:65535/v1",
		"https://[::1]:8080/v1",
	}
	for _, okURL := range validBaseURLs {
		if _, err := target.ClientConfig(genai.HTTPOptions{BaseURL: okURL}); err != nil {
			t.Errorf("ClientConfig(BaseURL=%q) unexpected error: %v", okURL, err)
		}
	}
}

func TestAIClientHardenR91_ClientConfigAndValidationConcurrentRace(t *testing.T) {
	t.Parallel()

	target := ForAPIKey("dummy-key-r91")
	timeout := 5 * time.Second
	attempts := int32(2)
	shared := genai.HTTPOptions{
		BaseURL:      "https://api.example.test:8443/v1",
		APIVersion:   "v1beta",
		Headers:      http.Header{"X-Test": []string{"seed"}},
		Timeout:      &timeout,
		RetryOptions: &genai.HTTPRetryOptions{Attempts: &attempts, HTTPStatusCodes: []int32{429, 503}},
	}

	const workers = 24
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(id int) {
			defer wg.Done()
			opt := shared
			if id%3 == 0 {
				opt.BaseURL = "https://api.example.test?"
				if _, err := target.ClientConfig(opt); err == nil {
					t.Errorf("worker %d expected BaseURL error", id)
				}
				return
			}
			cfg, err := target.ClientConfig(opt)
			if err != nil {
				t.Errorf("worker %d unexpected ClientConfig error: %v", id, err)
				return
			}
			cfg.HTTPOptions.Headers.Set("X-Test", "mutated")
			*cfg.HTTPOptions.Timeout = time.Second
			*cfg.HTTPOptions.RetryOptions.Attempts = 9
			cfg.HTTPOptions.RetryOptions.HTTPStatusCodes[0] = 500
		}(i)
	}
	wg.Wait()

	if got := shared.Headers.Get("X-Test"); got != "seed" {
		t.Fatalf("shared Headers mutated: %q", got)
	}
	if timeout != 5*time.Second {
		t.Fatalf("shared Timeout mutated: %v", timeout)
	}
	if attempts != 2 {
		t.Fatalf("shared RetryOptions.Attempts mutated: %d", attempts)
	}
	if shared.RetryOptions.HTTPStatusCodes[0] != 429 {
		t.Fatalf("shared HTTPStatusCodes mutated: %v", shared.RetryOptions.HTTPStatusCodes)
	}
}

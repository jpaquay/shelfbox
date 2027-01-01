package aiclient

import (
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"google.golang.org/genai"
)

func TestAIClientHardenR48_HTTPOptionsDefensiveCopyRace(t *testing.T) {
	t.Parallel()

	target := ForAPIKey("dummy-key-r48")
	timeout := 5 * time.Second
	sharedOpt := genai.HTTPOptions{
		Headers: http.Header{
			"X-Trace-Id": []string{"base-r48"},
		},
		Timeout: &timeout,
		ExtraBody: map[string]any{
			"mode": "default",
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
			// Mutating the returned config's cloned Header, Timeout, and ExtraBody
			// must not race with sibling goroutines or mutate sharedOpt.
			cfg.HTTPOptions.Headers.Set("X-Trace-Id", fmt.Sprintf("worker-%d", id))
			cfg.HTTPOptions.Headers.Set(fmt.Sprintf("X-Worker-%d", id), "1")
			*cfg.HTTPOptions.Timeout = time.Duration(id+1) * time.Second
			cfg.HTTPOptions.ExtraBody["mode"] = fmt.Sprintf("mode-%d", id)
			cfg.HTTPOptions.ExtraBody[fmt.Sprintf("k-%d", id)] = id
		}(i)
	}
	wg.Wait()

	if got := sharedOpt.Headers.Get("X-Trace-Id"); got != "base-r48" {
		t.Fatalf("sharedOpt.Headers mutated: got %q, want %q", got, "base-r48")
	}
	if len(sharedOpt.Headers) != 1 {
		t.Fatalf("sharedOpt.Headers grew unexpectedly: %v", sharedOpt.Headers)
	}
	if *sharedOpt.Timeout != 5*time.Second {
		t.Fatalf("sharedOpt.Timeout mutated: got %v, want 5s", *sharedOpt.Timeout)
	}
	if got := sharedOpt.ExtraBody["mode"]; got != "default" || len(sharedOpt.ExtraBody) != 1 {
		t.Fatalf("sharedOpt.ExtraBody mutated: %v", sharedOpt.ExtraBody)
	}
}

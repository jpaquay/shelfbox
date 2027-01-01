package aiclient

import (
	"math"
	"net/http"
	"sync"
	"testing"

	"google.golang.org/genai"
)

func TestAIClientHardenR53_RetryOptionsExpBaseJitterStatusCodesDefensiveCopyAndClamp(t *testing.T) {
	t.Parallel()

	target := ForAPIKey("dummy-key-r53")

	cases := []struct {
		name        string
		expBase     float64
		wantExpBase float64
		jitter      float64
		wantJitter  float64
	}{
		{name: "nan_clamped_to_zero", expBase: math.NaN(), wantExpBase: 0, jitter: math.NaN(), wantJitter: 0},
		{name: "neg_inf_and_negative_clamped_to_zero", expBase: math.Inf(-1), wantExpBase: 0, jitter: -2.5, wantJitter: 0},
		{name: "pos_inf_clamped_to_max", expBase: math.Inf(1), wantExpBase: maxClientRetryExpBase, jitter: math.Inf(1), wantJitter: maxClientRetryJitter},
		{name: "above_max_clamped", expBase: 99.0, wantExpBase: maxClientRetryExpBase, jitter: 120.0, wantJitter: maxClientRetryJitter},
		{name: "zero_preserved", expBase: 0, wantExpBase: 0, jitter: 0, wantJitter: 0},
		{name: "valid_preserved", expBase: 2.0, wantExpBase: 2.0, jitter: 0.5, wantJitter: 0.5},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			expBase := tc.expBase
			jitter := tc.jitter
			codes := []int32{http.StatusTooManyRequests, http.StatusServiceUnavailable}
			shared := &genai.HTTPRetryOptions{
				ExpBase:         &expBase,
				Jitter:          &jitter,
				HTTPStatusCodes: codes,
			}

			cfg, err := target.ClientConfig(genai.HTTPOptions{RetryOptions: shared})
			if err != nil {
				t.Fatalf("ClientConfig error: %v", err)
			}
			ro := cfg.HTTPOptions.RetryOptions
			if ro == nil || ro.ExpBase == nil || ro.Jitter == nil {
				t.Fatalf("expected cloned ExpBase and Jitter pointers, got %+v", ro)
			}
			if *ro.ExpBase != tc.wantExpBase {
				t.Fatalf("ExpBase = %v, want %v", *ro.ExpBase, tc.wantExpBase)
			}
			if *ro.Jitter != tc.wantJitter {
				t.Fatalf("Jitter = %v, want %v", *ro.Jitter, tc.wantJitter)
			}
			if len(ro.HTTPStatusCodes) != 2 || ro.HTTPStatusCodes[0] != http.StatusTooManyRequests {
				t.Fatalf("unexpected HTTPStatusCodes: %v", ro.HTTPStatusCodes)
			}
		})
	}
}

func TestAIClientHardenR53_RetryOptionsExpBaseJitterStatusCodesRace(t *testing.T) {
	t.Parallel()

	target := ForAPIKey("dummy-key-r53")
	expBase := 2.0
	jitter := 0.5
	shared := &genai.HTTPRetryOptions{
		ExpBase:         &expBase,
		Jitter:          &jitter,
		HTTPStatusCodes: []int32{http.StatusTooManyRequests, http.StatusServiceUnavailable},
	}

	const workers = 24
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(id int) {
			defer wg.Done()
			cfg, err := target.ClientConfig(genai.HTTPOptions{RetryOptions: shared})
			if err != nil {
				t.Errorf("worker %d: ClientConfig error: %v", id, err)
				return
			}
			ro := cfg.HTTPOptions.RetryOptions
			// Mutating cloned pointers and slice must not race or mutate shared options.
			*ro.ExpBase = float64(id + 3)
			*ro.Jitter = float64(id + 1)
			ro.HTTPStatusCodes[0] = int32(500 + id)
			ro.HTTPStatusCodes = append(ro.HTTPStatusCodes, int32(408))
		}(i)
	}
	wg.Wait()

	if *shared.ExpBase != 2.0 {
		t.Fatalf("shared.ExpBase mutated: got %v, want 2.0", *shared.ExpBase)
	}
	if *shared.Jitter != 0.5 {
		t.Fatalf("shared.Jitter mutated: got %v, want 0.5", *shared.Jitter)
	}
	if len(shared.HTTPStatusCodes) != 2 || shared.HTTPStatusCodes[0] != http.StatusTooManyRequests || shared.HTTPStatusCodes[1] != http.StatusServiceUnavailable {
		t.Fatalf("shared.HTTPStatusCodes mutated: got %v", shared.HTTPStatusCodes)
	}
}

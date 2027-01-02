package aiclient

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/genai"
)

func TestAIClientHardenR134_ClientConfigBaseURLAndAPIVersionEdges(t *testing.T) {
	t.Parallel()

	target := ForAPIKey("dummy-aiclient-key-r134")

	// Spaces-only BaseURL and APIVersion normalize to empty strings (tabs are rejected as control chars).
	if _, err := target.ClientConfig(genai.HTTPOptions{BaseURL: "   \t "}); err == nil {
		t.Fatal("expected tab in BaseURL to be rejected as control character")
	}
	zeroTimeout := time.Duration(0)
	cfg, err := target.ClientConfig(genai.HTTPOptions{
		BaseURL:    "   ",
		APIVersion: "   ",
		Timeout:    &zeroTimeout,
		Headers:    http.Header{"X-Test": {"orig"}},
	})
	if err != nil {
		t.Fatalf("whitespace HTTPOptions unexpected err: %v", err)
	}
	if cfg.HTTPOptions.BaseURL != "" {
		t.Fatalf("BaseURL = %q, want empty", cfg.HTTPOptions.BaseURL)
	}
	if cfg.HTTPOptions.APIVersion != "" {
		t.Fatalf("APIVersion = %q, want empty", cfg.HTTPOptions.APIVersion)
	}
	if cfg.HTTPOptions.Timeout == nil || *cfg.HTTPOptions.Timeout != 0 {
		t.Fatalf("Timeout = %v, want non-nil 0", cfg.HTTPOptions.Timeout)
	}
	zeroTimeout = 5 * time.Second
	if *cfg.HTTPOptions.Timeout != 0 {
		t.Fatalf("Timeout was not isolated from caller mutation: got %v", *cfg.HTTPOptions.Timeout)
	}

	// Valid BaseURL boundary forms.
	for _, validURL := range []string{
		"http://[::1]:8080/v1",
		"https://example.com:1",
		"https://example.com:65535/api",
		"HTTP://example.com/v1/",
		"  https://example.com/path  ",
	} {
		got, err := target.ClientConfig(genai.HTTPOptions{BaseURL: validURL})
		if err != nil {
			t.Errorf("BaseURL %q unexpected err: %v", validURL, err)
			continue
		}
		if got.HTTPOptions.BaseURL != strings.TrimSpace(validURL) {
			t.Errorf("BaseURL %q -> %q", validURL, got.HTTPOptions.BaseURL)
		}
	}

	// Rejected BaseURL forms.
	for _, badURL := range []string{
		"http://example.com:0",
		"http://example.com:65536",
		"http://example.com:080",
		"http://example.com:",
		"http://[::1]:",
		"http://example.com\\path",
		"http://exa%6dple.com",
		"http://user@example.com",
		"http://example.com?a=1",
		"http://example.com#frag",
		"http:opaque-target",
		"ftp://example.com",
		"http://example.com\r\nX-Inject: 1",
		"http://exa mple.com",
		"http://example.com/" + string([]byte{0xff}),
	} {
		if _, err := target.ClientConfig(genai.HTTPOptions{BaseURL: badURL}); err == nil {
			t.Errorf("expected BaseURL %q to be rejected", badURL)
		}
	}

	// APIVersion valid and rejected forms.
	if got, err := target.ClientConfig(genai.HTTPOptions{APIVersion: " v1beta "}); err != nil || got.HTTPOptions.APIVersion != "v1beta" {
		t.Fatalf("valid APIVersion got=(%q, %v)", got.HTTPOptions.APIVersion, err)
	}
	for _, badVer := range []string{
		".",
		"..",
		"v1/beta",
		"v1\\beta",
		"v1?x",
		"v1#x",
		"v1%2f",
		"v1 beta",
		"v1\n",
		"v1" + string([]byte{0xff}),
	} {
		if _, err := target.ClientConfig(genai.HTTPOptions{APIVersion: badVer}); err == nil {
			t.Errorf("expected APIVersion %q to be rejected", badVer)
		}
	}

	// Negative timeout rejected.
	neg := -time.Millisecond
	if _, err := target.ClientConfig(genai.HTTPOptions{Timeout: &neg}); err == nil {
		t.Fatal("expected negative timeout to be rejected")
	}

	// Unpinned backend rejected.
	if _, err := (Target{}).ClientConfig(); !errors.Is(err, ErrInvalidBackend) {
		t.Fatalf("unpinned ClientConfig err = %v, want ErrInvalidBackend", err)
	}
}

func TestAIClientHardenR134_RetryOptionsClampingAndIsolationRace(t *testing.T) {
	t.Parallel()

	ptrI32 := func(v int32) *int32 { return &v }
	ptrF64 := func(v float64) *float64 { return &v }

	cases := []struct {
		name      string
		in        genai.HTTPRetryOptions
		wantAtt   int32
		wantInit  float64
		wantMax   float64
		wantExp   float64
		wantJit   float64
		wantCodes []int32
	}{
		{
			name: "lower clamps and NaN",
			in: genai.HTTPRetryOptions{
				Attempts:        ptrI32(0),
				InitialDelay:    ptrF64(math.NaN()),
				MaxDelay:        ptrF64(math.Inf(-1)),
				ExpBase:         ptrF64(math.NaN()),
				Jitter:          ptrF64(-2.5),
				HTTPStatusCodes: []int32{},
			},
			wantAtt:   1,
			wantInit:  0,
			wantMax:   0,
			wantExp:   0,
			wantJit:   0,
			wantCodes: []int32{},
		},
		{
			name: "upper clamps and MaxDelay raised to InitialDelay",
			in: genai.HTTPRetryOptions{
				Attempts:        ptrI32(99),
				InitialDelay:    ptrF64(45.0),
				MaxDelay:        ptrF64(5.0),
				ExpBase:         ptrF64(math.Inf(1)),
				Jitter:          ptrF64(math.Inf(1)),
				HTTPStatusCodes: []int32{429, 503},
			},
			wantAtt:   maxClientRetryAttempts,
			wantInit:  maxClientRetryDelaySec,
			wantMax:   maxClientRetryDelaySec,
			wantExp:   maxClientRetryExpBase,
			wantJit:   maxClientRetryJitter,
			wantCodes: []int32{429, 503},
		},
		{
			name: "Inf InitialDelay raises finite MaxDelay",
			in: genai.HTTPRetryOptions{
				Attempts:     ptrI32(3),
				InitialDelay: ptrF64(math.Inf(1)),
				MaxDelay:     ptrF64(12.0),
				ExpBase:      ptrF64(25.0),
				Jitter:       ptrF64(99.0),
			},
			wantAtt:  3,
			wantInit: maxClientRetryDelaySec,
			wantMax:  maxClientRetryDelaySec,
			wantExp:  maxClientRetryExpBase,
			wantJit:  maxClientRetryJitter,
		},
		{
			name: "negative InitialDelay clamped below positive MaxDelay",
			in: genai.HTTPRetryOptions{
				Attempts:     ptrI32(-4),
				InitialDelay: ptrF64(math.Inf(-1)),
				MaxDelay:     ptrF64(7.5),
				ExpBase:      ptrF64(math.Inf(-1)),
				Jitter:       ptrF64(math.NaN()),
			},
			wantAtt:  1,
			wantInit: 0,
			wantMax:  7.5,
			wantExp:  0,
			wantJit:  0,
		},
	}

	target := ForVertex("proj-r134", "us-central1")
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			shared := tc.in
			origAtt := *shared.Attempts
			origInit := *shared.InitialDelay

			var wg sync.WaitGroup
			for w := 0; w < 10; w++ {
				wg.Add(1)
				go func(id int) {
					defer wg.Done()
					cfg, err := target.ClientConfig(genai.HTTPOptions{RetryOptions: &shared})
					if err != nil {
						t.Errorf("worker %d err: %v", id, err)
						return
					}
					ro := cfg.HTTPOptions.RetryOptions
					if *ro.Attempts != tc.wantAtt {
						t.Errorf("Attempts = %d, want %d", *ro.Attempts, tc.wantAtt)
					}
					if *ro.InitialDelay != tc.wantInit {
						t.Errorf("InitialDelay = %v, want %v", *ro.InitialDelay, tc.wantInit)
					}
					if *ro.MaxDelay != tc.wantMax {
						t.Errorf("MaxDelay = %v, want %v", *ro.MaxDelay, tc.wantMax)
					}
					if *ro.ExpBase != tc.wantExp {
						t.Errorf("ExpBase = %v, want %v", *ro.ExpBase, tc.wantExp)
					}
					if *ro.Jitter != tc.wantJit {
						t.Errorf("Jitter = %v, want %v", *ro.Jitter, tc.wantJit)
					}
					if tc.wantCodes != nil {
						if ro.HTTPStatusCodes == nil || len(ro.HTTPStatusCodes) != len(tc.wantCodes) {
							t.Errorf("HTTPStatusCodes = %#v, want %#v", ro.HTTPStatusCodes, tc.wantCodes)
						}
						if len(ro.HTTPStatusCodes) > 0 {
							ro.HTTPStatusCodes[0] = 599
						}
					}
					// Mutate cloned pointers to verify full isolation under -race.
					*ro.Attempts = int32(50 + id)
					*ro.InitialDelay = float64(100 + id)
					*ro.MaxDelay = float64(200 + id)
					*ro.ExpBase = float64(300 + id)
					*ro.Jitter = float64(400 + id)
				}(w)
			}
			wg.Wait()

			initUnchanged := (*shared.InitialDelay == origInit) || (math.IsNaN(origInit) && math.IsNaN(*shared.InitialDelay))
			if *shared.Attempts != origAtt || !initUnchanged {
				t.Fatalf("shared RetryOptions mutated: attempts=%d init=%v", *shared.Attempts, *shared.InitialDelay)
			}
			if len(tc.wantCodes) > 0 && shared.HTTPStatusCodes[0] != tc.wantCodes[0] {
				t.Fatalf("shared HTTPStatusCodes mutated: %v", shared.HTTPStatusCodes)
			}
		})
	}
}

func TestAIClientHardenR134_ResolveAndNewClientContextEdgesRace(t *testing.T) {
	t.Parallel()

	// ResolveServer mode matrix.
	if tgt, err := ResolveServer("api_key", "dummy-r134-key", "", ""); err != nil || !tgt.IsAIStudio() {
		t.Fatalf("api_key mode = (%+v, %v)", tgt, err)
	}
	if tgt, err := ResolveServer("VERTEXAI", "", "proj-r134", "  "); err != nil || !tgt.IsVertex() || tgt.EffectiveLocation() != DefaultVertexLocation {
		t.Fatalf("VERTEXAI mode = (%+v, %v)", tgt, err)
	}
	if _, err := ResolveServer("unsupported_mode", "dummy", "proj", "us-central1"); err == nil {
		t.Fatal("expected unsupported mode error")
	}
	if _, err := ResolveServer("auto", "   ", "", ""); !errors.Is(err, ErrNoBackendConfigured) {
		t.Fatalf("empty auto err = %v, want ErrNoBackendConfigured", err)
	}

	// Resolve: whitespace BYOK falls back to Vertex; non-empty BYOK overrides unpinned server.
	vTarget := ForVertex("proj-r134", "europe-west1")
	if got, err := Resolve(" \t\n ", vTarget); err != nil || !got.IsVertex() || got.Location != "europe-west1" {
		t.Fatalf("whitespace BYOK fallback = (%+v, %v)", got, err)
	}
	unpinned := Target{Backend: genai.BackendUnspecified, APIKey: "stray-dummy"}
	if got, err := Resolve("dummy-byok-r134", unpinned); err != nil || !got.IsAIStudio() || got.APIKey != "dummy-byok-r134" {
		t.Fatalf("BYOK override = (%+v, %v)", got, err)
	}
	if _, err := Resolve("", unpinned); !errors.Is(err, ErrNoBackendConfigured) {
		t.Fatalf("unpinned server err = %v, want ErrNoBackendConfigured", err)
	}
	if got := unpinned.LiveEndpoint(); got != "" {
		t.Fatalf("unpinned LiveEndpoint = %q, want empty", got)
	}
	if got := unpinned.ModelResource("gemini-2.5-flash"); got != "" {
		t.Fatalf("unpinned ModelResource = %q, want empty", got)
	}

	// NewClient context edge cases.
	apiTarget := ForAPIKey("dummy-client-r134")
	var nilCtx context.Context
	if client, err := apiTarget.NewClient(nilCtx); err != nil || client == nil {
		t.Fatalf("NewClient(nil) = (%v, %v)", client, err)
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := apiTarget.NewClient(canceledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("NewClient(canceled) err = %v, want context.Canceled", err)
	}
	expiredCtx, cancelExp := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExp()
	if _, err := apiTarget.NewClient(expiredCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("NewClient(expired) err = %v, want context.DeadlineExceeded", err)
	}

	// VertexLiveEndpoint and VertexModelResource edge cases.
	if ep := VertexLiveEndpoint(" \tGLOBAL\n "); !strings.HasPrefix(ep, "wss://aiplatform.googleapis.com/") {
		t.Fatalf("GLOBAL endpoint = %q", ep)
	}
	loc63 := strings.Repeat("a", 63)
	loc64 := strings.Repeat("a", 64)
	if ep := VertexLiveEndpoint(loc63); !strings.HasPrefix(ep, "wss://"+loc63+"-aiplatform.googleapis.com/") {
		t.Fatalf("63-char location should be valid, got %q", ep)
	}
	for _, badLoc := range []string{"-bad", "bad-", loc64, "bad_loc", "bad.loc"} {
		if ep := VertexLiveEndpoint(badLoc); ep != "" {
			t.Errorf("VertexLiveEndpoint(%q) = %q, want empty", badLoc, ep)
		}
	}
	if res := VertexModelResource("proj-r134", "GLOBAL", "projects/proj-r134/locations/us-east1/publishers/google/models/gemini-2.5-flash"); res != "projects/proj-r134/locations/global/publishers/google/models/gemini-2.5-flash" {
		t.Fatalf("rescoped GLOBAL resource = %q", res)
	}
	for _, badModel := range []string{
		"models/publishers/google/models/gemini-2.5-flash",
		"publishers/google/models/models/gemini-2.5-flash",
		"projects/proj-r134/locations/-bad/publishers/google/models/gemini-2.5-flash",
		"projects/proj-r134/locations/us-central1/publishers/google/models/models/gemini-2.5-flash",
		"gemini\n2.5",
		".",
		"..",
		"gemini%2e5",
		string([]byte{0xff}),
	} {
		if res := vTarget.ModelResource(badModel); res != "" {
			t.Errorf("Vertex ModelResource(%q) = %q, want empty", badModel, res)
		}
	}

	// Concurrent read-only sanity under -race.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if r := vTarget.ModelResource("publishers/google/models/gemini-2.5-flash"); !strings.HasSuffix(r, "/models/gemini-2.5-flash") {
					t.Errorf("unexpected Vertex resource: %q", r)
				}
				if r := apiTarget.ModelResource("publishers/google/models/gemini-2.5-flash"); r != "models/gemini-2.5-flash" {
					t.Errorf("unexpected AI Studio resource: %q", r)
				}
			}
		}()
	}
	wg.Wait()
}

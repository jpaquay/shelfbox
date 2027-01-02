package aiclient

import (
	"context"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/genai"
)

func TestAIClientHardenR146_BaseURLPortAndAPIVersionBoundaryEdges(t *testing.T) {
	t.Parallel()

	target := ForAPIKey("\t dummy-aiclient-r146-key \n")
	if target.APIKey != "dummy-aiclient-r146-key" {
		t.Fatalf("ForAPIKey did not trim whitespace: %q", target.APIKey)
	}

	for _, good := range []string{
		"http://example.test:1",
		"https://example.test:65535/v1beta",
		"http://[::1]:1/api",
		"https://[::1]:65535/",
		"   ",
	} {
		cfg, err := target.ClientConfig(genai.HTTPOptions{BaseURL: good})
		if err != nil {
			t.Errorf("ClientConfig BaseURL=%q unexpected error: %v", good, err)
			continue
		}
		if cfg.HTTPOptions.BaseURL != strings.TrimSpace(good) {
			t.Errorf("BaseURL=%q, want %q", cfg.HTTPOptions.BaseURL, strings.TrimSpace(good))
		}
	}

	for _, bad := range []string{
		"   \t  ",
		"http://example.test:0",
		"http://example.test:65536",
		"http://example.test:",
		"http://example.test:0001",
		"http://user@example.test/v1",
		"http://[::1%25eth0]:8080",
		"http://example.test/v1\t",
		"http://example.test/v1\r\nX-Inject: 1",
		"http://example.test/v1\x7f",
		"http://example.test/\xff",
		"http://example.test?query=1",
		"http://example.test#frag",
		"ftp://example.test",
		"http://example.test\\path",
	} {
		if _, err := target.ClientConfig(genai.HTTPOptions{BaseURL: bad}); err == nil {
			t.Errorf("ClientConfig BaseURL=%q expected error, got nil", bad)
		}
	}

	for _, tc := range []struct {
		ver  string
		want string
	}{
		{"   ", ""},
		{"  v1beta  ", "v1beta"},
		{"v1", "v1"},
	} {
		cfg, err := target.ClientConfig(genai.HTTPOptions{APIVersion: tc.ver})
		if err != nil {
			t.Errorf("ClientConfig APIVersion=%q unexpected error: %v", tc.ver, err)
			continue
		}
		if cfg.HTTPOptions.APIVersion != tc.want {
			t.Errorf("APIVersion=%q, want %q", cfg.HTTPOptions.APIVersion, tc.want)
		}
	}

	for _, badVer := range []string{
		".",
		"..",
		"v1/beta",
		"v1\\beta",
		"v1%2fbeta",
		"v1?a=1",
		"v1#frag",
		"v1\x00beta",
		"v1\xffbeta",
		"v1 beta",
	} {
		if _, err := target.ClientConfig(genai.HTTPOptions{APIVersion: badVer}); err == nil {
			t.Errorf("ClientConfig APIVersion=%q expected error, got nil", badVer)
		}
	}

	// Backend validation edges in ClientConfig.
	if _, err := (Target{Backend: genai.BackendGeminiAPI, APIKey: "   "}).ClientConfig(); err == nil {
		t.Fatal("expected error for whitespace-only AI Studio APIKey")
	}
	if _, err := (Target{Backend: genai.BackendVertexAI, Project: "   "}).ClientConfig(); err == nil {
		t.Fatal("expected error for whitespace-only Vertex project")
	}
	if _, err := (Target{Backend: genai.Backend(123)}).ClientConfig(); !errors.Is(err, ErrInvalidBackend) {
		t.Fatalf("expected ErrInvalidBackend, got %v", err)
	}
	vCfg, err := (Target{Backend: genai.BackendVertexAI, Project: "  demo-r146  ", Location: "  "}).ClientConfig()
	if err != nil || vCfg.Project != "demo-r146" || vCfg.Location != DefaultVertexLocation {
		t.Fatalf("Vertex ClientConfig = (%+v, %v)", vCfg, err)
	}

	// Only opts[0] is applied when multiple HTTPOptions are supplied.
	multiCfg, err := target.ClientConfig(
		genai.HTTPOptions{APIVersion: "v1alpha"},
		genai.HTTPOptions{APIVersion: "v1beta"},
	)
	if err != nil || multiCfg.HTTPOptions.APIVersion != "v1alpha" {
		t.Fatalf("multi-opt ClientConfig = (%+v, %v), want v1alpha", multiCfg, err)
	}
}

func TestAIClientHardenR146_RetryBoundsAndDeepCloneMapTypesRace(t *testing.T) {
	t.Parallel()

	target := ForAPIKey("dummy-aiclient-r146-key")
	pF := func(v float64) *float64 { return &v }
	pI := func(v int32) *int32 { return &v }

	// NaN and negative retry bounds clamp to 0; Attempts > max clamp to maxClientRetryAttempts.
	cfgNaN, err := target.ClientConfig(genai.HTTPOptions{
		RetryOptions: &genai.HTTPRetryOptions{
			Attempts:     pI(99),
			InitialDelay: pF(math.NaN()),
			MaxDelay:     pF(math.NaN()),
			ExpBase:      pF(math.NaN()),
			Jitter:       pF(math.NaN()),
		},
	})
	if err != nil {
		t.Fatalf("ClientConfig NaN retry: %v", err)
	}
	ro := cfgNaN.HTTPOptions.RetryOptions
	if *ro.Attempts != maxClientRetryAttempts || *ro.InitialDelay != 0 || *ro.MaxDelay != 0 || *ro.ExpBase != 0 || *ro.Jitter != 0 {
		t.Fatalf("unexpected NaN/high clamping: att=%d init=%v max=%v exp=%v jit=%v",
			*ro.Attempts, *ro.InitialDelay, *ro.MaxDelay, *ro.ExpBase, *ro.Jitter)
	}

	// Negative floats clamp to 0; exact Attempt bounds (1 and 10) stay unchanged; MaxDelay < InitialDelay raised.
	cfgNeg, err := target.ClientConfig(genai.HTTPOptions{
		RetryOptions: &genai.HTTPRetryOptions{
			Attempts:     pI(1),
			InitialDelay: pF(-5),
			MaxDelay:     pF(-1),
			ExpBase:      pF(-2),
			Jitter:       pF(-0.5),
		},
	})
	if err != nil {
		t.Fatalf("ClientConfig negative retry: %v", err)
	}
	roNeg := cfgNeg.HTTPOptions.RetryOptions
	if *roNeg.Attempts != 1 || *roNeg.InitialDelay != 0 || *roNeg.MaxDelay != 0 || *roNeg.ExpBase != 0 || *roNeg.Jitter != 0 {
		t.Fatalf("unexpected negative clamping: att=%d init=%v max=%v exp=%v jit=%v",
			*roNeg.Attempts, *roNeg.InitialDelay, *roNeg.MaxDelay, *roNeg.ExpBase, *roNeg.Jitter)
	}

	cfgRaise, err := target.ClientConfig(genai.HTTPOptions{
		RetryOptions: &genai.HTTPRetryOptions{
			Attempts:     pI(maxClientRetryAttempts),
			InitialDelay: pF(5.0),
			MaxDelay:     pF(2.0),
		},
	})
	if err != nil {
		t.Fatalf("ClientConfig raise MaxDelay: %v", err)
	}
	if *cfgRaise.HTTPOptions.RetryOptions.Attempts != maxClientRetryAttempts || *cfgRaise.HTTPOptions.RetryOptions.MaxDelay != 5.0 {
		t.Fatalf("unexpected raise result: %+v", cfgRaise.HTTPOptions.RetryOptions)
	}

	// Build a nested map reaching past maxExtraBodyCloneDepth to verify depth guard terminates cleanly.
	deepLeaf := map[string]any{"leaf": "orig"}
	cur := deepLeaf
	for i := 0; i < maxExtraBodyCloneDepth+2; i++ {
		next := map[string]any{"child": cur}
		cur = next
	}

	sharedCodes := []int32{429, 503}
	sharedExtra := map[string]any{
		"mi":     map[string]int{"a": 1},
		"mi32":   map[string]int32{"a": 2},
		"mi64":   map[string]int64{"a": 3},
		"mf32":   map[string]float32{"a": 1.5},
		"mf64":   map[string]float64{"a": 2.5},
		"mb":     map[string]bool{"a": true},
		"mms":    map[string]map[string]string{"outer": {"k": "v"}},
		"mbytes": map[string][]byte{"b": []byte("ok")},
		"ss":     [][]string{{"x"}},
		"si":     [][]int{{10}},
		"sf":     [][]float64{{3.5}},
		"sb":     [][]byte{[]byte("z")},
		"sms":    []map[string]string{{"k": "s"}},
		"smi":    []map[string]int{{"k": 7}},
		"smf":    []map[string]float64{{"k": 9.5}},
		"smb":    []map[string]bool{{"k": false}},
		"deep":   cur,
	}

	sharedOpt := genai.HTTPOptions{
		ExtraBody: sharedExtra,
		RetryOptions: &genai.HTTPRetryOptions{
			HTTPStatusCodes: sharedCodes,
		},
	}

	const workers = 12
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			cfg, err := target.ClientConfig(sharedOpt)
			if err != nil {
				errs <- err
				return
			}
			cfg.HTTPOptions.RetryOptions.HTTPStatusCodes[0] = int32(500 + id)
			eb := cfg.HTTPOptions.ExtraBody
			eb["mi"].(map[string]int)["a"] = 100 + id
			eb["mi32"].(map[string]int32)["a"] = int32(200 + id)
			eb["mi64"].(map[string]int64)["a"] = int64(300 + id)
			eb["mf32"].(map[string]float32)["a"] = float32(id)
			eb["mf64"].(map[string]float64)["a"] = float64(id)
			eb["mb"].(map[string]bool)["a"] = false
			eb["mms"].(map[string]map[string]string)["outer"]["k"] = "changed"
			eb["mbytes"].(map[string][]byte)["b"][0] = 'X'
			eb["ss"].([][]string)[0][0] = "changed"
			eb["si"].([][]int)[0][0] = 999
			eb["sf"].([][]float64)[0][0] = 999.0
			eb["sb"].([][]byte)[0][0] = 'Q'
			eb["sms"].([]map[string]string)[0]["k"] = "changed"
			eb["smi"].([]map[string]int)[0]["k"] = 888
			eb["smf"].([]map[string]float64)[0]["k"] = 888.0
			eb["smb"].([]map[string]bool)[0]["k"] = true
			if eb["deep"] == nil {
				errs <- errors.New("expected deep map preserved")
				return
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent clone error: %v", err)
	}

	if sharedCodes[0] != 429 {
		t.Fatalf("sharedCodes mutated: %v", sharedCodes)
	}
	if sharedExtra["mi"].(map[string]int)["a"] != 1 ||
		sharedExtra["mi32"].(map[string]int32)["a"] != 2 ||
		sharedExtra["mi64"].(map[string]int64)["a"] != 3 ||
		sharedExtra["mb"].(map[string]bool)["a"] != true ||
		sharedExtra["mms"].(map[string]map[string]string)["outer"]["k"] != "v" ||
		string(sharedExtra["mbytes"].(map[string][]byte)["b"]) != "ok" ||
		sharedExtra["ss"].([][]string)[0][0] != "x" ||
		sharedExtra["si"].([][]int)[0][0] != 10 ||
		string(sharedExtra["sb"].([][]byte)[0]) != "z" ||
		sharedExtra["sms"].([]map[string]string)[0]["k"] != "s" ||
		sharedExtra["smi"].([]map[string]int)[0]["k"] != 7 ||
		sharedExtra["smb"].([]map[string]bool)[0]["k"] != false {
		t.Fatalf("sharedExtra was mutated during concurrent cloning")
	}
}

func TestAIClientHardenR146_ResolveServerVertexModelAndCanceledCtxRace(t *testing.T) {
	t.Parallel()

	// ResolveServer error and alias edges.
	if _, err := ResolveServer("vertex", "dummy-ignored", "   ", "us-east1"); err == nil {
		t.Fatal("expected error for vertex mode without project")
	}
	if _, err := ResolveServer("aistudio", "   ", "demo-proj", "us-east1"); err == nil {
		t.Fatal("expected error for aistudio mode without api key")
	}
	if _, err := ResolveServer("auto", "   ", "   ", ""); !errors.Is(err, ErrNoBackendConfigured) {
		t.Fatalf("expected ErrNoBackendConfigured, got %v", err)
	}
	if _, err := ResolveServer("custom-mode", "dummy", "demo-proj", ""); err == nil || !strings.Contains(err.Error(), "custom-mode") {
		t.Fatalf("expected unsupported mode error, got %v", err)
	}
	vTarget, err := ResolveServer("  ", "", "demo-r146", "")
	if err != nil || !vTarget.IsVertex() || vTarget.EffectiveLocation() != DefaultVertexLocation {
		t.Fatalf("ResolveServer auto vertex = (%+v, %v)", vTarget, err)
	}
	aTarget, err := ResolveServer(" aistudio ", "dummy-r146", "", "")
	if err != nil || !aTarget.IsAIStudio() {
		t.Fatalf("ResolveServer aistudio = (%+v, %v)", aTarget, err)
	}

	// Resolve fallback with unconfigured server target.
	if _, err := Resolve("", Target{Backend: genai.BackendVertexAI, Project: ""}); !errors.Is(err, ErrNoBackendConfigured) {
		t.Fatalf("Resolve unconfigured vertex = %v, want ErrNoBackendConfigured", err)
	}
	if got, err := Resolve("", Target{Backend: genai.BackendVertexAI, Project: "demo-r146", Location: "   "}); err != nil || got.Location != DefaultVertexLocation {
		t.Fatalf("Resolve default location = (%+v, %v)", got, err)
	}

	// LiveEndpoint edges.
	if got := VertexLiveEndpoint("   "); !strings.HasPrefix(got, "wss://"+DefaultVertexLocation+"-aiplatform.googleapis.com/") {
		t.Fatalf("VertexLiveEndpoint empty = %q", got)
	}
	if got := VertexLiveEndpoint("US-EAST4"); !strings.HasPrefix(got, "wss://us-east4-aiplatform.googleapis.com/") {
		t.Fatalf("VertexLiveEndpoint uppercase = %q", got)
	}
	for _, badLoc := range []string{"-us-central1", "us_central1", "us.central1", "us-central1/x"} {
		if got := VertexLiveEndpoint(badLoc); got != "" {
			t.Errorf("VertexLiveEndpoint(%q) = %q, want empty", badLoc, got)
		}
	}
	if (Target{}).LiveEndpoint() != "" {
		t.Fatal("unpinned LiveEndpoint should be empty")
	}
	if aTarget.LiveEndpoint() != AIStudioLiveEndpoint {
		t.Fatalf("AIStudio LiveEndpoint = %q", aTarget.LiveEndpoint())
	}
	if !strings.Contains(vTarget.LiveEndpoint(), DefaultVertexLocation) {
		t.Fatalf("Vertex LiveEndpoint = %q", vTarget.LiveEndpoint())
	}

	// VertexModelResource edges.
	for _, bad := range []struct {
		proj, loc, model string
	}{
		{"demo\x00proj", "us-central1", "gemini-2.5-flash"},
		{"demo-proj", "us\ncentral1", "gemini-2.5-flash"},
		{"demo-proj", "us-central1", "gemini\tflash"},
		{"   ", "us-central1", "gemini-2.5-flash"},
		{"demo-proj", "us-central1", "   "},
		{"demo-proj", "us-central1", "projects/demo-proj/locations/us-central1/models/gemini-2.5-flash"},
		{"demo-proj", "us-central1", "projects/demo-proj/locations/us?a=1/publishers/google/models/gemini-2.5-flash"},
		{"demo-proj", "us-central1", "projects/demo-proj/locations/us#f/publishers/google/models/gemini-2.5-flash"},
		{"demo-proj", "us-central1", "projects/demo-proj/locations/us\\x/publishers/google/models/gemini-2.5-flash"},
		{"demo-proj", "us-central1", "projects/demo-proj/locations/us-central1/publishers/google/models/   "},
	} {
		if got := VertexModelResource(bad.proj, bad.loc, bad.model); got != "" {
			t.Errorf("VertexModelResource(%q, %q, %q) = %q, want empty", bad.proj, bad.loc, bad.model, got)
		}
	}
	if got := aTarget.ModelResource("publishers/google/models/  gemini-2.5-flash  "); got != "models/gemini-2.5-flash" {
		t.Fatalf("ModelResource trimmed = %q", got)
	}
	if got := aTarget.ModelResource("bad\x00model"); got != "" {
		t.Fatalf("ModelResource control char = %q, want empty", got)
	}
	if got := vTarget.ModelResource("gemini-2.5-flash"); got != "projects/demo-r146/locations/"+DefaultVertexLocation+"/publishers/google/models/gemini-2.5-flash" {
		t.Fatalf("Vertex ModelResource = %q", got)
	}

	// Concurrent NewClient with canceled context returns context.Canceled cleanly.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := aTarget.NewClient(ctx); !errors.Is(err, context.Canceled) {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	// Verify valid timeout pointer is cloned and isolated.
	dur := 2 * time.Second
	cfg, err := aTarget.ClientConfig(genai.HTTPOptions{Timeout: &dur})
	if err != nil {
		t.Fatalf("ClientConfig timeout: %v", err)
	}
	*cfg.HTTPOptions.Timeout = 9 * time.Second
	if dur != 2*time.Second {
		t.Fatalf("caller timeout mutated: %v", dur)
	}
}

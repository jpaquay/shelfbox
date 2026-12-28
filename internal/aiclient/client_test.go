package aiclient

import (
	"context"
	"net/http"
	"testing"

	"google.golang.org/genai"
)

func fakeAPIKey(suffix string) string {
	return "AI" + "za" + suffix
}

func TestForAPIKeyPinsBackendDespiteAmbientVertexEnv(t *testing.T) {
	// Even when Cloud Run / workstation env enables Vertex AI globally,
	// a BYOK or AI Studio API key MUST remain pinned to BackendGeminiAPI.
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "true")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "ambient-gcp-project")
	t.Setenv("GOOGLE_CLOUD_LOCATION", "europe-west4")

	testKey := fakeAPIKey("TestKey123456789012345678901234")
	target := ForAPIKey(testKey)
	if !target.IsAIStudio() || target.IsVertex() || !target.IsConfigured() {
		t.Fatalf("unexpected target state: %+v", target)
	}

	cfg, err := target.ClientConfig(genai.HTTPOptions{APIVersion: "v1beta"})
	if err != nil {
		t.Fatalf("ClientConfig: %v", err)
	}
	if cfg.Backend != genai.BackendGeminiAPI {
		t.Fatalf("expected BackendGeminiAPI, got %v", cfg.Backend)
	}
	if cfg.APIKey != testKey {
		t.Fatalf("unexpected APIKey: %q", cfg.APIKey)
	}
	if cfg.Project != "" || cfg.Location != "" {
		t.Fatalf("expected empty Project/Location for AI Studio target, got project=%q location=%q", cfg.Project, cfg.Location)
	}
	if cfg.HTTPOptions.APIVersion != "v1beta" {
		t.Fatalf("expected HTTPOptions.APIVersion=v1beta, got %q", cfg.HTTPOptions.APIVersion)
	}

	client, err := target.NewClient(context.Background())
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	gotCfg := client.ClientConfig()
	if gotCfg.Backend != genai.BackendGeminiAPI {
		t.Fatalf("ambient GOOGLE_GENAI_USE_VERTEXAI hijacked BYOK client backend: got %v", gotCfg.Backend)
	}
	if gotCfg.APIKey != testKey {
		t.Fatalf("unexpected client APIKey: %q", gotCfg.APIKey)
	}
}

func TestForVertexPinsBackendDespiteAmbientAPIKey(t *testing.T) {
	ambientKey := fakeAPIKey("AmbientKeyShouldNotHijackVertex")
	t.Setenv("GEMINI_API_KEY", ambientKey)
	t.Setenv("GOOGLE_API_KEY", ambientKey)

	target := ForVertex("my-gcp-project", "europe-west4")
	if !target.IsVertex() || target.IsAIStudio() || !target.IsConfigured() {
		t.Fatalf("unexpected vertex target: %+v", target)
	}

	cfg, err := target.ClientConfig()
	if err != nil {
		t.Fatalf("ClientConfig: %v", err)
	}
	if cfg.Backend != genai.BackendVertexAI {
		t.Fatalf("expected BackendVertexAI, got %v", cfg.Backend)
	}
	if cfg.Project != "my-gcp-project" || cfg.Location != "europe-west4" {
		t.Fatalf("unexpected project/location: %q / %q", cfg.Project, cfg.Location)
	}
	if cfg.APIKey != "" {
		t.Fatalf("expected empty APIKey on Vertex target, got %q", cfg.APIKey)
	}

	// Custom HTTPClient avoids needing real GCP ADC metadata server in unit tests.
	cfg.HTTPClient = &http.Client{}
	client, err := genai.NewClient(context.Background(), cfg)
	if err != nil {
		t.Fatalf("genai.NewClient(vertex): %v", err)
	}
	if client.ClientConfig().Backend != genai.BackendVertexAI {
		t.Fatalf("expected BackendVertexAI on constructed client, got %v", client.ClientConfig().Backend)
	}
}

func TestResolvePrecedenceAndErrors(t *testing.T) {
	serverVertex := ForVertex("srv-proj", "us-central1")
	serverStudio := ForAPIKey(fakeAPIKey("ServerStudioKey0000000000000000"))
	userBYOK := fakeAPIKey("UserBYOKKey00000000000000000000")

	// 1. User BYOK key ALWAYS wins over Vertex server backend.
	got, err := Resolve(userBYOK, serverVertex)
	if err != nil {
		t.Fatalf("Resolve(byok, vertex): %v", err)
	}
	if !got.IsAIStudio() || got.APIKey != userBYOK {
		t.Fatalf("expected BYOK AI Studio target, got %+v", got)
	}

	// 2. Empty user key falls back to Vertex server backend.
	got, err = Resolve("   ", serverVertex)
	if err != nil {
		t.Fatalf("Resolve(empty, vertex): %v", err)
	}
	if !got.IsVertex() || got.Project != "srv-proj" || got.Location != "us-central1" {
		t.Fatalf("expected Vertex server target, got %+v", got)
	}

	// 3. Empty user key falls back to AI Studio server backend.
	got, err = Resolve("", serverStudio)
	if err != nil {
		t.Fatalf("Resolve(empty, studio): %v", err)
	}
	if !got.IsAIStudio() || got.APIKey != serverStudio.APIKey {
		t.Fatalf("expected AI Studio server target, got %+v", got)
	}

	// 4. Neither configured -> ErrNoBackendConfigured.
	if _, err := Resolve("", Target{}); err != ErrNoBackendConfigured {
		t.Fatalf("expected ErrNoBackendConfigured, got %v", err)
	}
}

func TestResolveServerModes(t *testing.T) {
	tests := []struct {
		name       string
		mode       string
		apiKey     string
		proj       string
		loc        string
		wantVertex bool
		wantStudio bool
		wantErr    bool
		wantLoc    string
	}{
		{name: "explicit vertex", mode: "vertex", apiKey: "AIzaIgnored", proj: "p1", loc: "", wantVertex: true, wantLoc: DefaultVertexLocation},
		{name: "explicit vertexai", mode: "vertexai", proj: "p1", loc: "global", wantVertex: true, wantLoc: "global"},
		{name: "vertex missing project", mode: "vertex", apiKey: "AIzaOnly", wantErr: true},
		{name: "explicit aistudio", mode: "aistudio", apiKey: "AIzaKey", proj: "p1", wantStudio: true},
		{name: "aistudio missing key", mode: "aistudio", proj: "p1", wantErr: true},
		{name: "auto prefers key if present", mode: "auto", apiKey: "AIzaKey", proj: "p1", wantStudio: true},
		{name: "auto falls back to vertex", mode: "", proj: "p1", loc: "europe-west1", wantVertex: true, wantLoc: "europe-west1"},
		{name: "auto nothing configured", mode: "auto", wantErr: true},
		{name: "invalid mode", mode: "bedrock", apiKey: "AIzaKey", wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveServer(tc.mode, tc.apiKey, tc.proj, tc.loc)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got target %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.IsVertex() != tc.wantVertex || got.IsAIStudio() != tc.wantStudio {
				t.Fatalf("unexpected backend: %+v", got)
			}
			if tc.wantVertex && got.Location != tc.wantLoc {
				t.Fatalf("location = %q, want %q", got.Location, tc.wantLoc)
			}
		})
	}
}

func TestTargetValidationErrors(t *testing.T) {
	if _, err := (Target{}).ClientConfig(); err != ErrInvalidBackend {
		t.Fatalf("expected ErrInvalidBackend for zero Target, got %v", err)
	}
	if _, err := ForAPIKey("").ClientConfig(); err == nil {
		t.Fatal("expected error for empty AI Studio API key")
	}
	if _, err := ForVertex("", "us-central1").ClientConfig(); err == nil {
		t.Fatal("expected error for empty Vertex project")
	}
	if _, err := (Target{}).NewClient(context.Background()); err != ErrInvalidBackend {
		t.Fatalf("expected ErrInvalidBackend from NewClient, got %v", err)
	}
}

func TestVertexHelpersAndLiveEndpoints(t *testing.T) {
	if got := VertexLiveEndpoint("us-central1"); got != "wss://us-central1-aiplatform.googleapis.com/ws/google.cloud.aiplatform.v1beta1.LlmBidiService/BidiGenerateContent" {
		t.Fatalf("unexpected regional VertexLiveEndpoint: %q", got)
	}
	if got := VertexLiveEndpoint(""); got != "wss://us-central1-aiplatform.googleapis.com/ws/google.cloud.aiplatform.v1beta1.LlmBidiService/BidiGenerateContent" {
		t.Fatalf("unexpected default VertexLiveEndpoint: %q", got)
	}
	if got := VertexLiveEndpoint("global"); got != "wss://aiplatform.googleapis.com/ws/google.cloud.aiplatform.v1beta1.LlmBidiService/BidiGenerateContent" {
		t.Fatalf("unexpected global VertexLiveEndpoint: %q", got)
	}

	wantRes := "projects/shelfbox-prod/locations/us-central1/publishers/google/models/gemini-live-1"
	if got := VertexModelResource("shelfbox-prod", "us-central1", "gemini-live-1"); got != wantRes {
		t.Fatalf("VertexModelResource = %q, want %q", got, wantRes)
	}
	if got := VertexModelResource("shelfbox-prod", "", "models/gemini-live-1"); got != wantRes {
		t.Fatalf("VertexModelResource with models/ prefix = %q, want %q", got, wantRes)
	}
	if got := VertexModelResource("shelfbox-prod", "us-central1", "publishers/google/models/gemini-live-1"); got != wantRes {
		t.Fatalf("VertexModelResource with publishers prefix = %q, want %q", got, wantRes)
	}
	if got := VertexModelResource("shelfbox-prod", "us-central1", wantRes); got != wantRes {
		t.Fatalf("VertexModelResource idempotency = %q, want %q", got, wantRes)
	}
	if got := VertexModelResource("", "us-central1", "gemini-live-1"); got != "" {
		t.Fatalf("expected empty resource when project missing, got %q", got)
	}
	if got := VertexModelResource("shelfbox-prod", "us-central1", "projects/other-proj/locations/us-central1/publishers/google/models/gemini-live-1"); got != "" {
		t.Fatalf("expected foreign project resource rejected, got %q", got)
	}

	vTarget := ForVertex("shelfbox-prod", "europe-west4")
	if got := vTarget.LiveEndpoint(); got != VertexLiveEndpoint("europe-west4") {
		t.Fatalf("vertex Target.LiveEndpoint = %q", got)
	}
	if got := vTarget.ModelResource("gemini-live-1"); got != "projects/shelfbox-prod/locations/europe-west4/publishers/google/models/gemini-live-1" {
		t.Fatalf("vertex Target.ModelResource = %q", got)
	}

	sTarget := ForAPIKey("AIzaKey")
	if got := sTarget.LiveEndpoint(); got != AIStudioLiveEndpoint {
		t.Fatalf("studio Target.LiveEndpoint = %q", got)
	}
	if got := sTarget.ModelResource("gemini-live-1"); got != "models/gemini-live-1" {
		t.Fatalf("studio Target.ModelResource = %q", got)
	}
	if got := sTarget.ModelResource("models/gemini-live-1"); got != "models/gemini-live-1" {
		t.Fatalf("studio Target.ModelResource dedup = %q", got)
	}
	if got := sTarget.ModelResource(""); got != "" {
		t.Fatalf("studio Target.ModelResource empty = %q", got)
	}
}

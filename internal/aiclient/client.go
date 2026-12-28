package aiclient

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"google.golang.org/genai"
)

const (
	// AIStudioLiveEndpoint is the Gemini Developer API (AI Studio) Live WebSocket endpoint.
	AIStudioLiveEndpoint = "wss://generativelanguage.googleapis.com/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent"

	// DefaultVertexLocation is the default GCP region for Vertex AI endpoints when none is specified.
	DefaultVertexLocation = "us-central1"
)

var (
	// ErrNoBackendConfigured indicates neither an AI Studio API key nor a Vertex AI project is available.
	ErrNoBackendConfigured = errors.New("no AI backend configured (missing Gemini API key and Vertex AI project)")

	// ErrInvalidBackend indicates an unrecognized or unpinned genai.Backend value.
	ErrInvalidBackend = errors.New("invalid or unpinned AI backend")
)

// Target describes a resolved, explicitly pinned Gemini execution backend:
// either Google AI Studio (API key) or Vertex AI (Application Default Credentials).
type Target struct {
	Backend  genai.Backend
	APIKey   string
	Project  string
	Location string
}

// ForAPIKey constructs a Target explicitly pinned to Google AI Studio (BackendGeminiAPI).
// Pinning Backend ensures ambient GOOGLE_GENAI_USE_VERTEXAI or GOOGLE_CLOUD_PROJECT
// environment variables never hijack a user BYOK or server API key onto Vertex ADC.
func ForAPIKey(apiKey string) Target {
	return Target{
		Backend: genai.BackendGeminiAPI,
		APIKey:  strings.TrimSpace(apiKey),
	}
}

// ForVertex constructs a Target explicitly pinned to Vertex AI ADC (BackendVertexAI).
func ForVertex(project, location string) Target {
	loc := strings.TrimSpace(location)
	if loc == "" {
		loc = DefaultVertexLocation
	}
	return Target{
		Backend:  genai.BackendVertexAI,
		Project:  strings.TrimSpace(project),
		Location: loc,
	}
}

// ResolveServer resolves the server-side AI backend from configuration values.
// backendMode supports "vertex"/"vertexai", "aistudio"/"gemini", or "auto"/"".
func ResolveServer(backendMode, apiKey, vertexProject, vertexLocation string) (Target, error) {
	mode := strings.ToLower(strings.TrimSpace(backendMode))
	key := strings.TrimSpace(apiKey)
	proj := strings.TrimSpace(vertexProject)

	switch mode {
	case "vertex", "vertexai":
		if proj == "" {
			return Target{}, errors.New("vertex AI backend requires VERTEX_AI_PROJECT or GOOGLE_CLOUD_PROJECT")
		}
		return ForVertex(proj, vertexLocation), nil
	case "aistudio", "gemini", "api_key":
		if key == "" {
			return Target{}, errors.New("AI Studio backend requires GEMINI_API_KEY")
		}
		return ForAPIKey(key), nil
	case "", "auto":
		if key != "" {
			return ForAPIKey(key), nil
		}
		if proj != "" {
			return ForVertex(proj, vertexLocation), nil
		}
		return Target{}, ErrNoBackendConfigured
	default:
		return Target{}, fmt.Errorf("unsupported AI backend mode %q", backendMode)
	}
}

// Resolve selects the effective execution Target for a request.
// When a non-empty userAPIKey (BYOK) is provided, it ALWAYS resolves to AI Studio
// pinned to genai.BackendGeminiAPI regardless of server backend or ambient env vars.
func Resolve(userAPIKey string, server Target) (Target, error) {
	if key := strings.TrimSpace(userAPIKey); key != "" {
		return ForAPIKey(key), nil
	}
	if server.IsConfigured() {
		if server.IsVertex() {
			return ForVertex(server.Project, server.Location), nil
		}
		if server.IsAIStudio() {
			return ForAPIKey(server.APIKey), nil
		}
	}
	return Target{}, ErrNoBackendConfigured
}

// IsVertex reports whether this target uses Vertex AI ADC.
func (t Target) IsVertex() bool {
	return t.Backend == genai.BackendVertexAI
}

// IsAIStudio reports whether this target uses Google AI Studio with an API key.
func (t Target) IsAIStudio() bool {
	return t.Backend == genai.BackendGeminiAPI
}

// IsConfigured reports whether the target has a pinned backend and its required credentials/project.
func (t Target) IsConfigured() bool {
	switch t.Backend {
	case genai.BackendGeminiAPI:
		return strings.TrimSpace(t.APIKey) != ""
	case genai.BackendVertexAI:
		return strings.TrimSpace(t.Project) != ""
	default:
		return false
	}
}

// EffectiveLocation returns the trimmed Vertex location, or DefaultVertexLocation if unset.
func (t Target) EffectiveLocation() string {
	if loc := strings.TrimSpace(t.Location); loc != "" {
		return loc
	}
	return DefaultVertexLocation
}

// ClientConfig builds an explicitly pinned *genai.ClientConfig for this Target.
func (t Target) ClientConfig(opts ...genai.HTTPOptions) (*genai.ClientConfig, error) {
	var cfg *genai.ClientConfig
	switch t.Backend {
	case genai.BackendGeminiAPI:
		key := strings.TrimSpace(t.APIKey)
		if key == "" {
			return nil, errors.New("AI Studio target requires a non-empty APIKey")
		}
		cfg = &genai.ClientConfig{
			Backend: genai.BackendGeminiAPI,
			APIKey:  key,
		}
	case genai.BackendVertexAI:
		proj := strings.TrimSpace(t.Project)
		if proj == "" {
			return nil, errors.New("Vertex AI target requires a non-empty Project")
		}
		cfg = &genai.ClientConfig{
			Backend:  genai.BackendVertexAI,
			Project:  proj,
			Location: t.EffectiveLocation(),
		}
	default:
		return nil, ErrInvalidBackend
	}
	if len(opts) > 0 {
		cfg.HTTPOptions = opts[0]
	}
	return cfg, nil
}

// NewClient constructs a *genai.Client pinned to this Target's backend.
func (t Target) NewClient(ctx context.Context, opts ...genai.HTTPOptions) (*genai.Client, error) {
	cfg, err := t.ClientConfig(opts...)
	if err != nil {
		return nil, err
	}
	return genai.NewClient(ctx, cfg)
}

// LiveEndpoint returns the appropriate Gemini Live WebSocket endpoint for this Target.
func (t Target) LiveEndpoint() string {
	if t.IsVertex() {
		return VertexLiveEndpoint(t.EffectiveLocation())
	}
	return AIStudioLiveEndpoint
}

// ModelResource formats a model identifier for this Target's API protocol
// ("projects/{project}/locations/{location}/publishers/google/models/{model}" for Vertex AI,
// "models/{model}" for AI Studio).
func (t Target) ModelResource(model string) string {
	if t.IsVertex() {
		return VertexModelResource(t.Project, t.EffectiveLocation(), model)
	}
	m := cleanModelID(model)
	if m == "" {
		return ""
	}
	return "models/" + m
}

// VertexLiveEndpoint returns the Vertex AI Gemini Live WebSocket endpoint for location.
// When location is "global", the global aiplatform host is used; otherwise the regional host is used.
func VertexLiveEndpoint(location string) string {
	loc := strings.TrimSpace(location)
	if loc == "" {
		loc = DefaultVertexLocation
	}
	if strings.EqualFold(loc, "global") {
		return "wss://aiplatform.googleapis.com/ws/google.cloud.aiplatform.v1beta1.LlmBidiService/BidiGenerateContent"
	}
	return fmt.Sprintf("wss://%s-aiplatform.googleapis.com/ws/google.cloud.aiplatform.v1beta1.LlmBidiService/BidiGenerateContent", loc)
}

// VertexModelResource returns the full Vertex AI publisher model resource name:
// "projects/{project}/locations/{location}/publishers/google/models/{model}".
func VertexModelResource(project, location, model string) string {
	proj := strings.TrimSpace(project)
	loc := strings.TrimSpace(location)
	if loc == "" {
		loc = DefaultVertexLocation
	}
	raw := strings.TrimSpace(model)
	if strings.HasPrefix(raw, "projects/") {
		// Only accept full resource names scoped to the exact target project and publisher path.
		prefix := fmt.Sprintf("projects/%s/locations/", proj)
		if !strings.HasPrefix(raw, prefix) || !strings.Contains(raw, "/publishers/google/models/") {
			return ""
		}
		if idx := strings.LastIndex(raw, "/publishers/google/models/"); idx >= 0 {
			raw = raw[idx+len("/publishers/google/models/"):]
		}
	}
	m := cleanModelID(raw)
	if proj == "" || m == "" || strings.ContainsAny(m, "/\\?#") {
		return ""
	}
	return fmt.Sprintf("projects/%s/locations/%s/publishers/google/models/%s", proj, loc, m)
}

func cleanModelID(model string) string {
	m := strings.TrimSpace(model)
	m = strings.TrimPrefix(m, "publishers/google/models/")
	m = strings.TrimPrefix(m, "models/")
	return strings.TrimSpace(m)
}

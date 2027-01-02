package aiclient

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"google.golang.org/genai"
)

const (
	// AIStudioLiveEndpoint is the Gemini Developer API (AI Studio) Live WebSocket endpoint.
	AIStudioLiveEndpoint = "wss://generativelanguage.googleapis.com/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent"

	// DefaultVertexLocation is the default GCP region for Vertex AI endpoints when none is specified.
	DefaultVertexLocation = "us-central1"

	maxClientRetryAttempts = int32(10)
	maxClientRetryDelaySec = 30.0
	maxClientRetryExpBase  = 10.0
	maxClientRetryJitter   = maxClientRetryDelaySec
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

// ValidateTarget checks that the target has required backend properties.
func (t Target) ValidateTarget() error {
	switch t.Backend {
	case genai.BackendGeminiAPI:
		if strings.TrimSpace(t.APIKey) == "" {
			return errors.New("missing API key for Gemini API backend")
		}
	case genai.BackendVertexAI:
		if strings.TrimSpace(t.Project) == "" {
			return errors.New("missing project for Vertex AI backend")
		}
	default:
		return ErrInvalidBackend
	}
	return nil
}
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
		opt := opts[0]
		if opt.BaseURL != "" {
			if !utf8.ValidString(opt.BaseURL) || hasControlChar(opt.BaseURL) {
				return nil, errors.New("HTTP BaseURL must not contain control characters")
			}
			if trimmed := strings.TrimSpace(opt.BaseURL); trimmed != "" {
				if strings.ContainsAny(trimmed, `?\#`) || hasSpace(trimmed) {
					return nil, errors.New("HTTP BaseURL must be a valid http or https URL without userinfo, query, or fragment")
				}
				u, err := url.Parse(trimmed)
				if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Hostname() == "" || u.User != nil || u.Opaque != "" || u.RawQuery != "" || u.Fragment != "" || !isCleanURLHost(u.Host, u.Port()) {
					return nil, errors.New("HTTP BaseURL must be a valid http or https URL without userinfo, query, or fragment")
				}
				opt.BaseURL = trimmed
			} else {
				opt.BaseURL = ""
			}
		}
		if opt.APIVersion != "" {
			if !utf8.ValidString(opt.APIVersion) || hasControlChar(opt.APIVersion) {
				return nil, errors.New("HTTP APIVersion must not contain control characters")
			}
			if trimmed := strings.TrimSpace(opt.APIVersion); trimmed != "" {
				if !isCleanPathSegment(trimmed) {
					return nil, errors.New("HTTP APIVersion must be a valid path segment")
				}
				opt.APIVersion = trimmed
			} else {
				opt.APIVersion = ""
			}
		}
		// Clone mutable map/header/pointer fields so callers sharing HTTPOptions across goroutines never race.
		if opt.Headers != nil {
			opt.Headers = opt.Headers.Clone()
		}
		if opt.Timeout != nil {
			if *opt.Timeout < 0 {
				return nil, errors.New("HTTP timeout must be non-negative")
			}
			t := *opt.Timeout
			opt.Timeout = &t
		}
		if opt.ExtraBody != nil {
			opt.ExtraBody = cloneExtraBodyMap(opt.ExtraBody, 0)
		}
		if opt.RetryOptions != nil {
			// Copy before clamping so callers sharing RetryOptions across goroutines never race.
			ro := *opt.RetryOptions
			if ro.Attempts != nil {
				att := *ro.Attempts
				if att < 1 {
					att = 1
				} else if att > maxClientRetryAttempts {
					att = maxClientRetryAttempts
				}
				ro.Attempts = &att
			}
			if ro.InitialDelay != nil {
				d := *ro.InitialDelay
				if math.IsNaN(d) || d < 0 {
					d = 0
				} else if math.IsInf(d, 1) || d > maxClientRetryDelaySec {
					d = maxClientRetryDelaySec
				}
				ro.InitialDelay = &d
			}
			if ro.MaxDelay != nil {
				d := *ro.MaxDelay
				if math.IsNaN(d) || d < 0 {
					d = 0
				} else if math.IsInf(d, 1) || d > maxClientRetryDelaySec {
					d = maxClientRetryDelaySec
				}
				ro.MaxDelay = &d
			}
			if ro.InitialDelay != nil && ro.MaxDelay != nil && *ro.MaxDelay < *ro.InitialDelay {
				d := *ro.InitialDelay
				ro.MaxDelay = &d
			}
			if ro.ExpBase != nil {
				eb := *ro.ExpBase
				if math.IsNaN(eb) || eb < 0 {
					eb = 0
				} else if math.IsInf(eb, 1) || eb > maxClientRetryExpBase {
					eb = maxClientRetryExpBase
				}
				ro.ExpBase = &eb
			}
			if ro.Jitter != nil {
				j := *ro.Jitter
				if math.IsNaN(j) || j < 0 {
					j = 0
				} else if math.IsInf(j, 1) || j > maxClientRetryJitter {
					j = maxClientRetryJitter
				}
				ro.Jitter = &j
			}
			if ro.HTTPStatusCodes != nil {
				ro.HTTPStatusCodes = slices.Clone(ro.HTTPStatusCodes)
			}
			opt.RetryOptions = &ro
		}
		cfg.HTTPOptions = opt
	}
	return cfg, nil
}

// NewClient constructs a *genai.Client pinned to this Target's backend.
func (t Target) NewClient(ctx context.Context, opts ...genai.HTTPOptions) (*genai.Client, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cfg, err := t.ClientConfig(opts...)
	if err != nil {
		return nil, err
	}
	return genai.NewClient(ctx, cfg)
}

// LiveEndpoint returns the appropriate Gemini Live WebSocket endpoint for this Target.
// Unpinned or unrecognized backends return "".
func (t Target) LiveEndpoint() string {
	if t.IsVertex() {
		return VertexLiveEndpoint(t.EffectiveLocation())
	}
	if t.IsAIStudio() {
		return AIStudioLiveEndpoint
	}
	return ""
}

// ModelResource formats a model identifier for this Target's API protocol
// ("projects/{project}/locations/{location}/publishers/google/models/{model}" for Vertex AI,
// "models/{model}" for AI Studio).
func (t Target) ModelResource(model string) string {
	if hasControlChar(model) {
		return ""
	}
	if t.IsVertex() {
		return VertexModelResource(t.Project, t.EffectiveLocation(), model)
	}
	if !t.IsAIStudio() {
		return ""
	}
	m := cleanModelID(model)
	if !isCleanPathSegment(m) {
		return ""
	}
	return "models/" + m
}

// VertexLiveEndpoint returns the Vertex AI Gemini Live WebSocket endpoint for location.
// When location is "global", the global aiplatform host is used; otherwise the regional host is used.
// Invalid location strings containing host/path injection characters return "".
func VertexLiveEndpoint(location string) string {
	loc := strings.TrimSpace(location)
	if loc == "" {
		loc = DefaultVertexLocation
	}
	if strings.EqualFold(loc, "global") {
		return "wss://aiplatform.googleapis.com/ws/google.cloud.aiplatform.v1beta1.LlmBidiService/BidiGenerateContent"
	}
	loc = strings.ToLower(loc)
	if !isValidVertexLocation(loc) {
		return ""
	}
	return fmt.Sprintf("wss://%s-aiplatform.googleapis.com/ws/google.cloud.aiplatform.v1beta1.LlmBidiService/BidiGenerateContent", loc)
}

func isValidVertexLocation(loc string) bool {
	if len(loc) == 0 || len(loc) > 63 {
		return false
	}
	if loc[0] == '-' || loc[len(loc)-1] == '-' {
		return false
	}
	for i := 0; i < len(loc); i++ {
		ch := loc[i]
		if !((ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '-') {
			return false
		}
	}
	return true
}

// VertexModelResource returns the full Vertex AI publisher model resource name:
// "projects/{project}/locations/{location}/publishers/google/models/{model}".
func VertexModelResource(project, location, model string) string {
	if hasControlChar(project) || hasControlChar(location) || hasControlChar(model) {
		return ""
	}
	proj := strings.TrimSpace(project)
	loc := strings.TrimSpace(location)
	if loc == "" {
		loc = DefaultVertexLocation
	}
	loc = strings.ToLower(loc)
	if !isValidVertexLocation(loc) {
		return ""
	}
	raw := strings.TrimSpace(model)
	m := ""
	if strings.HasPrefix(raw, "projects/") {
		// Only accept full resource names scoped to the exact target project and publisher path.
		prefix := fmt.Sprintf("projects/%s/locations/", proj)
		if !strings.HasPrefix(raw, prefix) {
			return ""
		}
		rest := raw[len(prefix):]
		pubIdx := strings.Index(rest, "/publishers/google/models/")
		if pubIdx <= 0 {
			return ""
		}
		rawLoc := rest[:pubIdx]
		if strings.ContainsAny(rawLoc, "/\\?#") || !isValidVertexLocation(strings.ToLower(rawLoc)) {
			return ""
		}
		// Do not double-strip nested "models/" or "publishers/google/models/" prefixes.
		m = strings.TrimSpace(rest[pubIdx+len("/publishers/google/models/"):])
	} else {
		m = cleanModelID(raw)
	}
	if !isCleanPathSegment(proj) || !isCleanPathSegment(m) {
		return ""
	}
	return fmt.Sprintf("projects/%s/locations/%s/publishers/google/models/%s", proj, loc, m)
}

func hasControlChar(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func hasSpace(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) {
			return true
		}
	}
	return false
}

func isCleanURLHost(host, port string) bool {
	if strings.ContainsAny(host, `\%`) || strings.HasSuffix(host, ":") {
		return false
	}
	for _, r := range host {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return false
		}
	}
	if port != "" {
		p, err := strconv.Atoi(port)
		if err != nil || p < 1 || p > 65535 || strconv.Itoa(p) != port {
			return false
		}
	}
	return true
}

func isCleanPathSegment(s string) bool {
	if s == "" || s == "." || s == ".." || !utf8.ValidString(s) || strings.ContainsAny(s, `/\?#%`) {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

const maxExtraBodyCloneDepth = 32

func cloneExtraBodyMap(src map[string]any, depth int) map[string]any {
	if src == nil {
		return nil
	}
	dst := make(map[string]any, len(src))
	if depth >= maxExtraBodyCloneDepth {
		for k, v := range src {
			dst[k] = v
		}
		return dst
	}
	for k, v := range src {
		dst[k] = cloneExtraBodyValue(v, depth+1)
	}
	return dst
}

func cloneExtraBodyValue(v any, depth int) any {
	if depth >= maxExtraBodyCloneDepth {
		return v
	}
	switch x := v.(type) {
	case map[string]any:
		return cloneExtraBodyMap(x, depth)
	case map[string]string:
		return maps.Clone(x)
	case map[string]int:
		return maps.Clone(x)
	case map[string]int32:
		return maps.Clone(x)
	case map[string]int64:
		return maps.Clone(x)
	case map[string]uint:
		return maps.Clone(x)
	case map[string]uint32:
		return maps.Clone(x)
	case map[string]uint64:
		return maps.Clone(x)
	case map[string]float32:
		return maps.Clone(x)
	case map[string]float64:
		return maps.Clone(x)
	case map[string]bool:
		return maps.Clone(x)
	case map[string]map[string]any:
		if x == nil {
			return x
		}
		out := make(map[string]map[string]any, len(x))
		for k, m := range x {
			out[k] = cloneExtraBodyMap(m, depth+1)
		}
		return out
	case map[string]map[string]string:
		if x == nil {
			return x
		}
		out := make(map[string]map[string]string, len(x))
		for k, m := range x {
			out[k] = maps.Clone(m)
		}
		return out
	case map[string][]string:
		if x == nil {
			return x
		}
		out := make(map[string][]string, len(x))
		for k, s := range x {
			out[k] = slices.Clone(s)
		}
		return out
	case map[string][]int:
		if x == nil {
			return x
		}
		out := make(map[string][]int, len(x))
		for k, s := range x {
			out[k] = slices.Clone(s)
		}
		return out
	case map[string][]int32:
		if x == nil {
			return x
		}
		out := make(map[string][]int32, len(x))
		for k, s := range x {
			out[k] = slices.Clone(s)
		}
		return out
	case map[string][]int64:
		if x == nil {
			return x
		}
		out := make(map[string][]int64, len(x))
		for k, s := range x {
			out[k] = slices.Clone(s)
		}
		return out
	case map[string][]uint:
		if x == nil {
			return x
		}
		out := make(map[string][]uint, len(x))
		for k, s := range x {
			out[k] = slices.Clone(s)
		}
		return out
	case map[string][]uint32:
		if x == nil {
			return x
		}
		out := make(map[string][]uint32, len(x))
		for k, s := range x {
			out[k] = slices.Clone(s)
		}
		return out
	case map[string][]uint64:
		if x == nil {
			return x
		}
		out := make(map[string][]uint64, len(x))
		for k, s := range x {
			out[k] = slices.Clone(s)
		}
		return out
	case map[string][]float32:
		if x == nil {
			return x
		}
		out := make(map[string][]float32, len(x))
		for k, s := range x {
			out[k] = slices.Clone(s)
		}
		return out
	case map[string][]float64:
		if x == nil {
			return x
		}
		out := make(map[string][]float64, len(x))
		for k, s := range x {
			out[k] = slices.Clone(s)
		}
		return out
	case map[string][]bool:
		if x == nil {
			return x
		}
		out := make(map[string][]bool, len(x))
		for k, s := range x {
			out[k] = slices.Clone(s)
		}
		return out
	case map[string][]byte:
		if x == nil {
			return x
		}
		out := make(map[string][]byte, len(x))
		for k, s := range x {
			out[k] = slices.Clone(s)
		}
		return out
	case map[string][]any:
		if x == nil {
			return x
		}
		out := make(map[string][]any, len(x))
		for k, s := range x {
			if s == nil {
				out[k] = nil
				continue
			}
			cp := make([]any, len(s))
			for i, item := range s {
				cp[i] = cloneExtraBodyValue(item, depth+1)
			}
			out[k] = cp
		}
		return out
	case []any:
		if x == nil {
			return x
		}
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = cloneExtraBodyValue(item, depth+1)
		}
		return out
	case [][]string:
		if x == nil {
			return x
		}
		out := make([][]string, len(x))
		for i, s := range x {
			out[i] = slices.Clone(s)
		}
		return out
	case [][]int:
		if x == nil {
			return x
		}
		out := make([][]int, len(x))
		for i, s := range x {
			out[i] = slices.Clone(s)
		}
		return out
	case [][]float64:
		if x == nil {
			return x
		}
		out := make([][]float64, len(x))
		for i, s := range x {
			out[i] = slices.Clone(s)
		}
		return out
	case [][]byte:
		if x == nil {
			return x
		}
		out := make([][]byte, len(x))
		for i, s := range x {
			out[i] = slices.Clone(s)
		}
		return out
	case [][]any:
		if x == nil {
			return x
		}
		out := make([][]any, len(x))
		for i, s := range x {
			if s == nil {
				continue
			}
			cp := make([]any, len(s))
			for j, item := range s {
				cp[j] = cloneExtraBodyValue(item, depth+1)
			}
			out[i] = cp
		}
		return out
	case []map[string]any:
		if x == nil {
			return x
		}
		out := make([]map[string]any, len(x))
		for i, m := range x {
			out[i] = cloneExtraBodyMap(m, depth+1)
		}
		return out
	case []map[string]string:
		if x == nil {
			return x
		}
		out := make([]map[string]string, len(x))
		for i, m := range x {
			out[i] = maps.Clone(m)
		}
		return out
	case []map[string]int:
		if x == nil {
			return x
		}
		out := make([]map[string]int, len(x))
		for i, m := range x {
			out[i] = maps.Clone(m)
		}
		return out
	case []map[string]float64:
		if x == nil {
			return x
		}
		out := make([]map[string]float64, len(x))
		for i, m := range x {
			out[i] = maps.Clone(m)
		}
		return out
	case []map[string]bool:
		if x == nil {
			return x
		}
		out := make([]map[string]bool, len(x))
		for i, m := range x {
			out[i] = maps.Clone(m)
		}
		return out
	case []string:
		return slices.Clone(x)
	case []byte:
		return slices.Clone(x)
	case []bool:
		return slices.Clone(x)
	case []int:
		return slices.Clone(x)
	case []int32:
		return slices.Clone(x)
	case []int64:
		return slices.Clone(x)
	case []uint:
		return slices.Clone(x)
	case []uint32:
		return slices.Clone(x)
	case []uint64:
		return slices.Clone(x)
	case []float32:
		return slices.Clone(x)
	case []float64:
		return slices.Clone(x)
	default:
		return v
	}
}

func cleanModelID(model string) string {
	m := strings.TrimSpace(model)
	if after, ok := strings.CutPrefix(m, "publishers/google/models/"); ok {
		m = after
	} else {
		m = strings.TrimPrefix(m, "models/")
	}
	return strings.TrimSpace(m)
}

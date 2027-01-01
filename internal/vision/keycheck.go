package vision

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/crypto"
)

const DefaultGeminiRESTBaseURL = "https://generativelanguage.googleapis.com"

var probeHTTPClient = &http.Client{Timeout: 10 * time.Second}

// KeyProbeResult describes the live validation outcome and detected billing tier of an AI Studio API key.
type KeyProbeResult struct {
	Valid                  bool   `json:"valid"`
	Code                   string `json:"code"`
	Tier                   string `json:"tier,omitempty"` // "free" | "paid"
	RecommendedVisionModel string `json:"recommended_vision_model,omitempty"`
	Fingerprint            string `json:"fingerprint,omitempty"`
	Message                string `json:"message"`
}

// ProbeGeminiAPIKey tests apiKey live against gemini-4-helium (Free+Paid) and gemini-4-neon (Paid only).
// Optional baseURL overrides the Gemini API host for offline unit tests.
func ProbeGeminiAPIKey(ctx context.Context, apiKey string, baseURL ...string) KeyProbeResult {
	if ctx == nil {
		ctx = context.Background()
	}
	apiKey = strings.TrimSpace(apiKey)
	if err := crypto.ValidateGeminiKeyFormat(apiKey); err != nil {
		return KeyProbeResult{
			Valid:   false,
			Code:    "INVALID_FORMAT",
			Message: err.Error(),
		}
	}

	host := DefaultGeminiRESTBaseURL
	if len(baseURL) > 0 && strings.TrimSpace(baseURL[0]) != "" {
		host = strings.TrimRight(strings.TrimSpace(baseURL[0]), "/")
	}

	client := probeHTTPClient
	fp := crypto.Fingerprint(apiKey)

	statusH, bodyH, errH := probeModel(ctx, client, host, apiKey, config.DefaultVisionModel)
	if errH != nil {
		return KeyProbeResult{
			Valid:       false,
			Code:        "NETWORK_ERROR",
			Fingerprint: fp,
			Message:     "Could not reach Gemini API: " + crypto.RedactSecrets(errH.Error()),
		}
	}
	if statusH != http.StatusOK {
		code, msg := classifyProbeError(statusH, bodyH)
		return KeyProbeResult{
			Valid:       false,
			Code:        code,
			Fingerprint: fp,
			Message:     msg,
		}
	}

	statusN, _, errN := probeModel(ctx, client, host, apiKey, config.DefaultPaidVisionModel)
	if errN == nil && statusN == http.StatusOK {
		return KeyProbeResult{
			Valid:                  true,
			Code:                   "OK",
			Tier:                   "paid",
			RecommendedVisionModel: config.DefaultPaidVisionModel,
			Fingerprint:            fp,
			Message:                "Paid tier key verified — Gemini 4 Neon & Gemini Live 1 enabled.",
		}
	}
	// Do not downgrade a valid key to Free tier on transient 408/429/5xx or network errors during the Paid probe.
	if errN != nil || statusN == http.StatusRequestTimeout || statusN == http.StatusTooManyRequests || statusN >= http.StatusInternalServerError {
		return KeyProbeResult{
			Valid:       true,
			Code:        "OK",
			Tier:        "",
			Fingerprint: fp,
			Message:     "Key verified on Gemini 4 Helium — paid-tier check temporarily unavailable (preserving existing tier).",
		}
	}

	return KeyProbeResult{
		Valid:                  true,
		Code:                   "OK",
		Tier:                   "free",
		RecommendedVisionModel: config.DefaultVisionModel,
		Fingerprint:            fp,
		Message:                "Free tier key verified — auto-selected Gemini 4 Helium + Gemini Live 1.",
	}
}

func probeModel(ctx context.Context, client *http.Client, host, apiKey, model string) (int, string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	payload := []byte(`{"contents":[{"parts":[{"text":"OK"}]}],"generationConfig":{"maxOutputTokens":2}}`)
	endpoint := host + "/v1beta/models/" + model + ":generateContent"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", apiKey)

	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	return resp.StatusCode, string(raw), nil
}

func classifyProbeError(status int, rawBody string) (string, string) {
	lower := strings.ToLower(rawBody)
	var apiErr struct {
		Error struct {
			Message string `json:"message"`
			Status  string `json:"status"`
		} `json:"error"`
	}
	_ = json.Unmarshal([]byte(rawBody), &apiErr)
	msg := crypto.RedactSecrets(strings.TrimSpace(apiErr.Error.Message))

	if strings.Contains(lower, "api_key_invalid") || strings.Contains(lower, "api key not valid") || status == http.StatusUnauthorized {
		return "INVALID_KEY", "Google rejected this API key as invalid. Double-check the full AIza… string in Google AI Studio."
	}
	if strings.Contains(lower, "referer") || strings.Contains(lower, "referrer") || strings.Contains(lower, "api_key_service_blocked") || status == http.StatusForbidden {
		return "KEY_RESTRICTED", "Key was blocked by API or referrer restrictions. Allow 'Generative Language API' and do NOT set website/HTTP-referrer restrictions (ShelfBox calls Gemini server-side)."
	}
	if status == http.StatusTooManyRequests || strings.Contains(lower, "quota") || strings.Contains(lower, "resource_exhausted") {
		return "QUOTA_EXCEEDED", "This key's Gemini quota is currently exhausted. Try again shortly or attach billing in Google AI Studio."
	}
	if msg == "" {
		msg = "Gemini API returned HTTP " + http.StatusText(status)
	}
	return "PROBE_FAILED", msg
}

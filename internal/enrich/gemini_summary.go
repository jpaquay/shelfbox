package enrich

import (
	"context"
	"fmt"
	"strings"

	"google.golang.org/genai"
	"google.golang.org/genai/interactions/models/interactions"
	"google.golang.org/genai/interactions/models/operations"
)

// GeminiSummaryFallback uses gemini-3.5-flash-lite with Google Search grounding
// only when public book APIs do not return a summary.
type GeminiSummaryFallback struct {
	DefaultAPIKey string
	DefaultModel  string
}

func (g *GeminiSummaryFallback) FetchSummary(ctx context.Context, q SearchQuery, apiKey, model string) (string, error) {
	key := strings.TrimSpace(apiKey)
	if key == "" {
		key = strings.TrimSpace(g.DefaultAPIKey)
	}
	if key == "" {
		return "", nil
	}
	mdl := strings.TrimSpace(model)
	if mdl == "" {
		mdl = strings.TrimSpace(g.DefaultModel)
	}
	if mdl == "" {
		mdl = "gemini-3.5-flash-lite"
	}

	client, err := genai.NewClient(ctx, &genai.ClientConfig{APIKey: key})
	if err != nil {
		return "", err
	}

	langHint := "English"
	switch strings.ToLower(strings.TrimSpace(q.Language)) {
	case "fr":
		langHint = "French"
	case "nl":
		langHint = "Dutch"
	case "de":
		langHint = "German"
	}

	prompt := fmt.Sprintf(
		"Write a concise, spoiler-free 2 to 3 sentence synopsis in %s for the book/comic: title=%q, series=%q, volume=%q, author=%q, isbn=%q. Output only the synopsis text with no markdown or citations.",
		langHint, q.Title, q.SeriesName, q.VolumeNumber, q.Author, q.ISBN,
	)

	tool := interactions.NewTool(interactions.GoogleSearch{})
	storeFalse := false
	input := interactions.NewInteractionsInput(prompt)
	thinking := summaryThinkingLevel(mdl)
	body := operations.NewCreateInteractionRequestBody(interactions.CreateModelInteraction{
		Model: interactions.Model(mdl),
		Input: &input,
		Tools: []interactions.Tool{tool},
		GenerationConfig: &interactions.GenerationConfig{
			ThinkingLevel:   &thinking,
			MaxOutputTokens: genai.Ptr(1024),
		},
		Store: &storeFalse,
	})

	resp, err := client.Interactions.Create(ctx, operations.CreateInteractionRequest{Body: body})
	if err != nil {
		return "", err
	}
	if resp == nil || resp.Interaction == nil || resp.Interaction.OutputText == nil {
		return "", nil
	}
	return cleanSummary(*resp.Interaction.OutputText), nil
}

func summaryThinkingLevel(model string) interactions.ThinkingLevel {
	m := strings.ToLower(strings.TrimSpace(model))
	if strings.Contains(m, "flash-lite") || strings.Contains(m, "helium") {
		return interactions.ThinkingLevelMinimal
	}
	return interactions.ThinkingLevelLow
}

package api

import (
	"context"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/db"
	"github.com/jpaquay/shelfbox/internal/enrich"
	"github.com/jpaquay/shelfbox/web"
)

func TestIntegrationWiringVertexTargetAndVaultError(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "shelfbox.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer store.Close()

	// 1. Firebase/Firestore without KEY_ENCRYPTION_SECRET returns a KeyVault error.
	badCfg := config.Config{
		AuthMode:       "firebase",
		StorageBackend: "sqlite",
		VisionModel:    config.DefaultVisionModel,
		SummaryModel:   config.DefaultSummaryModel,
		LiveModel:      config.DefaultLiveModel,
		LiveVoice:      config.DefaultLiveVoice,
	}
	if _, vErr := NewServerWithError(badCfg, store, nil, nil, web.Assets); vErr == nil {
		t.Fatalf("expected NewServerWithError to return KeyVault error when KEY_ENCRYPTION_SECRET is missing in firebase mode")
	}

	// 2. Vertex backend wires through Server, Enrich, and Voice (ResolveTarget + ReserveTarget).
	enricher := enrich.NewService(store, t.TempDir(), "", config.DefaultSummaryModel, nil)
	cfg := config.Config{
		AuthMode:                     "none",
		StorageBackend:               "sqlite",
		AIBackend:                    "vertex",
		VertexProjectID:              "test-vertex-proj",
		VertexLocation:               "europe-west1",
		EnableGeminiSearchGrounding:  true,
		GeminiSummaryThinkingLevel:   "low",
		GeminiSummaryMaxOutputTokens: 192,
		ServerDailyGroundingCap:      3,
		VisionModel:                  config.DefaultVisionModel,
		SummaryModel:                 config.DefaultSummaryModel,
		LiveModel:                    config.DefaultLiveModel,
		LiveVoice:                    config.DefaultLiveVoice,
	}
	srv, err := NewServerWithError(cfg, store, nil, enricher, web.Assets)
	if err != nil {
		t.Fatalf("NewServerWithError unexpected err: %v", err)
	}
	if !srv.ServerTarget.IsVertex() || srv.ServerTarget.Project != "test-vertex-proj" || srv.ServerTarget.Location != "europe-west1" {
		t.Fatalf("unexpected ServerTarget: %+v", srv.ServerTarget)
	}
	req := httptest.NewRequest("GET", "/api/voice/status", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("expected /api/voice/status 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"enabled":true`) {
		t.Fatalf("expected /api/voice/status enabled=true with Vertex ServerTarget, got %s", rec.Body.String())
	}
	if srv.Enrich.GeminiSummary == nil || !srv.Enrich.GeminiSummary.EnableSearchGrounding || srv.Enrich.GeminiSummary.SummaryMaxOutputTokens != 192 || srv.Enrich.GeminiSummary.SummaryThinkingLevel != "low" {
		t.Fatalf("expected Enrich.GeminiSummary cost/grounding config to be wired, got %+v", srv.Enrich.GeminiSummary)
	}
	if srv.DailyGroundingLimiter == nil || srv.DailyGroundingLimiter.limit != 3 {
		t.Fatalf("expected DailyGroundingLimiter limit=3, got %+v", srv.DailyGroundingLimiter)
	}
}

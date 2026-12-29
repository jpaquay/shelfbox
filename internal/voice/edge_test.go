package voice

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jpaquay/shelfbox/internal/db"
)

func TestVoiceServiceEdgeCases_ErrorsAndContextCancellation(t *testing.T) {
	ctx := db.WithUserID(context.Background(), db.DefaultUserID)
	store, err := db.Open(ctx, t.TempDir()+"/voice_edge.db")
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	// 1. Service with quota exceeded (AllowSession returns false)
	svcQuota := NewService(Config{
		Model: DefaultModel,
		AllowSession: func(ctx context.Context, fromServer bool) bool {
			return false
		},
		ResolveKey: func(_ context.Context) (string, bool) {
			return "", false
		},
	}, store)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		svcQuota.HandleStatus(w, r)
	}))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/voice/status")
	if err != nil {
		t.Fatalf("GET /api/voice/status: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected status 200 on status endpoint, got %d", resp.StatusCode)
	}

	// 2. Context cancellation during reserveTarget / handlers
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, _, _, status, errCode, _ := svcQuota.reserveTarget(cancelCtx, httptest.NewRequest("GET", "/", nil))
	if status == 0 {
		t.Fatalf("expected non-zero error status on unconfigured/cancelled target reservation, got code=%q", errCode)
	}
}

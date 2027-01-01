package voice

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/jpaquay/shelfbox/internal/db"
)

func TestVoiceEdgesR40_ServiceAndToolExecutionConcurrency(t *testing.T) {
	t.Parallel()

	ctx := db.WithUserID(context.Background(), db.DefaultUserID)
	tmpDir := t.TempDir()
	store, err := db.Open(ctx, tmpDir+"/voice_r40.db")
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			tools := []string{"navigate_to", "open_item", "search_books", "list_shelves", "unknown_tool"}
			toolName := tools[n%len(tools)]
			args := map[string]any{
				"page":     "home",
				"item_id":  "test-item",
				"query":    "Dune",
				"shelf_id": "shelf-1",
			}
			_, _ = ExecuteTool(ctx, store, toolName, args)
		}(i)
	}
	wg.Wait()
}

func TestVoiceEdgesR40_NilServiceHTTPHandlers(t *testing.T) {
	t.Parallel()

	var nilSvc *Service
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/voice/status", nil)
	nilSvc.HandleStatus(rr, req)
}

package voice

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/jpaquay/shelfbox/internal/aiclient"
	"github.com/jpaquay/shelfbox/internal/db"
)

func TestVoiceHardenR37_NilServiceAndNilCtxBridgeGuards(t *testing.T) {
	t.Parallel()

	var nilSvc *Service
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/voice/status", nil)
	nilSvc.HandleStatus(rr, req)
	nilSvc.HandleWS(rr, req)

	if tgt, ok := nilSvc.resolveTarget(nil); ok || tgt.IsConfigured() {
		t.Fatalf("expected unconfigured target from nil service, got %+v ok=%v", tgt, ok)
	}
	if _, _, _, _, status, _, _ := nilSvc.reserveTarget(nil, req); status != http.StatusPreconditionRequired {
		t.Fatalf("expected 428 from nil service reserveTarget, got %d", status)
	}

	// Ensure triggerGoAwayReconnect / reconnectAfterGoAway handle nil userCtx without panicking.
	outCh := newOutChannel(8)
	var errSeen bool
	var mu sync.Mutex
	bridge := newLiveBridge(nil, Config{
		Endpoint: "ws://127.0.0.1:1/unreachable",
		OnUpstreamError: func(ctx context.Context, keySource string, err error) {
			if ctx == nil {
				t.Errorf("OnUpstreamError received nil context")
			}
			mu.Lock()
			errSeen = true
			mu.Unlock()
		},
	}, nil, aiclient.ForAPIKey("dummy-key-r37"), "env", outCh)
	bridge.reconnectBackoff = 1
	bridge.mu.Lock()
	bridge.epoch = 1
	bridge.activeVoice = DefaultVoice
	bridge.mu.Unlock()

	bridge.triggerGoAwayReconnect(1, "1s")
	bridge.wg.Wait()
	outCh.Close()

	mu.Lock()
	seen := errSeen
	mu.Unlock()
	if !seen {
		t.Fatal("expected OnUpstreamError callback for unreachable reconnect target")
	}
}

func TestVoiceHardenR37_NavigateToUTF8TruncationAndCancelFallthrough(t *testing.T) {
	t.Parallel()

	ctx := db.WithUserID(context.Background(), db.DefaultUserID)
	store, err := db.Open(ctx, t.TempDir()+"/voice_harden_r37.db")
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	// Multi-byte UTF-8 series ID longer than maxToolIDLen bytes and runes.
	longID := strings.Repeat("é", maxToolIDLen+10)
	_, action := ExecuteTool(ctx, store, "navigate_to", map[string]any{
		"page":      "series",
		"series_id": longID,
	})
	if action == nil {
		t.Fatal("expected UI action")
	}
	gotID, _ := action.Payload["series_id"].(string)
	if !utf8.ValidString(gotID) {
		t.Fatalf("series_id split UTF-8 rune: %q", gotID)
	}
	if utf8.RuneCountInString(gotID) != maxToolIDLen {
		t.Fatalf("got %d runes, want %d", utf8.RuneCountInString(gotID), maxToolIDLen)
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	res, act := ExecuteTool(canceled, store, "open_item", map[string]any{
		"item_id":     "missing-id",
		"title_query": "Dune",
	})
	if act != nil || res["error"] != "request canceled" {
		t.Fatalf("expected request canceled for open_item, got res=%+v act=%+v", res, act)
	}
	res, act = ExecuteTool(canceled, store, "update_reading_status", map[string]any{
		"item_id":        "missing-id",
		"title_query":    "Dune",
		"reading_status": "read",
	})
	if act != nil || res["error"] != "request canceled" {
		t.Fatalf("expected request canceled for update_reading_status, got res=%+v act=%+v", res, act)
	}
}

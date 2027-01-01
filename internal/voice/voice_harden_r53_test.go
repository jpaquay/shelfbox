package voice

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/jpaquay/shelfbox/internal/aiclient"
	"github.com/jpaquay/shelfbox/internal/db"
)

type epochHookStore struct {
	db.Store
	entered chan struct{}
	release chan struct{}
	calls   atomic.Int64
}

func (s *epochHookStore) ListLocations(_ context.Context) ([]db.Location, error) {
	s.calls.Add(1)
	if s.entered != nil {
		select {
		case s.entered <- struct{}{}:
		default:
		}
	}
	if s.release != nil {
		<-s.release
	}
	return []db.Location{{ID: "loc-r53", Name: "Shelf A", Path: "Room / Shelf A", TotalCount: 1}}, nil
}

func TestVoiceHardenR53_StaleToolCallDoesNotEmitUIActionOnSupersededEpoch(t *testing.T) {
	t.Parallel()

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	store := &epochHookStore{
		entered: entered,
		release: release,
	}

	toolFrameSent := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")

		// Wait for setup message and reply setupComplete.
		_, _, err = conn.Read(r.Context())
		if err != nil {
			return
		}
		if err := conn.Write(r.Context(), websocket.MessageText, []byte(`{"setupComplete":{}}`)); err != nil {
			return
		}

		// Send two sequential tool calls in one message so we also verify the loop stops before the second call.
		msg := `{"toolCall":{"functionCalls":[` +
			`{"id":"c1","name":"list_locations","args":{"navigate":true}},` +
			`{"id":"c2","name":"list_locations","args":{"navigate":true}}` +
			`]}}`
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(msg))
		close(toolFrameSent)

		// Keep socket open until test completes.
		<-r.Context().Done()
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	outCh := newOutChannel(16)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	bridge := newLiveBridge(ctx, Config{Endpoint: wsURL}, store, aiclient.ForAPIKey("dummy-key-r53"), "settings", outCh)
	if err := bridge.Start(ctx, DefaultVoice, "collection"); err != nil {
		t.Fatalf("bridge.Start failed: %v", err)
	}

	select {
	case <-toolFrameSent:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for server to send toolCall frame")
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for tool execution to start")
	}

	// Simulate session supersession by advancing epoch while tool call is in flight.
	bridge.mu.Lock()
	bridge.epoch++
	bridge.mu.Unlock()

	close(release)
	bridge.Close()
	outCh.Close()

	for {
		f, ok := outCh.Pop()
		if !ok {
			break
		}
		var payload map[string]any
		if err := json.Unmarshal(f.data, &payload); err == nil {
			if payload["type"] == "UI_ACTION" {
				t.Fatalf("stale tool call emitted UI_ACTION after epoch superseded: %s", string(f.data))
			}
		}
	}

	if got := store.calls.Load(); got != 1 {
		t.Fatalf("expected second tool call in stale batch to be skipped, got %d store calls", got)
	}
}

func TestVoiceHardenR53_ReconnectAndDialFailFastOnCanceledContext(t *testing.T) {
	t.Parallel()

	var revokedCalls, resolveCalls, tokenCalls atomic.Int64
	outCh := newOutChannel(8)
	bridge := newLiveBridge(context.Background(), Config{
		Endpoint: "ws://127.0.0.1:1/unreachable",
		CheckRevoked: func(_ context.Context) bool {
			revokedCalls.Add(1)
			return false
		},
		VertexTokenSource: func(_ context.Context) (string, error) {
			tokenCalls.Add(1)
			return "dummy-token-r53", nil
		},
	}, nil, aiclient.ForVertex("dummy-project-r53", "us-central1"), "vertex", outCh)
	bridge.resolveTarget = func(_ context.Context) (aiclient.Target, bool) {
		resolveCalls.Add(1)
		return aiclient.ForVertex("dummy-project-r53", "us-central1"), true
	}

	bridge.mu.Lock()
	bridge.epoch = 5
	bridge.reconnecting = true
	bridge.mu.Unlock()

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	bridge.wg.Add(1)
	bridge.reconnectAfterGoAway(canceledCtx, 5, bridge.target, "vertex", DefaultVoice, "collection", "")
	bridge.wg.Wait()

	bridge.mu.Lock()
	stillReconnecting := bridge.reconnecting
	bridge.mu.Unlock()
	if stillReconnecting {
		t.Fatal("expected reconnecting flag to clear on canceled reconnect context")
	}
	if revokedCalls.Load() != 0 || resolveCalls.Load() != 0 {
		t.Fatalf("expected CheckRevoked/resolveTarget skipped on canceled ctx, got revoked=%d resolve=%d", revokedCalls.Load(), resolveCalls.Load())
	}

	_, err := bridge.dialAndSetup(canceledCtx, bridge.target, DefaultVoice, "collection", "")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("dialAndSetup canceled err = %v, want context.Canceled", err)
	}
	if got := tokenCalls.Load(); got != 0 {
		t.Fatalf("expected VertexTokenSource skipped on canceled ctx, got %d calls", got)
	}
}

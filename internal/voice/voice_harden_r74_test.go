package voice

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/jpaquay/shelfbox/internal/aiclient"
)

func TestVoiceHardenR74_ReconnectFailureClearsResumeHandleAndCounter(t *testing.T) {
	t.Parallel()

	outCh := newOutChannel(8)
	bridge := newLiveBridge(context.Background(), Config{
		Endpoint: "ws://127.0.0.1:1/unreachable",
	}, nil, aiclient.ForAPIKey("dummy-key-r74"), "env", outCh)
	bridge.reconnectBackoff = time.Millisecond

	sessionCtx, sessionCancel := context.WithCancel(context.Background())
	bridge.mu.Lock()
	bridge.epoch = 3
	bridge.reconnecting = true
	bridge.goAwayReconnects = maxGoAwayReconnects
	bridge.resumeHandle = "stale-handle-r74"
	bridge.sessionCtx = sessionCtx
	bridge.sessionCancel = sessionCancel
	bridge.mu.Unlock()

	bridge.wg.Add(1)
	bridge.reconnectAfterGoAway(sessionCtx, 3, aiclient.ForAPIKey("dummy-key-r74"), "env", DefaultVoice, "collection", "stale-handle-r74")
	bridge.wg.Wait()
	outCh.Close()

	bridge.mu.Lock()
	gotHandle := bridge.resumeHandle
	gotReconnects := bridge.goAwayReconnects
	gotCtx := bridge.sessionCtx
	gotCancel := bridge.sessionCancel
	bridge.mu.Unlock()

	if gotHandle != "" {
		t.Fatalf("expected stale resumeHandle to be cleared after failed reconnect, got %q", gotHandle)
	}
	if gotReconnects != 0 {
		t.Fatalf("expected goAwayReconnects reset to 0 after failed reconnect, got %d", gotReconnects)
	}
	if gotCtx != nil || gotCancel != nil || sessionCtx.Err() != context.Canceled {
		t.Fatalf("expected session context cleared and canceled, ctxErr=%v", sessionCtx.Err())
	}
}

func TestVoiceHardenR74_ReadUpstreamErrorCancelsSessionContext(t *testing.T) {
	t.Parallel()

	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		// Close immediately after accepting so readUpstreamLoop observes an upstream read error.
		_ = conn.Close(websocket.StatusGoingAway, "upstream dropped")
	}))
	defer upSrv.Close()

	wsURL := "ws" + strings.TrimPrefix(upSrv.URL, "http")
	conn, _, err := websocket.Dial(context.Background(), wsURL, nil)
	if err != nil {
		t.Fatalf("dial upstream stub: %v", err)
	}
	defer conn.CloseNow()

	outCh := newOutChannel(8)
	bridge := newLiveBridge(context.Background(), Config{}, nil, aiclient.ForAPIKey("dummy-key-r74"), "env", outCh)
	sessionCtx, sessionCancel := context.WithCancel(context.Background())

	bridge.mu.Lock()
	bridge.conn = conn
	bridge.epoch = 1
	bridge.sessionCtx = sessionCtx
	bridge.sessionCancel = sessionCancel
	bridge.wg.Add(1)
	bridge.mu.Unlock()

	bridge.readUpstreamLoop(conn, 1, sessionCtx)
	outCh.Close()

	if sessionCtx.Err() != context.Canceled {
		t.Fatalf("expected upstream disconnect to cancel sessionCtx for in-flight tools, got %v", sessionCtx.Err())
	}
	bridge.mu.Lock()
	gotConn := bridge.conn
	gotCtx := bridge.sessionCtx
	gotCancel := bridge.sessionCancel
	bridge.mu.Unlock()
	if gotConn != nil || gotCtx != nil || gotCancel != nil {
		t.Fatal("expected bridge conn/sessionCtx/sessionCancel to be cleared after upstream disconnect")
	}

	var sawIdle bool
	for {
		f, ok := outCh.Pop()
		if !ok {
			break
		}
		var payload map[string]string
		if err := json.Unmarshal(f.data, &payload); err == nil && payload["type"] == "STATUS" && payload["state"] == "idle" {
			sawIdle = true
		}
	}
	if !sawIdle {
		t.Fatal("expected idle STATUS frame after upstream disconnect")
	}
}

func TestVoiceHardenR74_ConcurrentDisconnectAndStopRace(t *testing.T) {
	t.Parallel()

	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		_ = conn.Close(websocket.StatusGoingAway, "bye")
	}))
	defer upSrv.Close()

	wsURL := "ws" + strings.TrimPrefix(upSrv.URL, "http")
	outCh := newOutChannel(16)
	bridge := newLiveBridge(context.Background(), Config{Endpoint: wsURL}, nil, aiclient.ForAPIKey("dummy-key-r74"), "env", outCh)

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conn, _, err := websocket.Dial(context.Background(), wsURL, nil)
			if err != nil {
				return
			}
			sessionCtx, sessionCancel := context.WithCancel(context.Background())
			bridge.mu.Lock()
			bridge.epoch++
			ep := bridge.epoch
			bridge.conn = conn
			bridge.sessionCtx = sessionCtx
			bridge.sessionCancel = sessionCancel
			bridge.wg.Add(1)
			bridge.mu.Unlock()
			go bridge.readUpstreamLoop(conn, ep, sessionCtx)
			bridge.Stop()
		}()
	}
	wg.Wait()
	bridge.Close()
	outCh.Close()
}

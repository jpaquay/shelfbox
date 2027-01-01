package voice

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/jpaquay/shelfbox/internal/aiclient"
)

func TestVoiceHardenR69_StopIfEpochWithErrorProtectsNewSession(t *testing.T) {
	t.Parallel()

	outCh := newOutChannel(8)
	bridge := newLiveBridge(context.Background(), Config{}, nil, aiclient.ForAPIKey("dummy-key-r69"), "env", outCh)

	sessionCtx, sessionCancel := context.WithCancel(context.Background())
	defer sessionCancel()

	bridge.mu.Lock()
	bridge.epoch = 5
	bridge.sessionCtx = sessionCtx
	bridge.sessionCancel = sessionCancel
	bridge.resumeHandle = "new-session-handle"
	bridge.mu.Unlock()

	stopped := bridge.stopIfEpochWithError(4, "SESSION_LIMIT_REACHED", "limit reached")
	if stopped {
		t.Fatal("expected stopIfEpochWithError to refuse stopping a newer epoch")
	}
	if sessionCtx.Err() != nil {
		t.Fatal("newer session context must not be canceled by stale epoch stop")
	}

	bridge.mu.Lock()
	gotEpoch := bridge.epoch
	gotHandle := bridge.resumeHandle
	bridge.mu.Unlock()
	if gotEpoch != 5 || gotHandle != "new-session-handle" {
		t.Fatalf("newer session state corrupted: epoch=%d handle=%q", gotEpoch, gotHandle)
	}

	outCh.Close()
	if _, ok := outCh.Pop(); ok {
		t.Fatal("stale epoch stop must not emit error or idle status frames")
	}
}

func TestVoiceHardenR69_ReconnectFailureCancelsSessionContext(t *testing.T) {
	t.Parallel()

	outCh := newOutChannel(8)
	cfg := Config{
		Endpoint: "ws://127.0.0.1:1/unreachable",
	}
	bridge := newLiveBridge(context.Background(), cfg, nil, aiclient.ForAPIKey("dummy-key-r69"), "env", outCh)
	bridge.reconnectBackoff = time.Millisecond

	sessionCtx, sessionCancel := context.WithCancel(context.Background())
	bridge.mu.Lock()
	bridge.epoch = 1
	bridge.reconnecting = true
	bridge.sessionCtx = sessionCtx
	bridge.sessionCancel = sessionCancel
	bridge.mu.Unlock()

	bridge.wg.Add(1)
	bridge.reconnectAfterGoAway(sessionCtx, 1, aiclient.ForAPIKey("dummy-key-r69"), "env", DefaultVoice, "collection", "")
	bridge.wg.Wait()
	outCh.Close()

	if sessionCtx.Err() != context.Canceled {
		t.Fatalf("expected failed reconnect to cancel dead session context, got %v", sessionCtx.Err())
	}
	bridge.mu.Lock()
	gotCtx := bridge.sessionCtx
	gotCancel := bridge.sessionCancel
	gotEpoch := bridge.epoch
	bridge.mu.Unlock()
	if gotCtx != nil || gotCancel != nil {
		t.Fatal("expected sessionCtx and sessionCancel to be cleared after failed reconnect")
	}
	if gotEpoch != 2 {
		t.Fatalf("expected epoch to advance to 2 after failed reconnect, got %d", gotEpoch)
	}
}

func TestVoiceHardenR69_HandleWSTeardownCancelsInFlightPing(t *testing.T) {
	t.Parallel()

	svc := NewService(Config{
		ServerTarget: aiclient.ForAPIKey("dummy-key-r69"),
		PingInterval: 15 * time.Millisecond,
		PingTimeout:  5 * time.Second,
	}, nil)

	handlerDone := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(handlerDone)
		svc.HandleWS(w, r)
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	conn, _, err := websocket.Dial(context.Background(), wsURL, nil)
	if err != nil {
		t.Fatalf("dial HandleWS: %v", err)
	}

	// Drain initial STATUS frame without reading further so the server ping blocks awaiting pong.
	_, _, err = conn.Read(context.Background())
	if err != nil {
		t.Fatalf("read initial status: %v", err)
	}

	time.Sleep(45 * time.Millisecond)
	_ = conn.CloseNow()

	select {
	case <-handlerDone:
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("HandleWS teardown stalled waiting for PingTimeout instead of canceling ping context")
	}
}

func TestVoiceHardenR69_ConcurrentEpochStopAndReconnectRace(t *testing.T) {
	t.Parallel()

	outCh := newOutChannel(32)
	bridge := newLiveBridge(context.Background(), Config{
		Endpoint: "ws://127.0.0.1:1/unreachable",
	}, nil, aiclient.ForAPIKey("dummy-key-r69"), "env", outCh)
	bridge.reconnectBackoff = time.Millisecond

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				bridge.mu.Lock()
				ep := bridge.epoch
				bridge.mu.Unlock()
				if (id+j)%3 == 0 {
					bridge.stopIfEpochWithError(ep, "SESSION_LIMIT_REACHED", "limit")
				} else if (id+j)%3 == 1 {
					bridge.triggerGoAwayReconnect(ep, "1s")
				} else {
					bridge.Stop()
				}
			}
		}(i)
	}
	wg.Wait()
	bridge.Close()
	outCh.Close()
}

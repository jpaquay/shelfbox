package voice

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/jpaquay/shelfbox/internal/aiclient"
	"github.com/jpaquay/shelfbox/internal/db"
)

func wsURLFromHTTPR152(raw string) string {
	return "ws" + strings.TrimPrefix(raw, "http")
}

func openVoiceStoreR152(t *testing.T) db.Store {
	t.Helper()
	store, err := db.Open(context.Background(), filepath.Join(t.TempDir(), "voice.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestVoiceStartUserCtxCanceledAfterDialR152(t *testing.T) {
	store := openVoiceStoreR152(t)

	setupDone := make(chan struct{}, 2)
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "bye")
		if _, _, err := conn.Read(r.Context()); err != nil {
			return
		}
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"setupComplete":{}}`))
		setupDone <- struct{}{}
		<-release
	}))
	t.Cleanup(func() {
		close(release)
		upstream.Close()
	})

	// Separate userCtx from startCtx so userCtx cancels while startCtx stays alive.
	userCtx, userCancel := context.WithCancel(context.Background())
	startCtx := context.Background()
	b := newLiveBridge(userCtx, Config{Endpoint: wsURLFromHTTPR152(upstream.URL)}, store, aiclient.ForAPIKey("dummy-voice-key-r152"), "env", newOutChannel(8))

	errCh := make(chan error, 1)
	go func() {
		errCh <- b.Start(startCtx, "Puck", "auto")
	}()
	select {
	case <-setupDone:
		userCancel()
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for setupComplete")
	}
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected Start to fail after userCtx cancellation")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Start to return")
	}
	b.Stop()
	b.wg.Wait()
}

func TestVoiceDialAndSetupHandshakeLimitsAndTokensR152(t *testing.T) {
	store := openVoiceStoreR152(t)

	// Case 1: Server floods non-setupComplete frames exceeding maxSetupHandshakeFrames.
	floodSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "done")
		if _, _, err := conn.Read(r.Context()); err != nil {
			return
		}
		for i := 0; i < maxSetupHandshakeFrames+2; i++ {
			if err := conn.Write(r.Context(), websocket.MessageText, []byte(`{"serverContent":{}}`)); err != nil {
				return
			}
		}
	}))
	t.Cleanup(floodSrv.Close)

	bFlood := newLiveBridge(context.Background(), Config{Endpoint: wsURLFromHTTPR152(floodSrv.URL)}, store, aiclient.ForAPIKey("dummy-voice-key-r152"), "env", newOutChannel(4))
	if conn, err := bFlood.dialAndSetup(context.Background(), aiclient.ForAPIKey("dummy-voice-key-r152"), "Puck", "auto", ""); err == nil || !strings.Contains(err.Error(), "exceeded") {
		if conn != nil {
			_ = conn.Close(websocket.StatusNormalClosure, "unexpected")
		}
		t.Fatalf("expected exceeded handshake frames error, got %v", err)
	}

	// Case 2: Malformed JSON frame before valid setupComplete is ignored cleanly.
	malformedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "done")
		if _, _, err := conn.Read(r.Context()); err != nil {
			return
		}
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{not-json`))
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"setupComplete":{}}`))
		_, _, _ = conn.Read(r.Context())
	}))
	t.Cleanup(malformedSrv.Close)

	bMal := newLiveBridge(context.Background(), Config{Endpoint: wsURLFromHTTPR152(malformedSrv.URL)}, store, aiclient.ForAPIKey("dummy-voice-key-r152"), "env", newOutChannel(4))
	conn, err := bMal.dialAndSetup(context.Background(), aiclient.ForAPIKey("dummy-voice-key-r152"), "Puck", "auto", "")
	if err != nil {
		t.Fatalf("expected setup to tolerate malformed frame before setupComplete, got %v", err)
	}
	_ = conn.Close(websocket.StatusNormalClosure, "ok")

	// Case 3: VertexTokenSource returning CRLF or empty token is rejected.
	for _, badTok := range []string{"   ", "tok\r\ninjected"} {
		bTok := newLiveBridge(context.Background(), Config{
			Endpoint: wsURLFromHTTPR152(malformedSrv.URL),
			VertexTokenSource: func(context.Context) (string, error) {
				return badTok, nil
			},
		}, store, aiclient.ForVertex("proj-r152", "us-central1"), "vertex", newOutChannel(4))
		if c, err := bTok.dialAndSetup(context.Background(), aiclient.ForVertex("proj-r152", "us-central1"), "Puck", "auto", ""); err == nil {
			_ = c.Close(websocket.StatusNormalClosure, "unexpected")
			t.Fatalf("expected invalid vertex token %q to be rejected", badTok)
		}
	}

	// Case 4: Canceled context fails before invoking VertexTokenSource.
	var tokCalls atomic.Int32
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	bCtx := newLiveBridge(context.Background(), Config{
		Endpoint: wsURLFromHTTPR152(malformedSrv.URL),
		VertexTokenSource: func(context.Context) (string, error) {
			tokCalls.Add(1)
			return "dummy-token-r152", nil
		},
	}, store, aiclient.ForVertex("proj-r152", "us-central1"), "vertex", newOutChannel(4))
	if _, err := bCtx.dialAndSetup(canceledCtx, aiclient.ForVertex("proj-r152", "us-central1"), "Puck", "auto", ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if tokCalls.Load() != 0 {
		t.Fatalf("expected 0 VertexTokenSource calls on canceled ctx, got %d", tokCalls.Load())
	}
}

func TestVoiceReconnectDefaultBackoffAndSupersededR152(t *testing.T) {
	store := openVoiceStoreR152(t)

	var attempts atomic.Int32
	ready := make(chan struct{}, 2)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "bye")
		if attempts.Add(1) == 1 {
			// Fail first attempt so attempt 2 triggers defaultReconnectBackoff.
			return
		}
		if _, _, err := conn.Read(r.Context()); err != nil {
			return
		}
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"setupComplete":{}}`))
		ready <- struct{}{}
		<-release
	}))
	t.Cleanup(func() {
		close(release)
		srv.Close()
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tgt := aiclient.ForAPIKey("dummy-voice-key-r152")
	b := newLiveBridge(ctx, Config{Endpoint: wsURLFromHTTPR152(srv.URL)}, store, tgt, "env", newOutChannel(8))
	b.reconnectBackoff = 0 // triggers defaultReconnectBackoff branch

	b.mu.Lock()
	b.reconnecting = true
	expectedEpoch := b.epoch
	b.wg.Add(1)
	b.mu.Unlock()

	go b.reconnectAfterGoAway(ctx, expectedEpoch, tgt, "env", "Puck", "auto", "")

	// Cancel right as second attempt succeeds so reconnect sees ctx.Err() != nil while epoch matches.
	select {
	case <-ready:
		cancel()
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for reconnect setupComplete")
	}
	b.wg.Wait()

	b.mu.Lock()
	stillReconnecting := b.reconnecting
	b.mu.Unlock()
	if stillReconnecting {
		t.Fatal("expected reconnecting=false after canceled reconnect")
	}
	b.Stop()
	b.wg.Wait()
}

func TestVoiceReadUpstreamNilCtxAndToolCapR152(t *testing.T) {
	store := openVoiceStoreR152(t)

	// Build a toolCall payload exceeding maxToolCallsPerMessage.
	calls := make([]map[string]any, maxToolCallsPerMessage+4)
	for i := range calls {
		calls[i] = map[string]any{
			"id":   "fc-" + string(rune('a'+i)),
			"name": "unknown_tool_r152",
			"args": map[string]any{},
		}
	}
	payload, err := json.Marshal(map[string]any{
		"toolCall": map[string]any{
			"functionCalls": calls,
		},
	})
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}

	gotResp := make(chan int, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "bye")
		// Wait for setup payload and respond setupComplete.
		if _, _, err := conn.Read(r.Context()); err != nil {
			return
		}
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"setupComplete":{}}`))
		// Push oversized toolCall burst.
		if err := conn.Write(r.Context(), websocket.MessageText, payload); err != nil {
			return
		}
		_, respRaw, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		var env struct {
			ToolResponse struct {
				FunctionResponses []json.RawMessage `json:"functionResponses"`
			} `json:"toolResponse"`
		}
		if json.Unmarshal(respRaw, &env) == nil {
			gotResp <- len(env.ToolResponse.FunctionResponses)
		}
		_ = conn.Close(websocket.StatusNormalClosure, "done")
	}))
	t.Cleanup(srv.Close)

	tgt := aiclient.ForAPIKey("dummy-voice-key-r152")
	b := newLiveBridge(nil, Config{Endpoint: wsURLFromHTTPR152(srv.URL)}, store, tgt, "env", newOutChannel(8))
	conn, err := b.dialAndSetup(context.Background(), tgt, "Puck", "auto", "")
	if err != nil {
		t.Fatalf("dialAndSetup: %v", err)
	}

	b.mu.Lock()
	b.conn = conn
	b.epoch = 1
	b.wg.Add(1)
	b.mu.Unlock()

	// Passing nil sessionCtx with nil b.userCtx exercises the context.Background() fallback.
	go b.readUpstreamLoop(conn, 1, nil)

	select {
	case n := <-gotResp:
		if n != maxToolCallsPerMessage {
			t.Fatalf("expected tool responses capped at %d, got %d", maxToolCallsPerMessage, n)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for capped toolResponse")
	}
	b.Stop()
	b.wg.Wait()
}

package voice

import (
	"context"
	"encoding/json"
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
	"google.golang.org/genai"
)

func wsURLFromHTTPR149(raw string) string {
	return "ws" + strings.TrimPrefix(raw, "http")
}

func TestVoiceStartCanceledAndSupersededAfterDialR149(t *testing.T) {
	store, err := db.Open(context.Background(), filepath.Join(t.TempDir(), "voice.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	setupSent := make(chan struct{}, 2)
	holdClose := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "bye")
		_, _, err = conn.Read(r.Context())
		if err != nil {
			return
		}
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"setupComplete":{}}`))
		setupSent <- struct{}{}
		readCtx, readCancel := context.WithCancel(r.Context())
		defer readCancel()
		go func() {
			select {
			case <-holdClose:
				readCancel()
			case <-readCtx.Done():
			}
		}()
		for {
			if _, _, err := conn.Read(readCtx); err != nil {
				return
			}
		}
	}))
	t.Cleanup(func() {
		close(holdClose)
		upstream.Close()
	})

	// Case 1: context canceled right after dialAndSetup returns setupComplete.
	ctx, cancel := context.WithCancel(context.Background())
	b1 := newLiveBridge(ctx, Config{Endpoint: wsURLFromHTTPR149(upstream.URL)}, store, aiclient.ForAPIKey("dummy-voice-key-r149"), "env", newOutChannel(8))
	startErrCh := make(chan error, 1)
	go func() {
		startErrCh <- b1.Start(ctx, "Puck", "auto")
	}()
	select {
	case <-setupSent:
		cancel()
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for setupComplete")
	}
	select {
	case <-startErrCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Start to return")
	}
	b1.Stop()

	// Case 2: Stop called while Start is mid-handshake bumps epoch so Start closes stale conn cleanly.
	b2 := newLiveBridge(context.Background(), Config{Endpoint: wsURLFromHTTPR149(upstream.URL)}, store, aiclient.ForAPIKey("dummy-voice-key-r149"), "env", newOutChannel(8))
	done2 := make(chan error, 1)
	go func() {
		done2 <- b2.Start(context.Background(), "Puck", "auto")
	}()
	select {
	case <-setupSent:
		b2.Stop()
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for second setupComplete")
	}
	select {
	case <-done2:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for superseded Start")
	}
}

func TestVoiceDialAndSetupHandshakeEdgesR149(t *testing.T) {
	store, err := db.Open(context.Background(), filepath.Join(t.TempDir(), "voice.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	// 1. Server closes immediately on WS upgrade -> setup write/read fails cleanly.
	closeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		_ = conn.Close(websocket.StatusGoingAway, "immediate close")
	}))
	t.Cleanup(closeSrv.Close)

	bClose := newLiveBridge(context.Background(), Config{Endpoint: wsURLFromHTTPR149(closeSrv.URL)}, store, aiclient.ForAPIKey("dummy-voice-key-r149"), "env", newOutChannel(8))
	if _, err := bClose.dialAndSetup(context.Background(), aiclient.ForAPIKey("dummy-voice-key-r149"), "Puck", "auto", ""); err == nil {
		t.Fatal("expected error when upstream closes immediately")
	}

	// 2. Server sends > maxSetupHandshakeFrames non-setupComplete frames.
	floodSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "bye")
		_, _, err = conn.Read(r.Context())
		if err != nil {
			return
		}
		for i := 0; i <= maxSetupHandshakeFrames+2; i++ {
			if err := conn.Write(r.Context(), websocket.MessageText, []byte(`{"serverContent":{}}`)); err != nil {
				return
			}
		}
	}))
	t.Cleanup(floodSrv.Close)

	bFlood := newLiveBridge(context.Background(), Config{Endpoint: wsURLFromHTTPR149(floodSrv.URL)}, store, aiclient.ForAPIKey("dummy-voice-key-r149"), "env", newOutChannel(8))
	if _, err := bFlood.dialAndSetup(context.Background(), aiclient.ForAPIKey("dummy-voice-key-r149"), "Puck", "auto", ""); err == nil || !strings.Contains(err.Error(), "handshake frames") {
		t.Fatalf("expected handshake frame cap error, got %v", err)
	}

	// 3. Server sends malformed JSON frame then valid setupComplete.
	noiseSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "bye")
		_, _, err = conn.Read(r.Context())
		if err != nil {
			return
		}
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{not-json`))
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"setupComplete":{}}`))
		_, _, _ = conn.Read(r.Context())
	}))
	t.Cleanup(noiseSrv.Close)

	bNoise := newLiveBridge(context.Background(), Config{Endpoint: wsURLFromHTTPR149(noiseSrv.URL)}, store, aiclient.ForAPIKey("dummy-voice-key-r149"), "env", newOutChannel(8))
	conn, err := bNoise.dialAndSetup(context.Background(), aiclient.ForAPIKey("dummy-voice-key-r149"), "Puck", "auto", "")
	if err != nil {
		t.Fatalf("expected malformed frame skipped before setupComplete, got %v", err)
	}
	_ = conn.Close(websocket.StatusNormalClosure, "done")

	// 4. Vertex token with CRLF rejected before dialing.
	bVertex := newLiveBridge(context.Background(), Config{
		Endpoint: wsURLFromHTTPR149(noiseSrv.URL),
		VertexTokenSource: func(context.Context) (string, error) {
			return "bad\r\ntoken", nil
		},
	}, store, aiclient.Target{}, "vertex", newOutChannel(8))
	vt := aiclient.Target{Backend: genai.BackendVertexAI, Project: "dummy-proj", Location: "us-central1"}
	if _, err := bVertex.dialAndSetup(context.Background(), vt, "Puck", "auto", ""); err == nil || !strings.Contains(err.Error(), "invalid token") {
		t.Fatalf("expected invalid token error, got %v", err)
	}
}

func TestVoiceReconnectFailureClosesOldConnAndRevokedR149(t *testing.T) {
	store, err := db.Open(context.Background(), filepath.Join(t.TempDir(), "voice.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	// 1. Failing reconnect with non-nil oldConn closes oldConn, cancels sessionCtx, and invokes OnUpstreamError.
	oldClosed := make(chan struct{}, 1)
	oldSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "bye")
		_, _, _ = conn.Read(r.Context())
		select {
		case oldClosed <- struct{}{}:
		default:
		}
	}))
	t.Cleanup(oldSrv.Close)

	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream down", http.StatusBadGateway)
	}))
	t.Cleanup(failSrv.Close)

	dialCtx, dialCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer dialCancel()
	oldConn, _, err := websocket.Dial(dialCtx, wsURLFromHTTPR149(oldSrv.URL), nil)
	if err != nil {
		t.Fatalf("dial oldSrv: %v", err)
	}

	sessCtx, sessCancel := context.WithCancel(context.Background())
	var onErrCalled atomic.Int32
	target := aiclient.ForAPIKey("dummy-voice-key-r149")
	b := newLiveBridge(context.Background(), Config{
		Endpoint: wsURLFromHTTPR149(failSrv.URL),
		OnUpstreamError: func(context.Context, string, error) {
			onErrCalled.Add(1)
		},
	}, store, target, "env", newOutChannel(8))
	b.conn = oldConn
	b.sessionCtx = sessCtx
	b.sessionCancel = sessCancel
	b.activeTarget = target
	b.reconnecting = true
	b.reconnectBackoff = time.Millisecond
	b.wg.Add(1)
	b.reconnectAfterGoAway(sessCtx, 0, target, "", "Puck", "auto", "handle-1")
	b.wg.Wait()
	if sessCtx.Err() == nil {
		t.Fatal("expected old sessionCtx canceled after failed reconnect")
	}
	if onErrCalled.Load() != 1 {
		t.Fatalf("expected OnUpstreamError called once, got %d", onErrCalled.Load())
	}
	select {
	case <-oldClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("expected oldConn closed after failed reconnect")
	}

	// 2. CheckRevoked triggers SESSION_REVOKED stop during reconnect backoff.
	revokedCtx, revokedCancel := context.WithCancel(context.Background())
	defer revokedCancel()
	var revokedChecks atomic.Int32
	bRev := newLiveBridge(context.Background(), Config{
		Endpoint: wsURLFromHTTPR149(failSrv.URL),
		CheckRevoked: func(context.Context) bool {
			return revokedChecks.Add(1) >= 1
		},
	}, store, target, "env", newOutChannel(8))
	bRev.sessionCtx = revokedCtx
	bRev.sessionCancel = revokedCancel
	bRev.activeTarget = target
	bRev.reconnecting = true
	bRev.reconnectBackoff = time.Millisecond
	bRev.wg.Add(1)
	bRev.reconnectAfterGoAway(revokedCtx, 0, target, "", "Puck", "auto", "handle-2")
	bRev.wg.Wait()
	if revokedChecks.Load() < 1 {
		t.Fatal("expected CheckRevoked invoked during reconnect backoff")
	}
	if revokedCtx.Err() == nil {
		t.Fatal("expected revoked session context canceled")
	}
}

func TestVoiceReadUpstreamToolSemCancelAndResumptionR149(t *testing.T) {
	store, err := db.Open(context.Background(), filepath.Join(t.TempDir(), "voice.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	// Nil conn returns immediately without panic.
	var bNil liveBridge
	bNil.wg.Add(1)
	bNil.readUpstreamLoop(nil, 0, nil)
	bNil.wg.Wait()

	// Upstream sends a sessionResumptionUpdate(newHandle), a toolCall while toolSem is full,
	// and then sessionResumptionUpdate(resumable=false).
	gotAll := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "bye")
		msgs := []map[string]any{
			{
				"sessionResumptionUpdate": map[string]any{
					"resumable": true,
					"newHandle": "resume-token-r149",
				},
			},
			{
				"toolCall": map[string]any{
					"functionCalls": []map[string]any{
						{"id": "fc-1", "name": "search_books", "args": map[string]any{"query": "dune"}},
					},
				},
			},
			{
				"sessionResumptionUpdate": map[string]any{
					"resumable": false,
				},
			},
		}
		for _, m := range msgs {
			raw, _ := json.Marshal(m)
			if err := conn.Write(r.Context(), websocket.MessageText, raw); err != nil {
				return
			}
		}
		<-gotAll
	}))
	t.Cleanup(func() {
		srv.Close()
	})

	dialCtx, dialCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer dialCancel()
	conn, _, err := websocket.Dial(dialCtx, wsURLFromHTTPR149(srv.URL), nil)
	if err != nil {
		t.Fatalf("dial srv: %v", err)
	}

	sessCtx, sessCancel := context.WithCancel(context.Background())
	toolSem := make(chan struct{}, 1)
	toolSem <- struct{}{} // Saturate tool semaphore so toolCall blocks until ctx cancel.

	b := newLiveBridge(context.Background(), Config{}, store, aiclient.Target{}, "", newOutChannel(8))
	b.conn = conn
	b.sessionCtx = sessCtx
	b.sessionCancel = sessCancel
	b.epoch = 1
	b.toolSem = toolSem
	b.wg.Add(1)
	go b.readUpstreamLoop(conn, 1, sessCtx)

	// Wait briefly for the resumption update clearing resumeHandle to be processed.
	time.Sleep(50 * time.Millisecond)
	sessCancel()
	close(gotAll)
	_ = conn.Close(websocket.StatusNormalClosure, "done")
	b.wg.Wait()
	<-toolSem

	b.mu.Lock()
	handle := b.resumeHandle
	b.mu.Unlock()
	if handle != "" {
		t.Fatalf("expected resumeHandle cleared by resumable=false update, got %q", handle)
	}
}

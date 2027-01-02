package voice

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/jpaquay/shelfbox/internal/aiclient"
	"github.com/jpaquay/shelfbox/internal/db"
)

func wsURLFromHTTPR145(raw string) string {
	return "ws" + strings.TrimPrefix(raw, "http")
}

func TestVoiceReserveSessionAndResolveUnconfiguredR145(t *testing.T) {
	// Completely unconfigured service returns empty target and false.
	unconf := NewService(Config{}, nil)
	if target, fromSrv := unconf.resolveTarget(context.Background()); target.IsConfigured() || fromSrv {
		t.Fatalf("expected unconfigured target, got %+v fromSrv=%v", target, fromSrv)
	}

	// ReserveSession returning non-zero status propagates quota error directly.
	svcQuota := NewService(Config{
		ReserveSession: func(context.Context, *http.Request) (string, string, func(), func(), int, string, string) {
			return "", "", nil, nil, http.StatusTooManyRequests, "QUOTA_EXCEEDED", "daily cap reached"
		},
	}, nil)
	_, _, _, _, st, code, msg := svcQuota.reserveTarget(context.Background(), httptest.NewRequest(http.MethodGet, "/ws", nil))
	if st != http.StatusTooManyRequests || code != "QUOTA_EXCEEDED" || msg != "daily cap reached" {
		t.Fatalf("unexpected quota result: st=%d code=%q msg=%q", st, code, msg)
	}

	// ReserveSession returning valid key yields configured target.
	svcOK := NewService(Config{
		ReserveSession: func(context.Context, *http.Request) (string, string, func(), func(), int, string, string) {
			return "dummy-session-key-r145", "byok", func() {}, func() {}, 0, "", ""
		},
	}, nil)
	target, src, _, _, st, _, _ := svcOK.reserveTarget(context.Background(), httptest.NewRequest(http.MethodGet, "/ws", nil))
	if st != 0 || !target.IsConfigured() || src != "byok" {
		t.Fatalf("expected configured target, got st=%d target=%+v src=%q", st, target, src)
	}

	// ReserveSession returning empty key with no ServerTarget calls release and returns 428.
	var released atomic.Bool
	svcEmpty := NewService(Config{
		ReserveSession: func(context.Context, *http.Request) (string, string, func(), func(), int, string, string) {
			return "", "none", nil, func() { released.Store(true) }, 0, "", ""
		},
	}, nil)
	_, _, _, _, st, code, _ = svcEmpty.reserveTarget(context.Background(), httptest.NewRequest(http.MethodGet, "/ws", nil))
	if st != http.StatusPreconditionRequired || code != "GEMINI_KEY_REQUIRED" || !released.Load() {
		t.Fatalf("expected 428 with release called, got st=%d code=%q released=%v", st, code, released.Load())
	}
}

func TestVoiceHandleWSSecondStartReleaseAndUpstreamErrorR145(t *testing.T) {
	// Upstream mock accepts first setup, fails second dial with 502 to trigger OnUpstreamError.
	var upCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if upCalls.Add(1) == 2 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "bye")
		if _, _, err := conn.Read(r.Context()); err != nil {
			return
		}
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"setupComplete":{}}`))
		for {
			if _, _, err := conn.Read(r.Context()); err != nil {
				return
			}
		}
	}))
	defer upstream.Close()

	var reserveCalls atomic.Int32
	var firstReleased atomic.Bool
	var upstreamErrCalls atomic.Int32

	svc := NewService(Config{
		Endpoint: wsURLFromHTTPR145(upstream.URL),
		ReserveTarget: func(context.Context, *http.Request) (aiclient.Target, string, func(), func(), int, string, string) {
			n := reserveCalls.Add(1)
			if n == 1 {
				// Return releaseFn != nil and commitFn == nil so releaseFn stays live across START #1.
				return aiclient.ForAPIKey("dummy-ws-key-r145-1"), "starter", nil, func() {
					firstReleased.Store(true)
				}, 0, "", ""
			}
			return aiclient.ForAPIKey("dummy-ws-key-r145-2"), "starter", nil, func() {}, 0, "", ""
		},
		OnUpstreamError: func(context.Context, string, error) {
			upstreamErrCalls.Add(1)
		},
	}, nil)

	srv := httptest.NewServer(http.HandlerFunc(svc.HandleWS))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, wsURLFromHTTPR145(srv.URL), nil)
	if err != nil {
		t.Fatalf("dial HandleWS: %v", err)
	}
	defer c.Close(websocket.StatusNormalClosure, "done")

	// Send START #1 and wait for "ready".
	if err := c.Write(ctx, websocket.MessageText, []byte(`{"type":"START","voice":"Aoede"}`)); err != nil {
		t.Fatalf("write START #1: %v", err)
	}
	gotReady := false
	for !gotReady {
		_, data, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("read waiting for ready: %v", err)
		}
		if strings.Contains(string(data), "ready") {
			gotReady = true
		}
	}

	// Send START #2: releases #1's reservation, fails upstream dial #2, triggers OnUpstreamError.
	if err := c.Write(ctx, websocket.MessageText, []byte(`{"type":"START","voice":"Aoede"}`)); err != nil {
		t.Fatalf("write START #2: %v", err)
	}
	gotErr := false
	for !gotErr {
		_, data, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("read waiting for error: %v", err)
		}
		if strings.Contains(string(data), `"ERROR"`) {
			gotErr = true
		}
	}
	if !firstReleased.Load() {
		t.Fatalf("expected first reservation releaseFn to be called on second START")
	}
	if upstreamErrCalls.Load() < 1 {
		t.Fatalf("expected OnUpstreamError to be invoked on second START failure")
	}
}

func TestVoiceBridgeStartSupersededAndReconnectCancelR145(t *testing.T) {
	var hookMu sync.Mutex
	var onSetup func()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "bye")
		if _, _, err := conn.Read(r.Context()); err != nil {
			return
		}
		hookMu.Lock()
		fn := onSetup
		hookMu.Unlock()
		if fn != nil {
			fn()
		}
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"setupComplete":{}}`))
		for {
			if _, _, err := conn.Read(r.Context()); err != nil {
				return
			}
		}
	}))
	defer upstream.Close()

	// Start with userCtx == nil and superseded by Stop during dialAndSetup.
	b := newLiveBridge(nil, Config{Endpoint: wsURLFromHTTPR145(upstream.URL)}, nil, aiclient.ForAPIKey("dummy-bridge-key-r145"), "env", newOutChannel(8))
	hookMu.Lock()
	onSetup = func() {
		b.mu.Lock()
		b.epoch++
		b.mu.Unlock()
	}
	hookMu.Unlock()
	if err := b.Start(context.Background(), "Aoede", "collection"); err == nil || !strings.Contains(err.Error(), "superseded") {
		t.Fatalf("expected superseded error from Start, got %v", err)
	}
	b.wg.Wait()

	// reconnectAfterGoAway canceled during backoff exits immediately without hanging.
	failUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer failUpstream.Close()

	ctxCancel, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(25 * time.Millisecond)
		cancel()
	}()
	bBackoff := newLiveBridge(context.Background(), Config{Endpoint: wsURLFromHTTPR145(failUpstream.URL)}, nil, aiclient.ForAPIKey("dummy-backoff-key-r145"), "env", newOutChannel(8))
	bBackoff.reconnectBackoff = 5 * time.Second
	bBackoff.reconnecting = true
	bBackoff.epoch = 1
	bBackoff.wg.Add(1)
	bBackoff.reconnectAfterGoAway(ctxCancel, 1, bBackoff.target, "env", "Aoede", "collection", "resume-handle-r145")
	bBackoff.wg.Wait()

	// reconnectAfterGoAway superseded after dialAndSetup succeeds closes newConn cleanly.
	bSup := newLiveBridge(context.Background(), Config{Endpoint: wsURLFromHTTPR145(upstream.URL)}, nil, aiclient.ForAPIKey("dummy-sup-key-r145"), "env", newOutChannel(8))
	bSup.reconnectBackoff = 0
	bSup.reconnecting = true
	bSup.epoch = 2
	hookMu.Lock()
	onSetup = func() {
		bSup.mu.Lock()
		bSup.epoch++
		bSup.mu.Unlock()
	}
	hookMu.Unlock()
	bSup.wg.Add(1)
	bSup.reconnectAfterGoAway(context.Background(), 2, bSup.target, "env", "Aoede", "collection", "")
	bSup.wg.Wait()

	// dialAndSetup error when upstream closes immediately on setup Write.
	dropSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		_ = conn.Close(websocket.StatusInternalError, "drop")
	}))
	defer dropSrv.Close()
	bDrop := newLiveBridge(context.Background(), Config{Endpoint: wsURLFromHTTPR145(dropSrv.URL)}, nil, aiclient.ForAPIKey("dummy-drop-key-r145"), "env", newOutChannel(8))
	if _, err := bDrop.dialAndSetup(context.Background(), aiclient.ForAPIKey("dummy-drop-key-r145"), "Aoede", "collection", ""); err == nil {
		t.Fatalf("expected error from dialAndSetup on immediate upstream close")
	}
}

func TestVoiceReadUpstreamToolSupersededAndOpenItemR145(t *testing.T) {
	sqlDB, err := db.Open(context.Background(), filepath.Join(t.TempDir(), "voice_r145.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer sqlDB.Close()

	// open_item with existing item_id returns item details and UI_ACTION.
	created, err := sqlDB.CreateItem(context.Background(), db.ItemInput{
		Title:         "Direct Lookup Book",
		SeriesName:    "Lookup Series",
		ReadingStatus: "unread",
	})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}
	resOpen, actOpen := ExecuteTool(context.Background(), sqlDB, "open_item", map[string]any{"item_id": created.ID})
	if found, _ := resOpen["found"].(bool); !found {
		t.Fatalf("expected found=true from open_item, got %+v", resOpen)
	}
	if actOpen == nil || actOpen.Action != "open_item" {
		t.Fatalf("expected open_item UI action, got %+v", actOpen)
	}

	// readUpstreamLoop with nil ctx processes toolCall and skips remaining calls if superseded.
	toolSent := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "bye")
		msg := map[string]any{
			"toolCall": map[string]any{
				"functionCalls": []map[string]any{
					{"id": "fc-1", "name": "open_item", "args": map[string]any{"item_id": created.ID}},
					{"id": "fc-2", "name": "open_item", "args": map[string]any{"item_id": created.ID}},
				},
			},
		}
		raw, _ := json.Marshal(msg)
		_ = conn.Write(r.Context(), websocket.MessageText, raw)
		close(toolSent)
		time.Sleep(150 * time.Millisecond)
	}))
	defer upstream.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	clientConn, _, err := websocket.Dial(ctx, wsURLFromHTTPR145(upstream.URL), nil)
	if err != nil {
		t.Fatalf("dial upstream: %v", err)
	}
	defer clientConn.Close(websocket.StatusNormalClosure, "done")

	bridge := newLiveBridge(context.Background(), Config{}, sqlDB, aiclient.ForAPIKey("dummy-tool-key-r145"), "env", newOutChannel(16))
	bridge.conn = clientConn
	bridge.epoch = 1
	bridge.wg.Add(1)
	var nilCtx context.Context
	go bridge.readUpstreamLoop(clientConn, 1, nilCtx)
	<-toolSent
	// Immediately supersede epoch so in-flight tool batch aborts cleanly under -race.
	bridge.mu.Lock()
	bridge.epoch = 2
	bridge.mu.Unlock()
	bridge.wg.Wait()
}

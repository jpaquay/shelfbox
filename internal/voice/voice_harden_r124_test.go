package voice

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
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

func wsURLFromHTTPR124(raw string) string {
	return "ws" + strings.TrimPrefix(raw, "http")
}

func TestVoiceEndToEndLoopbackWSAndToolCallR124(t *testing.T) {
	ctx := db.WithUserID(context.Background(), db.DefaultUserID)
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "voice_r124.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	var sawAudio, sawText, sawContext, sawAudioEnd, sawToolResp atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		// Read setup frame.
		if _, _, err := conn.Read(r.Context()); err != nil {
			return
		}
		// Send malformed frame before setupComplete to exercise handshake skip.
		_ = conn.Write(r.Context(), websocket.MessageText, []byte("{bad"))
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"setupComplete":{}}`))

		// Push resumption updates, server content, and a toolCall.
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"sessionResumptionUpdate":{"newHandle":"bad\nctrl"}}`))
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"sessionResumptionUpdate":{"newHandle":"handle-r124"}}`))
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"sessionResumptionUpdate":{"resumable":false}}`))
		pcmB64 := base64.StdEncoding.EncodeToString([]byte{1, 2, 3, 4})
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"serverContent":{"interrupted":true,"modelTurn":{"parts":[{"inlineData":{"mimeType":"audio/pcm","data":"`+pcmB64+`"}}]},"inputTranscription":{"text":"hello"},"outputTranscription":{"text":"hi"},"turnComplete":true}}`))
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"toolCall":{"functionCalls":[{"id":"c1","name":"navigate_to","args":{"page":"series","series_id":"s-1"}}]}}`))

		for {
			_, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			s := string(data)
			if strings.Contains(s, `"audio"`) {
				sawAudio.Store(true)
			}
			if strings.Contains(s, `"text":"ping"`) {
				sawText.Store(true)
			}
			if strings.Contains(s, `"clientContent"`) {
				sawContext.Store(true)
			}
			if strings.Contains(s, `"audioStreamEnd"`) {
				sawAudioEnd.Store(true)
			}
			if strings.Contains(s, `"toolResponse"`) {
				sawToolResp.Store(true)
			}
		}
	}))
	defer upstream.Close()

	var reserveCount, commitCount, releaseCount atomic.Int32
	svc := NewService(Config{
		Endpoint:     wsURLFromHTTPR124(upstream.URL),
		PingInterval: 50 * time.Millisecond,
		PingTimeout:  100 * time.Millisecond,
		IdleTimeout:  5 * time.Second,
		ReserveTarget: func(context.Context, *http.Request) (aiclient.Target, string, func(), func(), int, string, string) {
			n := reserveCount.Add(1)
			if n == 2 {
				return aiclient.Target{}, "", nil, nil, http.StatusTooManyRequests, "VOICE_QUOTA_EXCEEDED", "limit hit"
			}
			return aiclient.ForAPIKey("dummy-key-r124"), "settings",
				func() { commitCount.Add(1) },
				func() { releaseCount.Add(1) },
				0, "", ""
		},
	}, store)

	srv := httptest.NewServer(http.HandlerFunc(svc.HandleWS))
	defer srv.Close()

	cCtx, cCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cCancel()
	clientConn, _, err := websocket.Dial(cCtx, wsURLFromHTTPR124(srv.URL), nil)
	if err != nil {
		t.Fatalf("websocket.Dial: %v", err)
	}
	defer clientConn.Close(websocket.StatusNormalClosure, "")

	_ = clientConn.Write(cCtx, websocket.MessageText, []byte("not-json"))
	_ = clientConn.Write(cCtx, websocket.MessageText, []byte(`{"type":"PING"}`))
	_ = clientConn.Write(cCtx, websocket.MessageText, []byte(`{"type":"START","voice":"Aoede","route":"#/collection"}`))

	var (
		gotReady       bool
		gotPong        bool
		gotUIAction    bool
		gotQuotaErr    bool
		gotBinaryAudio bool
	)
	sentCommands := false
	for i := 0; i < 40; i++ {
		mt, raw, err := clientConn.Read(cCtx)
		if err != nil {
			t.Fatalf("clientConn.Read failed: %v", err)
		}
		if mt == websocket.MessageBinary && len(raw) == 4 {
			gotBinaryAudio = true
			continue
		}
		var msg map[string]any
		_ = json.Unmarshal(raw, &msg)
		switch msg["type"] {
		case "PONG":
			gotPong = true
		case "UI_ACTION":
			gotUIAction = true
		case "ERROR":
			if msg["code"] == "VOICE_QUOTA_EXCEEDED" {
				gotQuotaErr = true
			}
		case "STATUS":
			if msg["state"] == "ready" && !sentCommands {
				gotReady = true
				sentCommands = true
				_ = clientConn.Write(cCtx, websocket.MessageBinary, []byte{9, 8, 7, 6})
				_ = clientConn.Write(cCtx, websocket.MessageText, []byte(`{"type":"TEXT","text":"ping"}`))
				_ = clientConn.Write(cCtx, websocket.MessageText, []byte(`{"type":"UI_CONTEXT","text":"viewing series"}`))
				_ = clientConn.Write(cCtx, websocket.MessageText, []byte(`{"type":"AUDIO_END"}`))
			}
		}
		if gotReady && gotPong && gotUIAction && gotBinaryAudio {
			break
		}
	}
	if !gotReady || !gotPong || !gotUIAction || !gotBinaryAudio {
		t.Fatalf("missing expected WS events: ready=%v pong=%v ui=%v audio=%v", gotReady, gotPong, gotUIAction, gotBinaryAudio)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if commitCount.Load() >= 1 && sawAudio.Load() && sawText.Load() && sawContext.Load() && sawAudioEnd.Load() && sawToolResp.Load() {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if commitCount.Load() != 1 {
		t.Fatalf("expected commitCount=1, got %d", commitCount.Load())
	}
	if !sawAudio.Load() || !sawText.Load() || !sawContext.Load() || !sawAudioEnd.Load() || !sawToolResp.Load() {
		t.Fatalf("upstream missing frames: audio=%v text=%v ctx=%v end=%v tool=%v",
			sawAudio.Load(), sawText.Load(), sawContext.Load(), sawAudioEnd.Load(), sawToolResp.Load())
	}
	// Phase 2: subsequent START triggers quota denial branch after upstream frames settle.
	_ = clientConn.Write(cCtx, websocket.MessageText, []byte(`{"type":"START","voice":"Puck"}`))
	_ = clientConn.Write(cCtx, websocket.MessageText, []byte(`{"type":"STOP"}`))
	for i := 0; i < 20 && !gotQuotaErr; i++ {
		mt, raw, err := clientConn.Read(cCtx)
		if err != nil {
			t.Fatalf("clientConn.Read (phase 2) failed: %v", err)
		}
		if mt != websocket.MessageText {
			continue
		}
		var msg map[string]any
		_ = json.Unmarshal(raw, &msg)
		if msg["type"] == "ERROR" && msg["code"] == "VOICE_QUOTA_EXCEEDED" {
			gotQuotaErr = true
		}
	}
	if !gotQuotaErr {
		t.Fatalf("missing expected VOICE_QUOTA_EXCEEDED error in phase 2")
	}
}

func TestVoiceDialSetupGoAwayReconnectAndLimitsR124(t *testing.T) {
	t.Parallel()

	// Handshake frame cap exceeded.
	spamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		_, _, _ = conn.Read(r.Context())
		for i := 0; i < maxSetupHandshakeFrames+2; i++ {
			_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"serverContent":{}}`))
		}
	}))
	defer spamSrv.Close()

	outCh := newOutChannel(16)
	bridge := newLiveBridge(context.Background(), Config{Endpoint: wsURLFromHTTPR124(spamSrv.URL)}, nil, aiclient.ForAPIKey("dummy-key-r124"), "settings", outCh)
	bridge.reconnectBackoff = time.Millisecond
	if _, err := bridge.dialAndSetup(context.Background(), aiclient.ForAPIKey("dummy-key-r124"), "Puck", "", ""); err == nil {
		t.Fatal("expected exceeded handshake frames error")
	}
	if _, err := bridge.dialAndSetup(context.Background(), aiclient.ForAPIKey("bad\nkey"), "Puck", "", ""); err == nil {
		t.Fatal("expected CRLF api key rejection")
	}

	// Vertex token rejection (CRLF / error).
	vTarget := aiclient.ForVertex("proj-1", "us-central1")
	vBridge := newLiveBridge(context.Background(), Config{
		Endpoint: wsURLFromHTTPR124(spamSrv.URL),
		VertexTokenSource: func(context.Context) (string, error) {
			return "bad\rtok", nil
		},
	}, nil, vTarget, "vertex", outCh)
	if _, err := vBridge.dialAndSetup(context.Background(), vTarget, "Puck", "", ""); err == nil {
		t.Fatal("expected CRLF vertex token rejection")
	}
	vBridgeErr := newLiveBridge(context.Background(), Config{
		Endpoint: wsURLFromHTTPR124(spamSrv.URL),
		VertexTokenSource: func(context.Context) (string, error) {
			return "", errors.New("token failure")
		},
	}, nil, vTarget, "vertex", outCh)
	if _, err := vBridgeErr.dialAndSetup(context.Background(), vTarget, "Puck", "", ""); err == nil {
		t.Fatal("expected vertex token source error")
	}

	// reconnectAfterGoAway branches: revoked, unconfigured, settings->server fallback, maxGoAwayReconnects.
	revOut := newOutChannel(8)
	revBridge := newLiveBridge(context.Background(), Config{
		CheckRevoked: func(context.Context) bool { return true },
	}, nil, aiclient.ForAPIKey("dummy-k1"), "settings", revOut)
	revBridge.wg.Add(1)
	revBridge.reconnectAfterGoAway(context.Background(), 0, aiclient.ForAPIKey("dummy-k1"), "settings", "Puck", "", "h1")
	if !drainContainsR124(revOut, "SESSION_REVOKED") {
		t.Fatal("expected SESSION_REVOKED during reconnect")
	}

	unconfOut := newOutChannel(8)
	unconfBridge := newLiveBridge(context.Background(), Config{}, nil, aiclient.ForAPIKey("dummy-k1"), "settings", unconfOut)
	unconfBridge.resolveTarget = func(context.Context) (aiclient.Target, bool) { return aiclient.Target{}, false }
	unconfBridge.wg.Add(1)
	unconfBridge.reconnectAfterGoAway(context.Background(), 0, aiclient.ForAPIKey("dummy-k1"), "settings", "Puck", "", "h1")
	if !drainContainsR124(unconfOut, "GEMINI_KEY_REQUIRED") {
		t.Fatal("expected GEMINI_KEY_REQUIRED during reconnect")
	}

	fbOut := newOutChannel(8)
	fbBridge := newLiveBridge(context.Background(), Config{}, nil, aiclient.ForAPIKey("dummy-k1"), "settings", fbOut)
	fbBridge.resolveTarget = func(context.Context) (aiclient.Target, bool) { return aiclient.ForAPIKey("dummy-srv"), true }
	fbBridge.wg.Add(1)
	fbBridge.reconnectAfterGoAway(context.Background(), 0, aiclient.ForAPIKey("dummy-k1"), "settings", "Puck", "", "h1")
	if !drainContainsR124(fbOut, "USER_KEY_INVALID") {
		t.Fatal("expected USER_KEY_INVALID when BYOK falls back to server")
	}

	limOut := newOutChannel(8)
	limBridge := newLiveBridge(context.Background(), Config{}, nil, aiclient.ForAPIKey("dummy-k1"), "settings", limOut)
	limBridge.goAwayReconnects = maxGoAwayReconnects
	limBridge.triggerGoAwayReconnect(0, "1s")
	if !drainContainsR124(limOut, "SESSION_LIMIT_REACHED") {
		t.Fatal("expected SESSION_LIMIT_REACHED after maxGoAwayReconnects")
	}
}

func drainContainsR124(q *outChannel, needle string) bool {
	q.Close()
	for {
		f, ok := q.Pop()
		if !ok {
			return false
		}
		if strings.Contains(string(f.data), needle) {
			return true
		}
	}
}

func TestVoiceExecuteToolEdgesAndConcurrentRaceR124(t *testing.T) {
	ctx := db.WithUserID(context.Background(), db.DefaultUserID)
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "voice_tools_r124.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	_, _ = store.CreateLocation(ctx, "Room A", "", "")
	_, _ = store.CreateLocation(ctx, "Room B", "", "")
	it1, _ := store.CreateItem(ctx, db.ItemInput{Title: "Alpha", SeriesName: "SAGA", VolumeNumber: "1", ReadingStatus: "unread"})
	_, _ = store.CreateItem(ctx, db.ItemInput{Title: "Alpha One", SeriesName: "SAGA", VolumeNumber: "3", ReadingStatus: "unread"})

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if res, _ := ExecuteTool(canceled, store, "get_library_stats", nil); res["error"] == nil {
		t.Fatal("expected canceled error")
	}
	if res, _ := ExecuteTool(nil, nil, "get_library_stats", nil); res["error"] == nil {
		t.Fatal("expected nil store error")
	}
	if res, ui := ExecuteTool(nil, store, "navigate_to", map[string]any{"page": "series", "series_id": ".."}); ui == nil || res["navigated_to"] != "#/series" {
		t.Fatalf("expected .. series_id stripped, got (%v, %+v)", res, ui)
	}
	if res, _ := ExecuteTool(ctx, store, "search_collection", map[string]any{"location_name": "Room"}); res["ambiguous"] != true {
		t.Fatalf("expected ambiguous partial location, got %v", res)
	}
	if res, _ := ExecuteTool(ctx, store, "search_collection", map[string]any{"location_name": "\u0301"}); res["total"] != 0 {
		t.Fatalf("expected diacritic-only location total=0, got %v", res)
	}
	if res, ui := ExecuteTool(ctx, store, "search_collection", map[string]any{"loaned": false}); ui == nil || res["total"] == nil {
		t.Fatalf("expected loaned=false filter success, got (%v, %+v)", res, ui)
	}
	if res, _ := ExecuteTool(ctx, store, "open_item", map[string]any{"item_id": strings.Repeat("x", maxToolIDLen+1)}); res["found"] != false {
		t.Fatalf("expected oversized item_id rejected, got %v", res)
	}
	if res, _ := ExecuteTool(ctx, store, "open_item", map[string]any{"item_id": "missing"}); res["found"] != false {
		t.Fatalf("expected missing item_id not found, got %v", res)
	}
	if res, _ := ExecuteTool(ctx, store, "open_item", nil); res["error"] == nil {
		t.Fatal("expected error when both item_id and title_query missing")
	}
	if res, ui := ExecuteTool(ctx, store, "open_item", map[string]any{"title_query": "Alpha"}); ui == nil || res["id"] != it1.ID {
		t.Fatalf("expected unique exact match for Alpha, got (%v, %+v)", res, ui)
	}
	if res, _ := ExecuteTool(ctx, store, "get_series_gaps", map[string]any{"series_name": "\u0301"}); res["count"] != 0 {
		t.Fatalf("expected diacritic-only series count=0, got %v", res)
	}
	if res, ui := ExecuteTool(ctx, store, "list_locations", map[string]any{"navigate": true}); ui == nil || res["count"] != 2 {
		t.Fatalf("expected 2 locations with navigate UI action, got (%v, %+v)", res, ui)
	}
	if res, _ := ExecuteTool(ctx, store, "set_theme", map[string]any{"theme": "neon"}); res["theme"] != "toggle" {
		t.Fatalf("expected unknown theme fallback to toggle, got %v", res)
	}
	if res, ui := ExecuteTool(ctx, store, "open_quick_add", map[string]any{"title": "New Book", "isbn": "9780306406157"}); ui == nil || res["opened"] != true {
		t.Fatalf("expected open_quick_add success, got (%v, %+v)", res, ui)
	}
	if res, _ := ExecuteTool(ctx, store, "update_reading_status", map[string]any{"reading_status": "invalid"}); res["error"] == nil {
		t.Fatal("expected invalid reading_status error")
	}
	if res, _ := ExecuteTool(ctx, store, "update_reading_status", map[string]any{"item_id": strings.Repeat("x", maxToolIDLen+1), "reading_status": "read"}); res["updated"] != false {
		t.Fatalf("expected oversized item_id rejected on update, got %v", res)
	}
	if res, _ := ExecuteTool(ctx, store, "update_reading_status", map[string]any{"item_id": "missing", "reading_status": "read"}); res["updated"] != false {
		t.Fatalf("expected missing item_id false on update, got %v", res)
	}
	if res, _ := ExecuteTool(ctx, store, "unknown_tool", nil); res["error"] == nil {
		t.Fatal("expected unknown tool error")
	}

	// Concurrent ExecuteTool + outChannel shedding/abort under -race.
	ch := newOutChannel(4)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			_, _ = ExecuteTool(ctx, store, "get_library_stats", nil)
			ch.Send(outFrame{msgType: websocket.MessageBinary, data: []byte{byte(n)}})
			ch.Send(outFrame{msgType: websocket.MessageText, data: []byte(`{"type":"PING"}`), priority: true})
		}(i)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 8; i++ {
			_, _ = ch.Pop()
		}
	}()
	wg.Wait()
	ch.Abort()
	if _, ok := ch.Pop(); ok {
		t.Fatal("expected Pop after Abort to return false")
	}
}

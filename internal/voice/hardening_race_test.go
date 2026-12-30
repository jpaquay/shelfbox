package voice

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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

func TestVoiceOriginDuplicateHeaderAndTruncateControls(t *testing.T) {
	svc := NewService(Config{
		AllowedOriginPatterns: []string{"books.example.com"},
	}, nil)

	req := httptest.NewRequest(http.MethodGet, "https://books.example.com/ws/voice", nil)
	req.Host = "books.example.com"
	req.Header.Add("Origin", "https://books.example.com")
	req.Header.Add("Origin", "https://evil.example.com")
	req.Header.Set("X-Forwarded-Proto", "https")
	if svc.isTrustedWSOrigin(req) {
		t.Fatal("expected duplicate Origin headers to be rejected")
	}

	got := truncateVoiceText("hello\x00\x07\x1bworld\x7f\xff!", 10)
	if strings.ContainsAny(got, "\x00\x07\x1b\x7f") {
		t.Fatalf("expected control chars stripped, got %q", got)
	}
	if got != "helloworld" {
		t.Fatalf("expected %q, got %q", "helloworld", got)
	}
}

func TestVoiceHandleWSOversizedAndMalformedFramesRace(t *testing.T) {
	ctx := db.WithUserID(context.Background(), db.DefaultUserID)
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "ws_bounds.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	svc := NewService(Config{
		Model: DefaultModel,
		ResolveTarget: func(context.Context) (aiclient.Target, bool) {
			return aiclient.ForAPIKey("AIzaSyTestKey1234567890123456789012345"), true
		},
		MaxConnsPerUser: 4,
		PingInterval:    20 * time.Millisecond,
		PingTimeout:     50 * time.Millisecond,
	}, store)

	srv := httptest.NewServer(http.HandlerFunc(svc.HandleWS))
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	// Malformed JSON frames followed by valid PING must stay alive and respond PONG.
	dialCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(dialCtx, wsURL, nil)
	if err != nil {
		t.Fatalf("websocket.Dial: %v", err)
	}
	defer conn.CloseNow()

	// Drain initial STATUS idle.
	if _, _, err := conn.Read(dialCtx); err != nil {
		t.Fatalf("read initial status: %v", err)
	}
	if err := conn.Write(dialCtx, websocket.MessageText, []byte("{bad-json")); err != nil {
		t.Fatalf("write malformed json: %v", err)
	}
	if err := conn.Write(dialCtx, websocket.MessageText, []byte(`{"type":"PING"}`)); err != nil {
		t.Fatalf("write PING: %v", err)
	}
	_, raw, err := conn.Read(dialCtx)
	if err != nil || !strings.Contains(string(raw), `"PONG"`) {
		t.Fatalf("expected PONG after malformed JSON, got raw=%q err=%v", string(raw), err)
	}

	// Oversized client binary frame (> maxClientWSFrameBytes) must be rejected/closed.
	oversized := bytes.Repeat([]byte{0x42}, maxClientWSFrameBytes+1024)
	_ = conn.Write(dialCtx, websocket.MessageBinary, oversized)
	if _, _, err := conn.Read(dialCtx); err == nil {
		t.Fatal("expected server to close connection after oversized WebSocket frame")
	}
}

func TestVoiceDialAndSetupFrameCapAndVertexCRLFToken(t *testing.T) {
	// 1. Vertex token containing CRLF must be rejected before dialing.
	vertexTarget := aiclient.ForVertex("proj-123", "us-central1")
	bridgeCRLF := newLiveBridge(context.Background(), Config{
		Model: DefaultModel,
		VertexTokenSource: func(context.Context) (string, error) {
			return "tok\r\nX-Injected: evil", nil
		},
	}, nil, vertexTarget, "vertex", newOutChannel(8))
	if _, err := bridgeCRLF.dialAndSetup(context.Background(), vertexTarget, DefaultVoice, "collection", ""); err == nil || !strings.Contains(err.Error(), "invalid token") {
		t.Fatalf("expected invalid token error for CRLF vertex token, got %v", err)
	}

	// 2. Setup handshake exceeding maxSetupHandshakeFrames of malformed JSON fails cleanly.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		if _, _, err := c.Read(ctx); err != nil {
			return
		}
		for i := 0; i < maxSetupHandshakeFrames+5; i++ {
			if err := c.Write(ctx, websocket.MessageText, []byte("not-json")); err != nil {
				return
			}
		}
	}))
	defer upstream.Close()
	upURL := "ws" + strings.TrimPrefix(upstream.URL, "http")

	target := aiclient.ForAPIKey("AIzaSyTestKey1234567890123456789012345")
	bridgeCap := newLiveBridge(context.Background(), Config{
		Model:    DefaultModel,
		Endpoint: upURL,
	}, nil, target, "env", newOutChannel(8))
	if _, err := bridgeCap.dialAndSetup(context.Background(), target, DefaultVoice, "collection", ""); err == nil || !strings.Contains(err.Error(), "handshake frames") {
		t.Fatalf("expected handshake frame cap error, got %v", err)
	}
}

func TestVoiceResumeHandleValidationAndToolCallCapRace(t *testing.T) {
	if isValidResumeHandle("") || isValidResumeHandle("bad\nhandle") || isValidResumeHandle(strings.Repeat("a", maxResumeHandleLen+1)) {
		t.Fatal("expected invalid resume handles to be rejected")
	}
	if !isValidResumeHandle("valid-handle_123") {
		t.Fatal("expected valid resume handle to be accepted")
	}

	ctx := db.WithUserID(context.Background(), db.DefaultUserID)
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "tool_cap.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	var toolRespCount atomic.Int32
	done := make(chan struct{}, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		uCtx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		if _, _, err := c.Read(uCtx); err != nil {
			return
		}
		if err := c.Write(uCtx, websocket.MessageText, []byte(`{"setupComplete":{}}`)); err != nil {
			return
		}
		// Send invalid resume handles that must be ignored, plus > maxToolCallsPerMessage calls.
		_ = c.Write(uCtx, websocket.MessageText, []byte(`{"sessionResumptionUpdate":{"newHandle":"bad\r\nhandle"}}`))
		calls := make([]map[string]any, maxToolCallsPerMessage+10)
		for i := range calls {
			calls[i] = map[string]any{
				"id":   fmt.Sprintf("call-%d", i),
				"name": "get_library_stats",
				"args": map[string]any{},
			}
		}
		raw, _ := json.Marshal(map[string]any{"toolCall": map[string]any{"functionCalls": calls}})
		if err := c.Write(uCtx, websocket.MessageText, raw); err != nil {
			return
		}
		_, respRaw, err := c.Read(uCtx)
		if err != nil {
			return
		}
		var decoded struct {
			ToolResponse struct {
				FunctionResponses []json.RawMessage `json:"functionResponses"`
			} `json:"toolResponse"`
		}
		if json.Unmarshal(respRaw, &decoded) == nil {
			toolRespCount.Store(int32(len(decoded.ToolResponse.FunctionResponses)))
		}
		select {
		case done <- struct{}{}:
		default:
		}
	}))
	defer upstream.Close()
	upURL := "ws" + strings.TrimPrefix(upstream.URL, "http")

	out := newOutChannel(64)
	bridge := newLiveBridge(ctx, Config{Model: DefaultModel, Endpoint: upURL}, store, aiclient.ForAPIKey("AIzaSyTestKey1234567890123456789012345"), "env", out)
	if err := bridge.Start(ctx, DefaultVoice, "collection"); err != nil {
		t.Fatalf("bridge.Start: %v", err)
	}
	defer bridge.Close()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for toolResponse")
	}
	if got := int(toolRespCount.Load()); got != maxToolCallsPerMessage {
		t.Fatalf("expected %d capped tool responses, got %d", maxToolCallsPerMessage, got)
	}
	bridge.mu.Lock()
	rh := bridge.resumeHandle
	bridge.mu.Unlock()
	if rh != "" {
		t.Fatalf("expected invalid CRLF resumeHandle to be ignored, got %q", rh)
	}

	// Concurrent SendAudio/SendText/Stop/Close race check.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			_ = bridge.SendAudio(ctx, []byte{byte(id), 1, 2, 3})
			_ = bridge.SendText(ctx, "hello")
			_ = bridge.SendContext(ctx, "ctx")
			if id == 0 {
				bridge.Stop()
			}
		}(i)
	}
	wg.Wait()
}

func TestExecuteToolCancellationAndArgSanitization(t *testing.T) {
	ctx := db.WithUserID(context.Background(), db.DefaultUserID)
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "tools_harden.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	res, ui := ExecuteTool(canceled, store, "get_library_stats", nil)
	if res["error"] != "request canceled" || ui != nil {
		t.Fatalf("expected canceled error, got res=%+v ui=%+v", res, ui)
	}

	// Oversized/control-char open_quick_add args are sanitized & bounded.
	_, ui = ExecuteTool(ctx, store, "open_quick_add", map[string]any{
		"title": strings.Repeat("A", maxToolMetaRunes+50) + "\x00\x1b",
	})
	if ui == nil {
		t.Fatal("expected UIAction for open_quick_add")
	}
	title, _ := ui.Payload["title"].(string)
	if strings.ContainsAny(title, "\x00\x1b") || len(title) > maxToolMetaRunes+3 {
		t.Fatalf("expected sanitized/bounded title, got len=%d", len(title))
	}

	// Oversized series_id in navigate_to is bounded.
	res, ui = ExecuteTool(ctx, store, "navigate_to", map[string]any{
		"page":      "series",
		"series_id": strings.Repeat("s", maxToolIDLen+40),
	})
	sid, _ := ui.Payload["series_id"].(string)
	if len(sid) != maxToolIDLen {
		t.Fatalf("expected series_id capped to %d, got %d (res=%+v)", maxToolIDLen, len(sid), res)
	}

	// Unknown location/item errors sanitize & bound echoed input.
	res, _ = ExecuteTool(ctx, store, "search_collection", map[string]any{
		"location_name": strings.Repeat("z", 200) + "\x00\x1b",
	})
	msg, _ := res["message"].(string)
	if strings.ContainsAny(msg, "\x00\x1b") || len(msg) > 150 {
		t.Fatalf("expected bounded sanitized location message, got %q", msg)
	}
}

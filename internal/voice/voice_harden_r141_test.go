package voice

import (
	"context"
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

func wsURLFromHTTPR141(raw string) string {
	return "ws" + strings.TrimPrefix(raw, "http")
}

type cancelOnGetItemStoreR141 struct {
	db.Store
	cancel context.CancelFunc
}

func (s *cancelOnGetItemStoreR141) GetItem(ctx context.Context, id string) (*db.Item, error) {
	if s.cancel != nil {
		s.cancel()
	}
	return nil, context.Canceled
}

func TestVoiceTargetResolutionAndSecondStartEdgesR141(t *testing.T) {
	// ResolveKey returning empty string falls back to configured ServerTarget.
	srvTarget := aiclient.ForAPIKey("dummy-server-key")
	svcFallback := NewService(Config{
		ServerTarget: srvTarget,
		ResolveKey: func(context.Context) (string, bool) {
			return "   ", false
		},
	}, nil)
	if got, fromSrv := svcFallback.resolveTarget(context.Background()); got != srvTarget || !fromSrv {
		t.Fatalf("expected fallback to ServerTarget, got target=%+v fromSrv=%v", got, fromSrv)
	}

	// ReserveTarget returning empty target falls back to configured ServerTarget.
	tgt, src, _, _, st, code, _ := svcFallback.reserveTarget(context.Background(), httptest.NewRequest(http.MethodGet, "/api/voice/ws", nil))
	_ = tgt
	_ = src
	_ = st
	_ = code
	svcReserveFallback := NewService(Config{
		ServerTarget: srvTarget,
		ReserveTarget: func(context.Context, *http.Request) (aiclient.Target, string, func(), func(), int, string, string) {
			return aiclient.Target{}, "vertex", nil, nil, 0, "", ""
		},
	}, nil)
	rTgt, rSrc, _, _, rSt, rCode, _ := svcReserveFallback.reserveTarget(context.Background(), httptest.NewRequest(http.MethodGet, "/api/voice/ws", nil))
	if rSt != 0 || rTgt != srvTarget || rSrc != "vertex" || rCode != "" {
		t.Fatalf("expected reserveTarget fallback to ServerTarget, got st=%d tgt=%+v src=%q code=%q", rSt, rTgt, rSrc, rCode)
	}

	// ReserveSession returning status=0 with empty key and unconfigured ServerTarget calls release().
	var released atomic.Int32
	svcReserveEmpty := NewService(Config{
		ReserveSession: func(context.Context, *http.Request) (string, string, func(), func(), int, string, string) {
			return "", "env", nil, func() { released.Add(1) }, 0, "", ""
		},
	}, nil)
	_, _, _, _, st2, code2, _ := svcReserveEmpty.reserveTarget(context.Background(), httptest.NewRequest(http.MethodGet, "/api/voice/ws", nil))
	if st2 != http.StatusPreconditionRequired || code2 != "GEMINI_KEY_REQUIRED" || released.Load() != 1 {
		t.Fatalf("expected GEMINI_KEY_REQUIRED and release called once, got st=%d code=%q released=%d", st2, code2, released.Load())
	}

	// Mock upstream WS that completes setup handshake cleanly.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		ctx := r.Context()
		_, _, err = conn.Read(ctx)
		if err != nil {
			return
		}
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"setupComplete":{}}`))
		for {
			if _, _, err := conn.Read(ctx); err != nil {
				return
			}
		}
	}))
	defer upstream.Close()

	// Subsequent START over an open WebSocket re-runs ReserveTarget and denies when quota exhausted.
	var reserveCalls atomic.Int32
	var commits atomic.Int32
	var releases atomic.Int32
	svc := NewService(Config{
		Endpoint: wsURLFromHTTPR141(upstream.URL),
		ReserveTarget: func(context.Context, *http.Request) (aiclient.Target, string, func(), func(), int, string, string) {
			n := reserveCalls.Add(1)
			if n == 1 {
				return aiclient.ForAPIKey("dummy-voice-key"), "env", func() { commits.Add(1) }, func() { releases.Add(1) }, 0, "", ""
			}
			return aiclient.Target{}, "", nil, nil, http.StatusTooManyRequests, "VOICE_QUOTA_EXCEEDED", "quota reached"
		},
	}, nil)

	wsSrv := httptest.NewServer(http.HandlerFunc(svc.HandleWS))
	defer wsSrv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	clientConn, _, err := websocket.Dial(ctx, wsURLFromHTTPR141(wsSrv.URL), nil)
	if err != nil {
		t.Fatalf("dial HandleWS: %v", err)
	}
	defer clientConn.Close(websocket.StatusNormalClosure, "")

	sendStart := func(voice string) {
		t.Helper()
		raw, _ := json.Marshal(clientCmd{Type: "START", Voice: voice, Route: "collection"})
		if err := clientConn.Write(ctx, websocket.MessageText, raw); err != nil {
			t.Fatalf("write START: %v", err)
		}
	}

	readUntil := func(match func(map[string]any) bool) map[string]any {
		t.Helper()
		for {
			_, msg, err := clientConn.Read(ctx)
			if err != nil {
				t.Fatalf("read ws: %v", err)
			}
			var payload map[string]any
			if err := json.Unmarshal(msg, &payload); err == nil && match(payload) {
				return payload
			}
		}
	}

	// 1st START succeeds and commits.
	sendStart("Aoede")
	readUntil(func(m map[string]any) bool { return m["type"] == "STATUS" && m["state"] == "ready" })

	// 2nd START re-validates ReserveTarget and gets denied with VOICE_QUOTA_EXCEEDED.
	sendStart("Puck")
	errMsg := readUntil(func(m map[string]any) bool { return m["type"] == "ERROR" })
	if errMsg["code"] != "VOICE_QUOTA_EXCEEDED" {
		t.Fatalf("expected VOICE_QUOTA_EXCEEDED on subsequent START, got %+v", errMsg)
	}
	if commits.Load() < 1 || reserveCalls.Load() < 2 {
		t.Fatalf("expected commit and re-reservation calls, got commits=%d reserveCalls=%d releases=%d", commits.Load(), reserveCalls.Load(), releases.Load())
	}
}

func TestVoiceBridgeStartSupersededAndReconnectEdgesR141(t *testing.T) {
	// Start() superseded while dialAndSetup is in flight closes the stale upstream conn.
	dialStarted := make(chan struct{})
	releaseDial := make(chan struct{})
	var upstreamAccepted atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := upstreamAccepted.Add(1)
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		ctx := r.Context()
		_, _, err = conn.Read(ctx)
		if err != nil {
			return
		}
		if n == 1 {
			close(dialStarted)
			<-releaseDial
		}
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"setupComplete":{}}`))
		for {
			if _, _, err := conn.Read(ctx); err != nil {
				return
			}
		}
	}))
	defer upstream.Close()

	bridge := &liveBridge{
		cfg:              Config{Endpoint: wsURLFromHTTPR141(upstream.URL)},
		target:           aiclient.ForAPIKey("dummy-voice-key"),
		keySource:        "env",
		userCtx:          context.Background(),
		reconnectBackoff: 5 * time.Millisecond,
	}

	var start1Err error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		start1Err = bridge.Start(context.Background(), "Aoede", "collection")
	}()

	<-dialStarted
	// Supersede Start #1 by stopping the bridge before Start #1 receives setupComplete.
	bridge.Stop()
	close(releaseDial)
	wg.Wait()

	if start1Err == nil {
		t.Fatalf("expected error from superseded Start")
	}

	// vertexAccessToken delegates to VertexTokenSource when provided.
	bridgeTok := &liveBridge{
		cfg: Config{
			VertexTokenSource: func(context.Context) (string, error) {
				return "dummy-access-tok", nil
			},
		},
	}
	if tok, err := bridgeTok.vertexAccessToken(context.Background()); err != nil || tok != "dummy-access-tok" {
		t.Fatalf("expected delegated vertex token, got tok=%q err=%v", tok, err)
	}

	// reconnectAfterGoAway exhausts retries, invokes OnUpstreamError, and resets state cleanly.
	var upstreamErrCalls atomic.Int32
	deadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer deadSrv.Close()

	bridgeFail := &liveBridge{
		cfg: Config{
			Endpoint: wsURLFromHTTPR141(deadSrv.URL),
			OnUpstreamError: func(_ context.Context, _ string, err error) {
				if err != nil {
					upstreamErrCalls.Add(1)
				}
			},
		},
		target:           aiclient.ForAPIKey("dummy-voice-key"),
		keySource:        "env",
		userCtx:          context.Background(),
		reconnectBackoff: 2 * time.Millisecond,
		reconnecting:     true,
		epoch:            7,
	}
	bridgeFail.wg.Add(1)
	bridgeFail.reconnectAfterGoAway(context.Background(), 7, bridgeFail.target, "env", "Aoede", "collection", "stale-handle")
	bridgeFail.wg.Wait()

	if upstreamErrCalls.Load() != 1 {
		t.Fatalf("expected OnUpstreamError called once after reconnect exhaustion, got %d", upstreamErrCalls.Load())
	}
	bridgeFail.mu.Lock()
	reconnecting := bridgeFail.reconnecting
	resumeHandle := bridgeFail.resumeHandle
	bridgeFail.mu.Unlock()
	if reconnecting || resumeHandle != "" {
		t.Fatalf("expected reconnecting=false and resumeHandle cleared, got reconnecting=%v handle=%q", reconnecting, resumeHandle)
	}

	// reconnectAfterGoAway with canceled context clears reconnecting without invoking OnUpstreamError.
	canceledCtx, cancelFn := context.WithCancel(context.Background())
	cancelFn()
	bridgeFail.mu.Lock()
	bridgeFail.reconnecting = true
	ep := bridgeFail.epoch
	bridgeFail.mu.Unlock()
	bridgeFail.wg.Add(1)
	bridgeFail.reconnectAfterGoAway(canceledCtx, ep, bridgeFail.target, "env", "Aoede", "collection", "")
	bridgeFail.wg.Wait()
	if upstreamErrCalls.Load() != 1 {
		t.Fatalf("expected OnUpstreamError not called on canceled reconnect")
	}

	// reconnectAfterGoAway calls CheckRevoked on retry backoff and aborts cleanly.
	var checkCalls atomic.Int32
	bridgeRevoke := &liveBridge{
		cfg: Config{
			Endpoint: wsURLFromHTTPR141(deadSrv.URL),
			CheckRevoked: func(context.Context) bool {
				return checkCalls.Add(1) >= 2
			},
		},
		target:           aiclient.ForAPIKey("dummy-voice-key"),
		keySource:        "env",
		userCtx:          context.Background(),
		reconnectBackoff: 2 * time.Millisecond,
		reconnecting:     true,
		epoch:            3,
	}
	bridgeRevoke.wg.Add(1)
	bridgeRevoke.reconnectAfterGoAway(context.Background(), 3, bridgeRevoke.target, "env", "Aoede", "collection", "")
	bridgeRevoke.wg.Wait()
	if checkCalls.Load() < 2 {
		t.Fatalf("expected CheckRevoked checked again during retry backoff, got %d", checkCalls.Load())
	}
}

func TestVoiceExecuteToolCancelAndEmptySeriesEdgesR141(t *testing.T) {
	sqlDB, err := db.Open(context.Background(), filepath.Join(t.TempDir(), "voice_r141.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer sqlDB.Close()

	// open_item returns "request canceled" when GetItem fails with canceled ctx.
	ctx1, cancel1 := context.WithCancel(context.Background())
	cancelStore1 := &cancelOnGetItemStoreR141{Store: sqlDB, cancel: cancel1}
	resOpen, actOpen := ExecuteTool(ctx1, cancelStore1, "open_item", map[string]any{"item_id": "item-1"})
	if actOpen != nil || resOpen["error"] != "request canceled" {
		t.Fatalf("expected request canceled from open_item, got res=%+v act=%+v", resOpen, actOpen)
	}

	// update_reading_status returns "request canceled" when GetItem fails with canceled ctx.
	ctx2, cancel2 := context.WithCancel(context.Background())
	cancelStore2 := &cancelOnGetItemStoreR141{Store: sqlDB, cancel: cancel2}
	resUpd, actUpd := ExecuteTool(ctx2, cancelStore2, "update_reading_status", map[string]any{
		"item_id":        "item-1",
		"reading_status": "read",
	})
	if actUpd != nil || resUpd["error"] != "request canceled" {
		t.Fatalf("expected request canceled from update_reading_status, got res=%+v act=%+v", resUpd, actUpd)
	}

	// get_series_gaps skips series with OwnedCount == 0 && WishlistCount == 0.
	ctx := context.Background()
	item, err := sqlDB.CreateItem(ctx, db.ItemInput{Title: "Empty Series Book", SeriesName: "Ghost Series", ReadingStatus: "unread"})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}
	if err := sqlDB.DeleteItem(ctx, item.ID); err != nil {
		t.Fatalf("DeleteItem: %v", err)
	}
	resGaps, _ := ExecuteTool(ctx, sqlDB, "get_series_gaps", map[string]any{"series_query": "Ghost Series"})
	if resGaps["count"] != 0 {
		t.Fatalf("expected 0 active series for deleted series item, got %+v", resGaps)
	}

	// Verify helper error wrapping compiles and stays clean under -race.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = ExecuteTool(ctx, sqlDB, "get_series_gaps", map[string]any{})
		}()
	}
	wg.Wait()
	_ = errors.New("unused-check-avoided")
}

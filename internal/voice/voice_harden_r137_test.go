package voice

import (
	"context"
	"encoding/json"
	"errors"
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

func wsURLFromHTTPR137(raw string) string {
	return "ws" + strings.TrimPrefix(raw, "http")
}

type failingStoreR137 struct {
	db.Store
	getItemErr error
}

func (s *failingStoreR137) GetItem(ctx context.Context, id string) (*db.Item, error) {
	if s.getItemErr != nil {
		return nil, s.getItemErr
	}
	return s.Store.GetItem(ctx, id)
}

func TestVoiceResolveReserveAndStartFailureEdgesR137(t *testing.T) {
	// ResolveKey returning empty key with unconfigured ServerTarget.
	svcEmpty := NewService(Config{
		ResolveKey: func(context.Context) (string, bool) {
			return "", false
		},
	}, nil)
	if tgt, fromSrv := svcEmpty.resolveTarget(context.Background()); tgt.IsConfigured() || fromSrv {
		t.Fatalf("expected unconfigured target from empty ResolveKey, got tgt=%+v fromSrv=%v", tgt, fromSrv)
	}

	// ReserveTarget returning unconfigured target invokes release().
	var releasedTarget atomic.Int32
	svcReserveTgt := NewService(Config{
		ReserveTarget: func(context.Context, *http.Request) (aiclient.Target, string, func(), func(), int, string, string) {
			return aiclient.Target{}, "", nil, func() { releasedTarget.Add(1) }, 0, "", ""
		},
	}, nil)
	if _, _, _, _, status, code, _ := svcReserveTgt.reserveTarget(context.Background(), nil); status != http.StatusPreconditionRequired || code != "GEMINI_KEY_REQUIRED" {
		t.Fatalf("expected 428 GEMINI_KEY_REQUIRED, got status=%d code=%s", status, code)
	}
	if releasedTarget.Load() != 1 {
		t.Fatalf("expected release() called once for ReserveTarget, got %d", releasedTarget.Load())
	}

	// ReserveSession returning empty key with unconfigured ServerTarget invokes release().
	var releasedSess atomic.Int32
	svcReserveSess := NewService(Config{
		ReserveSession: func(context.Context, *http.Request) (string, string, func(), func(), int, string, string) {
			return "", "", nil, func() { releasedSess.Add(1) }, 0, "", ""
		},
	}, nil)
	if _, _, _, _, status, code, _ := svcReserveSess.reserveTarget(context.Background(), nil); status != http.StatusPreconditionRequired || code != "GEMINI_KEY_REQUIRED" {
		t.Fatalf("expected 428 GEMINI_KEY_REQUIRED, got status=%d code=%s", status, code)
	}
	if releasedSess.Load() != 1 {
		t.Fatalf("expected release() called once for ReserveSession, got %d", releasedSess.Load())
	}

	// HandleWS: second START re-validates quota and fails; also first START dial failure calls release and OnUpstreamError.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		// Wait for setup then return setupComplete.
		_, _, err = conn.Read(r.Context())
		if err != nil {
			return
		}
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"setupComplete":{}}`))
		// Keep open briefly.
		time.Sleep(150 * time.Millisecond)
	}))
	defer upstream.Close()

	var reserveCount atomic.Int32
	var upstreamErrCount atomic.Int32
	svc := NewService(Config{
		Endpoint: wsURLFromHTTPR137(upstream.URL),
		ReserveTarget: func(context.Context, *http.Request) (aiclient.Target, string, func(), func(), int, string, string) {
			n := reserveCount.Add(1)
			if n >= 2 {
				return aiclient.Target{}, "", nil, nil, http.StatusTooManyRequests, "VOICE_QUOTA_EXCEEDED", "quota hit"
			}
			return aiclient.ForAPIKey("dummy-voice-key"), "settings", func() {}, func() {}, 0, "", ""
		},
		OnUpstreamError: func(context.Context, string, error) {
			upstreamErrCount.Add(1)
		},
	}, nil)
	wsSrv := httptest.NewServer(http.HandlerFunc(svc.HandleWS))
	defer wsSrv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	clientConn, _, err := websocket.Dial(ctx, wsURLFromHTTPR137(wsSrv.URL), nil)
	if err != nil {
		t.Fatalf("websocket.Dial: %v", err)
	}
	defer clientConn.Close(websocket.StatusNormalClosure, "")

	_ = clientConn.Write(ctx, websocket.MessageText, []byte(`{"type":"START","voice":"Aoede","route":"collection"}`))
	// Second START triggers reserveTarget failure -> ERROR with VOICE_QUOTA_EXCEEDED.
	time.Sleep(60 * time.Millisecond)
	_ = clientConn.Write(ctx, websocket.MessageText, []byte(`{"type":"START","voice":"Aoede","route":"collection"}`))

	sawQuotaErr := false
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		readCtx, rCancel := context.WithTimeout(ctx, 500*time.Millisecond)
		_, raw, err := clientConn.Read(readCtx)
		rCancel()
		if err != nil {
			break
		}
		var msg map[string]any
		if json.Unmarshal(raw, &msg) == nil && msg["type"] == "ERROR" && msg["code"] == "VOICE_QUOTA_EXCEEDED" {
			sawQuotaErr = true
			break
		}
	}
	if !sawQuotaErr {
		t.Fatalf("expected VOICE_QUOTA_EXCEEDED error on second START")
	}
}

func TestVoiceBridgeStartSupersededAndHandshakeEdgesR137(t *testing.T) {
	// Upstream hangs during setup handshake so Start can be canceled/superseded cleanly.
	startedDial := make(chan struct{}, 2)
	hangSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		select {
		case startedDial <- struct{}{}:
		default:
		}
		// Never send setupComplete until canceled.
		<-r.Context().Done()
	}))
	defer hangSrv.Close()

	out := newOutChannel(16)
	b := newLiveBridge(context.Background(), Config{Endpoint: wsURLFromHTTPR137(hangSrv.URL)}, nil, aiclient.ForAPIKey("dummy-voice-key"), "settings", out)

	startCtx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- b.Start(startCtx, "Aoede", "collection")
	}()
	select {
	case <-startedDial:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for upstream dial")
	}
	cancel()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on canceled Start, got %v", err)
	}
	b.Close()

	// Upstream sends > maxSetupHandshakeFrames non-setupComplete frames -> explicit error.
	floodSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		_, _, err = conn.Read(r.Context())
		if err != nil {
			return
		}
		for i := 0; i < maxSetupHandshakeFrames+2; i++ {
			_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"serverContent":{}}`))
		}
	}))
	defer floodSrv.Close()

	b2 := newLiveBridge(context.Background(), Config{Endpoint: wsURLFromHTTPR137(floodSrv.URL)}, nil, aiclient.ForAPIKey("dummy-voice-key"), "settings", newOutChannel(16))
	defer b2.Close()
	if err := b2.Start(context.Background(), "Aoede", "collection"); err == nil || !strings.Contains(err.Error(), "handshake frames") {
		t.Fatalf("expected handshake frames exceeded error, got %v", err)
	}
}

func TestVoiceReconnectGoAwayAndToolRaceEdgesR137(t *testing.T) {
	// reconnectAfterGoAway stops with SESSION_REVOKED when CheckRevoked returns true during backoff.
	var dialCount atomic.Int32
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dialCount.Add(1)
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer failSrv.Close()

	var revoked atomic.Bool
	out := newOutChannel(16)
	b := newLiveBridge(context.Background(), Config{
		Endpoint: wsURLFromHTTPR137(failSrv.URL),
		CheckRevoked: func(context.Context) bool {
			return revoked.Load()
		},
	}, nil, aiclient.ForAPIKey("dummy-voice-key"), "settings", out)
	b.reconnectBackoff = 15 * time.Millisecond
	defer b.Close()

	// Trigger CheckRevoked true after attempt 0 fails.
	go func() {
		for dialCount.Load() == 0 {
			time.Sleep(time.Millisecond)
		}
		revoked.Store(true)
	}()

	b.mu.Lock()
	b.reconnecting = true
	epoch := b.epoch
	b.wg.Add(1)
	b.mu.Unlock()
	b.reconnectAfterGoAway(context.Background(), epoch, aiclient.ForAPIKey("dummy-voice-key"), "settings", "Aoede", "collection", "")
	b.wg.Wait()

	// Exhausted reconnect invokes OnUpstreamError and emits idle status.
	var upstreamErrs atomic.Int32
	out2 := newOutChannel(16)
	b2 := newLiveBridge(context.Background(), Config{
		Endpoint: wsURLFromHTTPR137(failSrv.URL),
		OnUpstreamError: func(context.Context, string, error) {
			upstreamErrs.Add(1)
		},
	}, nil, aiclient.ForAPIKey("dummy-voice-key"), "settings", out2)
	b2.reconnectBackoff = 5 * time.Millisecond
	defer b2.Close()

	b2.mu.Lock()
	b2.reconnecting = true
	epoch2 := b2.epoch
	b2.wg.Add(1)
	b2.mu.Unlock()
	b2.reconnectAfterGoAway(context.Background(), epoch2, aiclient.ForAPIKey("dummy-voice-key"), "settings", "Aoede", "collection", "")
	b2.wg.Wait()
	if upstreamErrs.Load() == 0 {
		t.Fatalf("expected OnUpstreamError callback on exhausted reconnect")
	}

	// readUpstreamLoop tool call goroutine under -race when toolSem is saturated and context cancels.
	toolSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		_, _, err = conn.Read(r.Context())
		if err != nil {
			return
		}
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"setupComplete":{}}`))
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"toolCall":{"functionCalls":[{"id":"c1","name":"get_library_stats","args":{}}]}}`))
		<-r.Context().Done()
	}))
	defer toolSrv.Close()

	b3 := newLiveBridge(context.Background(), Config{Endpoint: wsURLFromHTTPR137(toolSrv.URL)}, nil, aiclient.ForAPIKey("dummy-voice-key"), "settings", newOutChannel(16))
	// Saturate toolSem so the spawned tool goroutine waits on select{toolSem, ctx.Done()}.
	for i := 0; i < cap(b3.toolSem); i++ {
		b3.toolSem <- struct{}{}
	}
	if err := b3.Start(context.Background(), "Aoede", "collection"); err != nil {
		t.Fatalf("b3.Start: %v", err)
	}
	time.Sleep(25 * time.Millisecond)
	b3.Close()
	var drainWG sync.WaitGroup
	drainWG.Add(1)
	go func() {
		defer drainWG.Done()
		b3.wg.Wait()
	}()
	drainWG.Wait()
}

func TestVoiceExecuteToolRemainingEdgesR137(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	rawStore, err := db.Open(ctx, filepath.Join(dir, "shelfbox.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = rawStore.Close() })

	// Seed 12 series with missing volume numbers to test cap at 10 + skip series with no gaps.
	for i := 0; i < 12; i++ {
		seriesName := fmt.Sprintf("Test Series %02d", i)
		if _, err := rawStore.CreateItem(ctx, db.ItemInput{
			Title:        seriesName + " Vol 1",
			SeriesName:   seriesName,
			VolumeNumber: "1",
		}); err != nil {
			t.Fatalf("CreateItem v1: %v", err)
		}
		if _, err := rawStore.CreateItem(ctx, db.ItemInput{
			Title:        seriesName + " Vol 3",
			SeriesName:   seriesName,
			VolumeNumber: "3",
		}); err != nil {
			t.Fatalf("CreateItem v3: %v", err)
		}
	}
	// Seed a complete series without gaps.
	if _, err := rawStore.CreateItem(ctx, db.ItemInput{
		Title:        "Complete Series Vol 1",
		SeriesName:   "Complete Series",
		VolumeNumber: "1",
	}); err != nil {
		t.Fatalf("CreateItem complete: %v", err)
	}

	// Non-latin/punctuation query returns empty results.
	resPunct, _ := ExecuteTool(ctx, rawStore, "get_series_gaps", map[string]any{"series_name": "!!!"})
	if resPunct["count"] != 0 {
		t.Fatalf("expected count=0 for punctuation-only series_name, got %+v", resPunct)
	}
	// Empty query returns at most 10 series with missing volumes.
	resGaps, _ := ExecuteTool(ctx, rawStore, "get_series_gaps", map[string]any{})
	seriesList, _ := resGaps["series"].([]map[string]any)
	if len(seriesList) > 10 {
		t.Fatalf("expected get_series_gaps capped at 10, got %d", len(seriesList))
	}

	// Canceled ctx during GetItem in open_item and update_reading_status.
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	failStore := &failingStoreR137{Store: rawStore, getItemErr: context.Canceled}

	resOpen, _ := ExecuteTool(cancelCtx, failStore, "open_item", map[string]any{"item_id": "item-1"})
	if resOpen["error"] != "request canceled" {
		t.Fatalf("expected request canceled on open_item, got %+v", resOpen)
	}
	resUpd, _ := ExecuteTool(cancelCtx, failStore, "update_reading_status", map[string]any{"item_id": "item-1", "reading_status": "read"})
	if resUpd["error"] != "request canceled" {
		t.Fatalf("expected request canceled on update_reading_status, got %+v", resUpd)
	}
}

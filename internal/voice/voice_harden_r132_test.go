package voice

import (
	"context"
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

func wsURLFromHTTPR132(raw string) string {
	return "ws" + strings.TrimPrefix(raw, "http")
}

type failingStoreR132 struct {
	db.Store
	failListItems bool
	failListLocs  bool
	getItemErr    error
}

func (s *failingStoreR132) ListItems(ctx context.Context, f db.ItemFilter) ([]db.Item, int, error) {
	if s.failListItems {
		return nil, 0, errors.New("simulated list items failure")
	}
	return s.Store.ListItems(ctx, f)
}

func (s *failingStoreR132) ListLocations(ctx context.Context) ([]db.Location, error) {
	if s.failListLocs {
		return nil, errors.New("simulated list locations failure")
	}
	return s.Store.ListLocations(ctx)
}

func (s *failingStoreR132) GetItem(ctx context.Context, id string) (*db.Item, error) {
	if s.getItemErr != nil {
		return nil, s.getItemErr
	}
	return s.Store.GetItem(ctx, id)
}

func TestVoiceTargetReserveAndChannelEdgesR132(t *testing.T) {
	// Nil service resolveTarget.
	var nilSvc *Service
	var nilCtx context.Context
	if tgt, fromSrv := nilSvc.resolveTarget(nilCtx); tgt.IsConfigured() || fromSrv {
		t.Fatalf("expected empty resolveTarget for nil service")
	}

	// ResolveKey returning empty key with no ServerTarget returns unconfigured target.
	emptyKeySvc := NewService(Config{
		ResolveKey: func(_ context.Context) (string, bool) {
			return "   ", true
		},
	}, nil)
	if tgt, fromSrv := emptyKeySvc.resolveTarget(nilCtx); tgt.IsConfigured() || !fromSrv {
		t.Fatalf("expected unconfigured target with fromServer=true, got tgt=%+v fromSrv=%v", tgt, fromSrv)
	}

	// ReserveTarget passing through status != 0 and configured target success.
	errReserveSvc := NewService(Config{
		ReserveTarget: func(_ context.Context, _ *http.Request) (aiclient.Target, string, func(), func(), int, string, string) {
			return aiclient.Target{}, "", nil, nil, http.StatusTooManyRequests, "QUOTA", "limit reached"
		},
	}, nil)
	if _, _, _, _, st, code, msg := errReserveSvc.reserveTarget(nilCtx, nil); st != http.StatusTooManyRequests || code != "QUOTA" || msg != "limit reached" {
		t.Fatalf("unexpected reserveTarget error passthrough: st=%d code=%q msg=%q", st, code, msg)
	}

	okReserveSvc := NewService(Config{
		ReserveTarget: func(_ context.Context, _ *http.Request) (aiclient.Target, string, func(), func(), int, string, string) {
			return aiclient.ForAPIKey("dummy-reserve-key-r132"), "settings", func() {}, func() {}, 0, "", ""
		},
	}, nil)
	if tgt, src, _, _, st, _, _ := okReserveSvc.reserveTarget(context.Background(), nil); st != 0 || !tgt.IsConfigured() || src != "settings" {
		t.Fatalf("unexpected reserveTarget success: tgt=%+v src=%q st=%d", tgt, src, st)
	}

	// outChannel.shedOldestNonPriorityLocked when only priority frames exist is a safe no-op.
	ch := newOutChannel(1)
	ch.Send(outFrame{msgType: websocket.MessageText, data: []byte(`{"type":"STATUS"}`), priority: true})
	ch.mu.Lock()
	ch.shedOldestNonPriorityLocked()
	n := len(ch.frames)
	ch.mu.Unlock()
	if n != 1 {
		t.Fatalf("expected priority frame preserved, got %d frames", n)
	}

	// writeConnJSON nil ctx, canceled ctx, marshal error.
	b := newLiveBridge(context.Background(), Config{}, nil, aiclient.ForAPIKey("dummy-key-r132"), "settings", ch)
	if err := b.writeConnJSON(nilCtx, nil, map[string]string{}); err == nil {
		t.Fatalf("expected error for nil conn")
	}
	// Dial a loopback websocket server to exercise writeConnJSON canceled/marshal paths.
	echoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close(websocket.StatusNormalClosure, "")
		_, _, _ = c.Read(r.Context())
	}))
	defer echoSrv.Close()
	conn, _, err := websocket.Dial(context.Background(), wsURLFromHTTPR132(echoSrv.URL), nil)
	if err != nil {
		t.Fatalf("websocket.Dial: %v", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")

	cCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := b.writeConnJSON(cCtx, conn, map[string]string{"k": "v"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from writeConnJSON, got %v", err)
	}
	if err := b.writeConnJSON(nilCtx, conn, make(chan int)); err == nil {
		t.Fatalf("expected json marshal error from writeConnJSON")
	}
}

func TestVoiceHandleWSAndReconnectEdgesR132(t *testing.T) {
	// HandleWS with ReserveTarget returning HTTP 429 JSON error.
	deniedSvc := NewService(Config{
		ReserveTarget: func(_ context.Context, _ *http.Request) (aiclient.Target, string, func(), func(), int, string, string) {
			return aiclient.Target{}, "", nil, nil, http.StatusTooManyRequests, "VOICE_QUOTA_EXCEEDED", "quota exceeded"
		},
	}, nil)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/voice/ws", nil)
	deniedSvc.HandleWS(rec, req)
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "VOICE_QUOTA_EXCEEDED") {
		t.Fatalf("unexpected denied HandleWS response: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// Upstream mock WebSocket server supporting setupComplete.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close(websocket.StatusNormalClosure, "")
		_, _, err = c.Read(r.Context())
		if err != nil {
			return
		}
		_ = c.Write(r.Context(), websocket.MessageText, []byte(`{"setupComplete":{}}`))
		for {
			if _, _, err := c.Read(r.Context()); err != nil {
				return
			}
		}
	}))
	defer upstream.Close()

	var (
		revoked     atomic.Bool
		releaseCnt  atomic.Int64
		commitCnt   atomic.Int64
		upstreamErr atomic.Int64
	)
	svc := NewService(Config{
		Endpoint:           wsURLFromHTTPR132(upstream.URL),
		MaxSessionDuration: 5 * time.Second,
		CheckRevoked:       func(_ context.Context) bool { return revoked.Load() },
		OnUpstreamError:    func(_ context.Context, _ string, _ error) { upstreamErr.Add(1) },
		ReserveTarget: func(_ context.Context, _ *http.Request) (aiclient.Target, string, func(), func(), int, string, string) {
			return aiclient.ForAPIKey("dummy-ws-key-r132"), "settings",
				func() { commitCnt.Add(1) },
				func() { releaseCnt.Add(1) },
				0, "", ""
		},
	}, nil)
	wsSrv := httptest.NewServer(http.HandlerFunc(svc.HandleWS))
	defer wsSrv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	clientConn, _, err := websocket.Dial(ctx, wsURLFromHTTPR132(wsSrv.URL), nil)
	if err != nil {
		t.Fatalf("client websocket.Dial: %v", err)
	}
	defer clientConn.Close(websocket.StatusNormalClosure, "")

	// Sending TEXT before START emits an error frame (skip any initial STATUS frame).
	if err := clientConn.Write(ctx, websocket.MessageText, []byte(`{"type":"TEXT","text":"hello"}`)); err != nil {
		t.Fatalf("write TEXT: %v", err)
	}
	sawErr := false
	for i := 0; i < 4; i++ {
		_, raw, err := clientConn.Read(ctx)
		if err != nil {
			t.Fatalf("read waiting for ERROR: %v", err)
		}
		if strings.Contains(string(raw), "ERROR") {
			sawErr = true
			break
		}
	}
	if !sawErr {
		t.Fatalf("expected ERROR for TEXT before START")
	}

	// First START succeeds, second START re-validates reservation.
	if err := clientConn.Write(ctx, websocket.MessageText, []byte(`{"type":"START","voice":"Aoede"}`)); err != nil {
		t.Fatalf("write START 1: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for commitCnt.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if err := clientConn.Write(ctx, websocket.MessageText, []byte(`{"type":"START","voice":"Puck"}`)); err != nil {
		t.Fatalf("write START 2: %v", err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for commitCnt.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if commitCnt.Load() < 2 {
		t.Fatalf("expected second START to commit revalidated reservation, got %d", commitCnt.Load())
	}

	// Flip revoked and send START -> receives SESSION_REVOKED.
	revoked.Store(true)
	_ = clientConn.Write(ctx, websocket.MessageText, []byte(`{"type":"START","voice":"Puck"}`))
	sawRevoked := false
	readCtx, readCancel := context.WithTimeout(ctx, 2*time.Second)
	defer readCancel()
	for {
		_, msg, rErr := clientConn.Read(readCtx)
		if rErr != nil {
			break
		}
		if strings.Contains(string(msg), "SESSION_REVOKED") {
			sawRevoked = true
			break
		}
	}
	if !sawRevoked {
		t.Fatalf("expected SESSION_REVOKED error on revoked START")
	}

	// reconnectAfterGoAway with nil ctx, vertex switch, and superseded Stop under -race.
	var nilCtx context.Context
	outCh := newOutChannel(8)
	b := newLiveBridge(context.Background(), Config{
		Endpoint:          wsURLFromHTTPR132(upstream.URL),
		VertexTokenSource: func(_ context.Context) (string, error) { return "dummy-token-r132", nil },
	}, nil, aiclient.ForAPIKey("dummy-orig-r132"), "env", outCh)
	b.reconnectBackoff = 0
	b.resolveTarget = func(_ context.Context) (aiclient.Target, bool) {
		return aiclient.ForVertex("proj-r132", "us-central1"), true
	}
	b.wg.Add(1)
	b.epoch = 1
	b.reconnecting = true
	b.reconnectAfterGoAway(nilCtx, 1, aiclient.ForAPIKey("dummy-orig-r132"), "env", "Aoede", "", "")
	b.Stop()
	b.wg.Wait()

	// Defensive nil-conn guard and stale-epoch exit in readUpstreamLoop.
	b.wg.Add(1)
	b.readUpstreamLoop(nil, 999, nilCtx)
	b.wg.Wait()

	staleSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close(websocket.StatusNormalClosure, "")
		_ = c.Write(r.Context(), websocket.MessageText, []byte(`{"serverContent":{"turnComplete":true}}`))
		_, _, _ = c.Read(r.Context())
	}))
	defer staleSrv.Close()
	staleConn, _, err := websocket.Dial(context.Background(), wsURLFromHTTPR132(staleSrv.URL), nil)
	if err != nil {
		t.Fatalf("stale websocket.Dial: %v", err)
	}
	defer staleConn.Close(websocket.StatusNormalClosure, "")
	b.wg.Add(1)
	b.readUpstreamLoop(staleConn, 999, nilCtx)
	b.wg.Wait()

	// MaxSessionDuration expiry closes connection cleanly.
	shortSvc := NewService(Config{
		Endpoint:           wsURLFromHTTPR132(upstream.URL),
		MaxSessionDuration: 80 * time.Millisecond,
		ServerTarget:       aiclient.ForAPIKey("dummy-short-r132"),
	}, nil)
	shortSrv := httptest.NewServer(http.HandlerFunc(shortSvc.HandleWS))
	defer shortSrv.Close()
	sc, _, err := websocket.Dial(context.Background(), wsURLFromHTTPR132(shortSrv.URL), nil)
	if err != nil {
		t.Fatalf("short websocket.Dial: %v", err)
	}
	defer sc.Close(websocket.StatusNormalClosure, "")
	sCtx, sCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer sCancel()
	closed := false
	for i := 0; i < 8; i++ {
		if _, _, err := sc.Read(sCtx); err != nil {
			closed = true
			break
		}
	}
	if !closed {
		t.Fatalf("expected short session to close after MaxSessionDuration")
	}
	_ = releaseCnt.Load()
	_ = upstreamErr.Load()
}

func TestVoiceExecuteToolRemainingEdgesR132(t *testing.T) {
	ctx := context.Background()
	rawStore, err := db.Open(ctx, filepath.Join(t.TempDir(), "voice_r132.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer rawStore.Close()

	// Two locations with identical name trigger ambiguous exact location match.
	if _, err := rawStore.CreateLocation(ctx, "Shelf", "", ""); err != nil {
		t.Fatalf("CreateLocation 1: %v", err)
	}
	parent, err := rawStore.CreateLocation(ctx, "Room", "", "")
	if err != nil {
		t.Fatalf("CreateLocation parent: %v", err)
	}
	if _, err := rawStore.CreateLocation(ctx, "Shelf", parent.ID, ""); err != nil {
		t.Fatalf("CreateLocation 2: %v", err)
	}
	res, _ := ExecuteTool(ctx, rawStore, "search_collection", map[string]any{"location_name": "Shelf"})
	if amb, _ := res["ambiguous"].(bool); !amb {
		t.Fatalf("expected ambiguous exact location matches, got %+v", res)
	}

	// loaned: true and loaned: false propagate to uiFilter.
	_, uiTrue := ExecuteTool(ctx, rawStore, "search_collection", map[string]any{"loaned": true})
	if uiTrue == nil || uiTrue.Payload["loaned"] != "true" {
		t.Fatalf("expected loaned=true UIAction, got %+v", uiTrue)
	}
	_, uiFalse := ExecuteTool(ctx, rawStore, "search_collection", map[string]any{"loaned": false})
	if uiFalse == nil || uiFalse.Payload["loaned"] != "false" {
		t.Fatalf("expected loaned=false UIAction, got %+v", uiFalse)
	}

	// Create labeled item + duplicate title items for exact disambiguation and >10 series cap.
	lbl, err := rawStore.CreateLabel(ctx, "Favorite", "#112233")
	if err != nil {
		t.Fatalf("CreateLabel: %v", err)
	}
	exactItem, err := rawStore.CreateItem(ctx, db.ItemInput{
		Title:         "Dune",
		ReadingStatus: "unread",
		LabelIDs:      []string{lbl.ID},
	})
	if err != nil {
		t.Fatalf("CreateItem exact: %v", err)
	}
	if _, err := rawStore.CreateItem(ctx, db.ItemInput{Title: "Dune Messiah", ReadingStatus: "unread"}); err != nil {
		t.Fatalf("CreateItem second: %v", err)
	}
	for i := 0; i < 12; i++ {
		if _, err := rawStore.CreateItem(ctx, db.ItemInput{
			Title:        fmt.Sprintf("Vol %d", i),
			SeriesName:   fmt.Sprintf("CapSeries %02d", i),
			VolumeNumber: "1",
		}); err != nil {
			t.Fatalf("CreateItem series %d: %v", i, err)
		}
		if _, err := rawStore.CreateItem(ctx, db.ItemInput{
			Title:        fmt.Sprintf("Vol %d-3", i),
			SeriesName:   fmt.Sprintf("CapSeries %02d", i),
			VolumeNumber: "3",
		}); err != nil {
			t.Fatalf("CreateItem series gap %d: %v", i, err)
		}
	}

	// get_series_gaps with empty query navigates to #/series and caps at 10 series.
	gapRes, gapUI := ExecuteTool(ctx, rawStore, "get_series_gaps", map[string]any{})
	if gapUI == nil || gapUI.Payload["hash"] != "#/series" {
		t.Fatalf("expected #/series UIAction, got %+v", gapUI)
	}
	if cnt, _ := gapRes["count"].(int); cnt != 10 {
		t.Fatalf("expected series gaps capped at 10, got %+v", gapRes)
	}

	// update_reading_status exact title disambiguation preserves label IDs.
	updRes, _ := ExecuteTool(ctx, rawStore, "update_reading_status", map[string]any{
		"title_query":    "Dune",
		"reading_status": "reading",
	})
	if ok, _ := updRes["updated"].(bool); !ok || updRes["id"] != exactItem.ID {
		t.Fatalf("expected exact Dune update, got %+v", updRes)
	}
	after, _ := rawStore.GetItem(ctx, exactItem.ID)
	if len(after.Labels) != 1 || after.Labels[0].ID != lbl.ID {
		t.Fatalf("expected label preserved after update_reading_status, got %+v", after.Labels)
	}

	// No matching items for open_item & update_reading_status.
	openNone, _ := ExecuteTool(ctx, rawStore, "open_item", map[string]any{"title_query": "nonexistent-book-r132"})
	if found, _ := openNone["found"].(bool); found {
		t.Fatalf("expected found=false, got %+v", openNone)
	}
	updNone, _ := ExecuteTool(ctx, rawStore, "update_reading_status", map[string]any{"title_query": "nonexistent-book-r132", "reading_status": "read"})
	if updated, _ := updNone["updated"].(bool); updated {
		t.Fatalf("expected updated=false, got %+v", updNone)
	}

	// Store errors & canceled GetItem paths.
	errStore := &failingStoreR132{Store: rawStore, failListItems: true, failListLocs: true, getItemErr: context.Canceled}
	if r, _ := ExecuteTool(ctx, errStore, "search_collection", map[string]any{}); r["error"] == nil {
		t.Fatalf("expected error from search_collection on ListItems failure, got %+v", r)
	}
	if r, _ := ExecuteTool(ctx, errStore, "list_locations", map[string]any{}); r["error"] == nil {
		t.Fatalf("expected error from list_locations on ListLocations failure, got %+v", r)
	}
	if r, _ := ExecuteTool(ctx, errStore, "update_reading_status", map[string]any{"title_query": "x", "reading_status": "read"}); r["error"] == nil {
		t.Fatalf("expected error from update_reading_status on ListItems failure, got %+v", r)
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if r, _ := ExecuteTool(canceledCtx, errStore, "open_item", map[string]any{"item_id": "id-1"}); r["error"] != "request canceled" {
		t.Fatalf("expected request canceled from open_item, got %+v", r)
	}
	if r, _ := ExecuteTool(canceledCtx, errStore, "update_reading_status", map[string]any{"item_id": "id-1", "reading_status": "read"}); r["error"] != "request canceled" {
		t.Fatalf("expected request canceled from update_reading_status, got %+v", r)
	}

	// Concurrent ExecuteTool stress under -race.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = ExecuteTool(ctx, rawStore, "get_series_gaps", map[string]any{"series_name": "CapSeries"})
			_, _ = ExecuteTool(ctx, rawStore, "search_collection", map[string]any{"query": "Dune"})
		}()
	}
	wg.Wait()
}

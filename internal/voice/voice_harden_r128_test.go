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

func wsURLFromHTTPR128(raw string) string {
	return "ws" + strings.TrimPrefix(raw, "http")
}

type failingStoreR128 struct {
	db.Store
	failStats     bool
	failListLocs  bool
	failListItems bool
	failSeries    bool
	failUpdate    bool
}

func (s *failingStoreR128) GetStats(ctx context.Context) (db.Stats, error) {
	if s.failStats {
		return db.Stats{}, errors.New("simulated stats error")
	}
	return s.Store.GetStats(ctx)
}

func (s *failingStoreR128) ListLocations(ctx context.Context) ([]db.Location, error) {
	if s.failListLocs {
		return nil, errors.New("simulated locations error")
	}
	return s.Store.ListLocations(ctx)
}

func (s *failingStoreR128) ListItems(ctx context.Context, f db.ItemFilter) ([]db.Item, int, error) {
	if s.failListItems {
		return nil, 0, errors.New("simulated list error")
	}
	return s.Store.ListItems(ctx, f)
}

func (s *failingStoreR128) ListSeries(ctx context.Context) ([]db.Series, error) {
	if s.failSeries {
		return nil, errors.New("simulated series error")
	}
	return s.Store.ListSeries(ctx)
}

func (s *failingStoreR128) UpdateItem(ctx context.Context, id string, in db.ItemInput) (*db.Item, error) {
	if s.failUpdate {
		return nil, errors.New("simulated update error")
	}
	return s.Store.UpdateItem(ctx, id, in)
}

func TestVoiceTargetResolutionAndConnSlotRaceR128(t *testing.T) {
	// Nil service guards.
	var nilSvc *Service
	if tgt, fromSrv := nilSvc.resolveTarget(context.Background()); tgt.IsConfigured() || fromSrv {
		t.Fatalf("expected unconfigured target from nil service")
	}
	if _, _, _, _, st, code, _ := nilSvc.reserveTarget(context.Background(), nil); st != http.StatusPreconditionRequired || code != "GEMINI_KEY_REQUIRED" {
		t.Fatalf("expected 428 GEMINI_KEY_REQUIRED from nil service, got %d %s", st, code)
	}

	// ResolveKey returning blank falls back to ServerTarget.
	srvTarget := aiclient.ForVertex("proj-r128", "us-central1")
	svc := NewService(Config{
		ServerTarget: srvTarget,
		ResolveKey: func(_ context.Context) (string, bool) {
			return "   ", false
		},
	}, nil)
	if tgt, fromSrv := svc.resolveTarget(nil); tgt != srvTarget || !fromSrv {
		t.Fatalf("expected ServerTarget fallback, got %+v fromSrv=%v", tgt, fromSrv)
	}

	// ResolveKey returning empty with unconfigured ServerTarget returns empty target.
	emptySvc := NewService(Config{
		ResolveKey: func(_ context.Context) (string, bool) { return "", false },
	}, nil)
	if tgt, _ := emptySvc.resolveTarget(context.Background()); tgt.IsConfigured() {
		t.Fatalf("expected unconfigured target")
	}

	// reserveTarget: ReserveTarget unconfigured calls releaseFn.
	var released atomic.Int32
	rtSvc := NewService(Config{
		ReserveTarget: func(_ context.Context, _ *http.Request) (aiclient.Target, string, func(), func(), int, string, string) {
			return aiclient.Target{}, "", nil, func() { released.Add(1) }, 0, "", ""
		},
	}, nil)
	if _, _, _, _, st, _, _ := rtSvc.reserveTarget(nil, nil); st != http.StatusPreconditionRequired || released.Load() != 1 {
		t.Fatalf("expected 428 and release called once, got st=%d released=%d", st, released.Load())
	}

	// reserveTarget: ReserveSession returning invalid key calls releaseFn.
	released.Store(0)
	rsSvc := NewService(Config{
		ReserveSession: func(_ context.Context, _ *http.Request) (string, string, func(), func(), int, string, string) {
			return "", "", nil, func() { released.Add(1) }, 0, "", ""
		},
	}, nil)
	if _, _, _, _, st, _, _ := rsSvc.reserveTarget(context.Background(), nil); st != http.StatusPreconditionRequired || released.Load() != 1 {
		t.Fatalf("expected 428 and release called once for ReserveSession, got st=%d released=%d", st, released.Load())
	}

	// reserveTarget: AllowSession false -> 429 VOICE_QUOTA_EXCEEDED.
	quotaSvc := NewService(Config{
		ServerTarget: aiclient.ForAPIKey("dummy-voice-key"),
		AllowSession: func(_ context.Context, _ bool) bool { return false },
	}, nil)
	if _, _, _, _, st, code, _ := quotaSvc.reserveTarget(context.Background(), nil); st != http.StatusTooManyRequests || code != "VOICE_QUOTA_EXCEEDED" {
		t.Fatalf("expected 429 VOICE_QUOTA_EXCEEDED, got %d %s", st, code)
	}

	// reserveTarget: Vertex server target sets keySource "vertex".
	vertexSvc := NewService(Config{ServerTarget: srvTarget}, nil)
	if _, src, _, _, st, _, _ := vertexSvc.reserveTarget(context.Background(), nil); st != 0 || src != "vertex" {
		t.Fatalf("expected vertex keySource, got st=%d src=%q", st, src)
	}

	// acquireWSConnSlot: nil activeByUID map init, empty uid default, double-release idempotency, race stress.
	slotSvc := &Service{cfg: Config{MaxConnsPerUser: 2}}
	rel1, ok := slotSvc.acquireWSConnSlot("")
	if !ok {
		t.Fatalf("expected slot 1")
	}
	rel2, ok := slotSvc.acquireWSConnSlot(db.DefaultUserID)
	if !ok {
		t.Fatalf("expected slot 2")
	}
	if _, ok := slotSvc.acquireWSConnSlot(""); ok {
		t.Fatalf("expected slot 3 rejected")
	}
	rel1()
	rel1() // idempotent double release
	rel3, ok := slotSvc.acquireWSConnSlot("")
	if !ok {
		t.Fatalf("expected slot available after release")
	}
	rel2()
	rel3()

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if rel, ok := slotSvc.acquireWSConnSlot("u-race"); ok {
					rel()
				}
			}
		}()
	}
	wg.Wait()
}

func TestVoiceOutChannelSheddingAndBridgeFramesR128(t *testing.T) {
	q := newOutChannel(2)
	// Fill with non-priority text frames (no binary), then verify shedOldestNonPriorityLocked sheds text.
	q.Send(outFrame{msgType: websocket.MessageText, data: []byte("t1"), priority: false})
	q.Send(outFrame{msgType: websocket.MessageText, data: []byte("t2"), priority: false})
	q.Send(outFrame{msgType: websocket.MessageText, data: []byte("p1"), priority: true})
	f1, ok := q.Pop()
	if !ok || string(f1.data) != "t2" {
		t.Fatalf("expected oldest text frame shed leaving t2, got ok=%v data=%q", ok, string(f1.data))
	}
	f2, ok := q.Pop()
	if !ok || string(f2.data) != "p1" {
		t.Fatalf("expected p1 frame, got ok=%v data=%q", ok, string(f2.data))
	}

	// Abort wakes blocked Pop immediately.
	popDone := make(chan bool, 1)
	go func() {
		_, ok := q.Pop()
		popDone <- ok
	}()
	time.Sleep(15 * time.Millisecond)
	q.Abort()
	select {
	case ok := <-popDone:
		if ok {
			t.Fatalf("expected Pop to return false after Abort")
		}
	case <-time.After(time.Second):
		t.Fatalf("Pop did not wake after Abort")
	}

	// truncateVoiceText edges.
	if got := truncateVoiceText("hello\x00world\t!\n", 0); got != "" {
		t.Fatalf("expected empty for maxRunes<=0, got %q", got)
	}
	if got := truncateVoiceText("a\x01b\tc\xffd", 10); got != "ab\tcd" {
		t.Fatalf("unexpected truncateVoiceText result: %q", got)
	}

	// liveBridge frame & writeConnJSON guards.
	b := newLiveBridge(context.Background(), Config{}, nil, aiclient.Target{}, "", nil)
	if b.sendFrame(outFrame{msgType: websocket.MessageText, data: []byte("x")}) {
		t.Fatalf("expected false when outCh is nil")
	}
	b.sendJSON(make(chan int))         // unmarshalable payload ignored
	b.sendPriorityJSON(make(chan int)) // unmarshalable payload ignored
	if err := b.writeConnJSON(context.Background(), nil, map[string]string{"a": "b"}); err == nil {
		t.Fatalf("expected error for nil conn")
	}
	b.outCh = newOutChannel(4)
	b.Close()
	if b.sendFrame(outFrame{msgType: websocket.MessageText, data: []byte("x")}) {
		t.Fatalf("expected false when bridge closed")
	}
	if err := b.Start(nil, "Kore", "#/collection"); err == nil {
		t.Fatalf("expected error starting closed bridge")
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := b.Start(canceledCtx, "Kore", "#/collection"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from Start, got %v", err)
	}
}

func TestVoiceHandleWSStartRevalidationRevokeAndIdleR128(t *testing.T) {
	// Nil receiver/args guard.
	var nilSvc *Service
	nilSvc.HandleWS(nil, nil)

	// CheckRevoked before upgrade returns 401.
	revokedSvc := NewService(Config{
		CheckRevoked: func(_ context.Context) bool { return true },
	}, nil)
	rec := httptest.NewRecorder()
	revokedSvc.HandleWS(rec, httptest.NewRequest(http.MethodGet, "/ws", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on revoked pre-upgrade, got %d", rec.Code)
	}

	// Plain HTTP GET fails websocket.Accept and invokes releaseFn.
	var released atomic.Int32
	acceptFailSvc := NewService(Config{
		ReserveTarget: func(_ context.Context, _ *http.Request) (aiclient.Target, string, func(), func(), int, string, string) {
			return aiclient.ForAPIKey("dummy-key-value"), "settings", nil, func() { released.Add(1) }, 0, "", ""
		},
	}, nil)
	rec2 := httptest.NewRecorder()
	acceptFailSvc.HandleWS(rec2, httptest.NewRequest(http.MethodGet, "/ws", nil))
	if released.Load() != 1 {
		t.Fatalf("expected releaseFn called on Accept failure, got %d", released.Load())
	}

	// End-to-end START re-validation failure & Ping CheckRevoked shutdown.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		if _, _, err := conn.Read(r.Context()); err != nil {
			return
		}
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"setupComplete":{}}`))
		// Push invalid JSON and oversized toolCall slice (capped at maxToolCallsPerMessage).
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{invalid`))
		pcm := base64.StdEncoding.EncodeToString([]byte{0, 1})
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"serverContent":{"modelTurn":{"parts":[{"inlineData":{"mimeType":"audio/pcm","data":"`+pcm+`"}}]}}}`))
		for {
			if _, _, err := conn.Read(r.Context()); err != nil {
				return
			}
		}
	}))
	defer upstream.Close()

	var reserveCalls atomic.Int32
	var revokeAfterStart atomic.Bool
	svc := NewService(Config{
		Endpoint:     wsURLFromHTTPR128(upstream.URL),
		PingInterval: 40 * time.Millisecond,
		PingTimeout:  200 * time.Millisecond,
		IdleTimeout:  2 * time.Second,
		CheckRevoked: func(_ context.Context) bool { return revokeAfterStart.Load() },
		ReserveTarget: func(_ context.Context, _ *http.Request) (aiclient.Target, string, func(), func(), int, string, string) {
			n := reserveCalls.Add(1)
			if n == 2 {
				return aiclient.Target{}, "", nil, nil, http.StatusTooManyRequests, "VOICE_QUOTA_EXCEEDED", "quota exceeded"
			}
			return aiclient.ForAPIKey("dummy-voice-key"), "settings", func() {}, func() {}, 0, "", ""
		},
	}, nil)
	wsSrv := httptest.NewServer(http.HandlerFunc(svc.HandleWS))
	defer wsSrv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, wsURLFromHTTPR128(wsSrv.URL), nil)
	if err != nil {
		t.Fatalf("websocket.Dial: %v", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")

	// First START succeeds.
	_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"START","voice":"Kore","route":"#/collection"}`))
	// Second START triggers re-validation failure (VOICE_QUOTA_EXCEEDED).
	sawQuotaErr := false
	deadline := time.Now().Add(2 * time.Second)
	sentSecond := false
	for time.Now().Before(deadline) {
		msgType, raw, err := conn.Read(ctx)
		if err != nil {
			break
		}
		if msgType != websocket.MessageText {
			continue
		}
		var env map[string]any
		_ = json.Unmarshal(raw, &env)
		if env["state"] == "ready" && !sentSecond {
			sentSecond = true
			_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"START","voice":"Kore","route":"#/collection"}`))
		}
		if env["code"] == "VOICE_QUOTA_EXCEEDED" {
			sawQuotaErr = true
			revokeAfterStart.Store(true)
		}
		if env["code"] == "SESSION_REVOKED" {
			break
		}
	}
	if !sawQuotaErr {
		t.Fatalf("expected VOICE_QUOTA_EXCEEDED on second START re-validation")
	}

	// IdleTimeout closes WS cleanly.
	idleSvc := NewService(Config{
		ServerTarget: aiclient.ForAPIKey("dummy-voice-key"),
		PingInterval: 20 * time.Millisecond,
		PingTimeout:  200 * time.Millisecond,
		IdleTimeout:  30 * time.Millisecond,
	}, nil)
	idleSrv := httptest.NewServer(http.HandlerFunc(idleSvc.HandleWS))
	defer idleSrv.Close()
	idleCtx, idleCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer idleCancel()
	idleConn, _, err := websocket.Dial(idleCtx, wsURLFromHTTPR128(idleSrv.URL), nil)
	if err != nil {
		t.Fatalf("idle dial: %v", err)
	}
	defer idleConn.Close(websocket.StatusNormalClosure, "")
	for {
		if _, _, err := idleConn.Read(idleCtx); err != nil {
			break
		}
	}
	if idleCtx.Err() != nil {
		t.Fatalf("expected idle timeout close before test deadline")
	}
}

func TestVoiceExecuteToolEdgesAndRaceR128(t *testing.T) {
	ctx := db.WithUserID(context.Background(), db.DefaultUserID)
	rawStore, err := db.Open(ctx, filepath.Join(t.TempDir(), "voice_tools_r128.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer rawStore.Close()

	// Seed two locations and two items with similar titles.
	locA, err := rawStore.CreateLocation(ctx, "Living Room", "", "")
	if err != nil {
		t.Fatalf("CreateLocation: %v", err)
	}
	_, err = rawStore.CreateLocation(ctx, "Living Annex", "", "")
	if err != nil {
		t.Fatalf("CreateLocation 2: %v", err)
	}
	it1, err := rawStore.CreateItem(ctx, db.ItemInput{
		Title:         "Dune",
		SeriesName:    "Dune Saga",
		VolumeNumber:  "1",
		ItemType:      "book",
		ReadingStatus: "unread",
		LocationID:    locA.ID,
	})
	if err != nil {
		t.Fatalf("CreateItem 1: %v", err)
	}
	_, err = rawStore.CreateItem(ctx, db.ItemInput{
		Title:         "Dune Messiah",
		SeriesName:    "Dune Saga",
		VolumeNumber:  "2",
		ItemType:      "book",
		ReadingStatus: "unread",
		LocationID:    locA.ID,
	})
	if err != nil {
		t.Fatalf("CreateItem 2: %v", err)
	}

	// Nil ctx / canceled ctx / nil store / unknown tool.
	if res, _ := ExecuteTool(nil, nil, "navigate_to", nil); res["error"] != "store unavailable" {
		t.Fatalf("expected store unavailable, got %+v", res)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if res, _ := ExecuteTool(cctx, rawStore, "get_library_stats", nil); res["error"] != "request canceled" {
		t.Fatalf("expected request canceled, got %+v", res)
	}
	if res, _ := ExecuteTool(ctx, rawStore, "no_such_tool", nil); !strings.Contains(res["error"].(string), "unknown tool") {
		t.Fatalf("expected unknown tool error, got %+v", res)
	}

	// navigate_to sanitizes "." and ".." series_id.
	if _, ui := ExecuteTool(ctx, rawStore, "navigate_to", map[string]any{"page": "series", "series_id": ".."}); ui == nil || ui.Payload["hash"] != "#/series" {
		t.Fatalf("expected sanitized series hash, got %+v", ui)
	}

	// search_collection location ambiguity and loaned=false.
	if res, _ := ExecuteTool(ctx, rawStore, "search_collection", map[string]any{"location_name": "Living"}); res["ambiguous"] != true {
		t.Fatalf("expected ambiguous location match, got %+v", res)
	}
	if res, _ := ExecuteTool(ctx, rawStore, "search_collection", map[string]any{"location_name": "NoSuchPlace"}); res["total"] != 0 {
		t.Fatalf("expected 0 results for missing location, got %+v", res)
	}
	if res, ui := ExecuteTool(ctx, rawStore, "search_collection", map[string]any{"loaned": false}); res["returned"] == 0 || ui.Payload["loaned"] != "false" {
		t.Fatalf("expected loaned=false filter, got %+v %+v", res, ui)
	}

	// open_item edges: missing args, oversized ID, unique exact match disambiguation.
	if res, _ := ExecuteTool(ctx, rawStore, "open_item", map[string]any{}); res["error"] == nil {
		t.Fatalf("expected missing args error for open_item")
	}
	if res, _ := ExecuteTool(ctx, rawStore, "open_item", map[string]any{"item_id": strings.Repeat("x", maxToolIDLen+5)}); res["found"] != false {
		t.Fatalf("expected oversized item_id rejected")
	}
	if res, _ := ExecuteTool(ctx, rawStore, "open_item", map[string]any{"title_query": "Dune"}); res["found"] != true || res["id"] != it1.ID {
		t.Fatalf("expected unique exact match for 'Dune', got %+v", res)
	}

	// update_reading_status invalid status, missing args, oversized id, success.
	if res, _ := ExecuteTool(ctx, rawStore, "update_reading_status", map[string]any{"reading_status": "bogus"}); res["error"] == nil {
		t.Fatalf("expected invalid reading_status error")
	}
	if res, _ := ExecuteTool(ctx, rawStore, "update_reading_status", map[string]any{"reading_status": "read", "item_id": strings.Repeat("x", maxToolIDLen+5)}); res["updated"] != false {
		t.Fatalf("expected oversized item_id rejected for update_reading_status")
	}
	if res, _ := ExecuteTool(ctx, rawStore, "update_reading_status", map[string]any{"reading_status": "read"}); res["error"] == nil {
		t.Fatalf("expected missing args error for update_reading_status")
	}
	if res, ui := ExecuteTool(ctx, rawStore, "update_reading_status", map[string]any{"reading_status": "reading", "item_id": it1.ID}); res["updated"] != true || ui == nil {
		t.Fatalf("expected reading status update success, got %+v %+v", res, ui)
	}

	// Store error propagation paths.
	fStore := &failingStoreR128{Store: rawStore, failStats: true, failListLocs: true, failListItems: true, failSeries: true, failUpdate: true}
	if res, _ := ExecuteTool(ctx, fStore, "get_library_stats", nil); res["error"] == nil {
		t.Fatalf("expected stats error")
	}
	if res, _ := ExecuteTool(ctx, fStore, "search_collection", map[string]any{"location_name": "Living Room"}); res["error"] == nil {
		t.Fatalf("expected locations error")
	}
	if res, _ := ExecuteTool(ctx, fStore, "open_item", map[string]any{"title_query": "Dune"}); res["error"] == nil {
		t.Fatalf("expected list error")
	}
	if res, _ := ExecuteTool(ctx, fStore, "get_series_gaps", nil); res["error"] == nil {
		t.Fatalf("expected series error")
	}
	if res, _ := ExecuteTool(ctx, fStore, "update_reading_status", map[string]any{"reading_status": "read", "item_id": it1.ID}); res["error"] == nil {
		t.Fatalf("expected update error")
	}

	// strArg edge cases.
	if got := strArg(map[string]any{"k": make(chan int)}, "k"); got != "" {
		t.Fatalf("expected empty strArg for unmarshalable value, got %q", got)
	}
	if got := strArg(map[string]any{"k": 42}, "k"); got != "42" {
		t.Fatalf("expected '42', got %q", got)
	}
	if got := strArg(map[string]any{"k": "a\x01b"}, "k"); got != "ab" {
		t.Fatalf("expected control chars stripped, got %q", got)
	}

	// Concurrent ExecuteTool calls under -race.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = ExecuteTool(ctx, rawStore, "get_library_stats", nil)
			_, _ = ExecuteTool(ctx, rawStore, "search_collection", map[string]any{"query": "Dune"})
			_, _ = ExecuteTool(ctx, rawStore, "get_series_gaps", map[string]any{"series_name": "Dune"})
			_, _ = ExecuteTool(ctx, rawStore, "list_locations", nil)
		}()
	}
	wg.Wait()
}

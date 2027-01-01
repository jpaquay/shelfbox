package voice

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/jpaquay/shelfbox/internal/aiclient"
	"github.com/jpaquay/shelfbox/internal/db"
)

func TestVoiceHardenR99_StartCanceledAfterDialEmitsIdle(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		if _, _, err := conn.Read(r.Context()); err != nil {
			return
		}
		// Cancel caller right before sending setupComplete so dialAndSetup returns a live conn
		// into the post-dial cancellation branch of Start.
		cancel()
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"setupComplete":{}}`))
		for {
			if _, _, err := conn.Read(r.Context()); err != nil {
				return
			}
		}
	}))
	defer upSrv.Close()

	wsURL := "ws" + strings.TrimPrefix(upSrv.URL, "http")
	outCh := newOutChannel(32)
	bridge := newLiveBridge(context.Background(), Config{Endpoint: wsURL}, nil, aiclient.ForAPIKey("dummy-key-r99-a"), "env", outCh)

	var (
		mu       sync.Mutex
		statuses []string
	)
	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		for {
			f, ok := outCh.Pop()
			if !ok {
				return
			}
			var payload map[string]any
			if json.Unmarshal(f.data, &payload) == nil && payload["type"] == "STATUS" {
				if st, _ := payload["state"].(string); st != "" {
					mu.Lock()
					statuses = append(statuses, st)
					mu.Unlock()
				}
			}
		}
	}()

	err := bridge.Start(ctx, DefaultVoice, "collection")
	if err == nil {
		t.Fatal("expected Start to return error when canceled during setup")
	}

	bridge.Close()
	outCh.Close()
	<-drainDone

	mu.Lock()
	defer mu.Unlock()
	if len(statuses) == 0 || statuses[len(statuses)-1] != "idle" {
		t.Fatalf("expected canceled Start to emit terminal idle status after connecting, got %v", statuses)
	}
}

func TestVoiceHardenR99_GoAwayReconnectPromotesSameKeyToSettings(t *testing.T) {
	t.Parallel()

	readyReconn := make(chan struct{}, 2)
	var dials atomic.Int32

	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		if _, _, err := conn.Read(r.Context()); err != nil {
			return
		}
		cur := dials.Add(1)
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"setupComplete":{}}`))
		if cur == 2 {
			select {
			case readyReconn <- struct{}{}:
			default:
			}
		}
		for {
			if _, _, err := conn.Read(r.Context()); err != nil {
				return
			}
		}
	}))
	defer upSrv.Close()

	sharedTarget := aiclient.ForAPIKey("shared-dummy-key-r99")
	wsURL := "ws" + strings.TrimPrefix(upSrv.URL, "http")
	outCh := newOutChannel(32)
	bridge := newLiveBridge(context.Background(), Config{Endpoint: wsURL}, nil, sharedTarget, "env", outCh)
	bridge.reconnectBackoff = 10 * time.Millisecond
	bridge.resolveTarget = func(_ context.Context) (aiclient.Target, bool) {
		// Same key value, but now owned by user settings (fromServer=false).
		return sharedTarget, false
	}
	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		for {
			if _, ok := outCh.Pop(); !ok {
				return
			}
		}
	}()
	defer func() {
		bridge.Close()
		outCh.Close()
		<-drainDone
	}()

	if err := bridge.Start(context.Background(), DefaultVoice, "collection"); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	bridge.mu.Lock()
	ep := bridge.epoch
	bridge.mu.Unlock()
	bridge.triggerGoAwayReconnect(ep, "1s")

	select {
	case <-readyReconn:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for reconnect")
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		bridge.mu.Lock()
		reconn := bridge.reconnecting
		src := bridge.activeKeySource
		bridge.mu.Unlock()
		if !reconn {
			if src != "settings" {
				t.Fatalf("expected activeKeySource promoted to settings for same-key user override, got %q", src)
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("timed out waiting for reconnect completion")
}

func TestVoiceHardenR99_GoAwayReconnectFallsBackFreshWhenHandleArrivesLate(t *testing.T) {
	t.Parallel()

	var (
		mu          sync.Mutex
		seenHandles []string
		dials       atomic.Int32
	)
	reconnDone := make(chan struct{}, 2)

	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		_, raw, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		var setup struct {
			Setup struct {
				SessionResumption struct {
					Handle string `json:"handle"`
				} `json:"sessionResumption"`
			} `json:"setup"`
		}
		_ = json.Unmarshal(raw, &setup)
		cur := dials.Add(1)
		mu.Lock()
		seenHandles = append(seenHandles, setup.Setup.SessionResumption.Handle)
		mu.Unlock()

		switch cur {
		case 1:
			_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"setupComplete":{}}`))
			for {
				if _, _, err := conn.Read(r.Context()); err != nil {
					return
				}
			}
		case 2:
			// First reconnect attempt fails; caller's late handle arrives before attempt 1.
			_ = conn.Close(websocket.StatusInternalError, "transient")
			return
		case 3:
			// Second attempt receives late handle and rejects it.
			_ = conn.Close(websocket.StatusPolicyViolation, "handle expired")
			return
		default:
			// Third attempt must retry cleanly with empty handle.
			_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"setupComplete":{}}`))
			select {
			case reconnDone <- struct{}{}:
			default:
			}
			for {
				if _, _, err := conn.Read(r.Context()); err != nil {
					return
				}
			}
		}
	}))
	defer upSrv.Close()

	wsURL := "ws" + strings.TrimPrefix(upSrv.URL, "http")
	outCh := newOutChannel(32)
	bridge := newLiveBridge(context.Background(), Config{Endpoint: wsURL}, nil, aiclient.ForAPIKey("dummy-key-r99-c"), "env", outCh)
	bridge.reconnectBackoff = 60 * time.Millisecond
	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		for {
			if _, ok := outCh.Pop(); !ok {
				return
			}
		}
	}()
	defer func() {
		bridge.Close()
		outCh.Close()
		<-drainDone
	}()

	if err := bridge.Start(context.Background(), DefaultVoice, "collection"); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	bridge.mu.Lock()
	ep := bridge.epoch
	bridge.mu.Unlock()
	bridge.triggerGoAwayReconnect(ep, "1s")

	// Wait until attempt 0 has been dialed, then inject a late resumeHandle before attempt 1.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && dials.Load() < 2 {
		time.Sleep(2 * time.Millisecond)
	}
	bridge.mu.Lock()
	if bridge.epoch == ep {
		bridge.resumeHandle = "late-handle-r99"
	}
	bridge.mu.Unlock()

	select {
	case <-reconnDone:
	case <-time.After(3 * time.Second):
		mu.Lock()
		got := append([]string(nil), seenHandles...)
		mu.Unlock()
		t.Fatalf("timed out waiting for fresh fallback reconnect; seenHandles=%v", got)
	}

	mu.Lock()
	got := append([]string(nil), seenHandles...)
	mu.Unlock()
	if len(got) != 4 || got[0] != "" || got[1] != "" || got[2] != "late-handle-r99" || got[3] != "" {
		t.Fatalf("expected handle sequence [\"\" \"\" \"late-handle-r99\" \"\"], got %v", got)
	}
}

func TestVoiceHardenR99_ToolsRejectCombiningMarksOnlyFilters(t *testing.T) {
	t.Parallel()

	store := &r84VoiceStubStore{
		locations: []db.Location{{ID: "loc-1", Name: "Shelf A", Path: "Room / Shelf A"}},
		series:    []db.Series{{ID: "ser-1", Name: "Series One", OwnedCount: 2, MissingVolumes: []int{3}}},
	}

	resLoc, uiLoc := ExecuteTool(context.Background(), store, "search_collection", map[string]any{
		"location_name": "\u0301\u0300",
	})
	if total, _ := resLoc["total"].(int); total != 0 || uiLoc != nil {
		t.Fatalf("expected combining-marks-only location_name to return 0 items without matching all locations, got res=%+v ui=%+v", resLoc, uiLoc)
	}

	resSer, uiSer := ExecuteTool(context.Background(), store, "get_series_gaps", map[string]any{
		"series_name": "\u0301\u0300",
	})
	if cnt, _ := resSer["count"].(int); cnt != 0 || uiSer != nil {
		t.Fatalf("expected combining-marks-only series_name to return 0 series without navigating, got res=%+v ui=%+v", resSer, uiSer)
	}
}

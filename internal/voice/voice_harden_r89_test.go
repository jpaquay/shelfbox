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
)

func TestVoiceHardenR89_GoAwayReconnectClearsHandleAfterResumableFalseDuringBackoff(t *testing.T) {
	t.Parallel()

	var (
		mu      sync.Mutex
		handles []string
		dialNum int
	)
	reconnected := make(chan struct{})
	attempt1Seen := make(chan struct{})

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

		mu.Lock()
		dialNum++
		cur := dialNum
		handles = append(handles, setup.Setup.SessionResumption.Handle)
		mu.Unlock()

		switch cur {
		case 1:
			_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"setupComplete":{}}`))
			_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"sessionResumptionUpdate":{"newHandle":"revoked-handle-1","resumable":true}}`))
			for {
				if _, _, err := conn.Read(r.Context()); err != nil {
					return
				}
			}
		case 2:
			// Reject first reconnect attempt so reconnectAfterGoAway sleeps before attempt 2.
			close(attempt1Seen)
			_ = conn.Close(websocket.StatusInternalError, "temporary reject")
			return
		default:
			_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"setupComplete":{}}`))
			close(reconnected)
			for {
				if _, _, err := conn.Read(r.Context()); err != nil {
					return
				}
			}
		}
	}))
	defer upSrv.Close()

	wsURL := "ws" + strings.TrimPrefix(upSrv.URL, "http")
	outCh := newOutChannel(16)
	bridge := newLiveBridge(context.Background(), Config{Endpoint: wsURL}, nil, aiclient.ForAPIKey("dummy-key-r89"), "env", outCh)
	bridge.reconnectBackoff = 80 * time.Millisecond
	defer func() {
		bridge.Close()
		outCh.Close()
	}()

	if err := bridge.Start(context.Background(), DefaultVoice, "collection"); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	var triggered bool
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		bridge.mu.Lock()
		h := bridge.resumeHandle
		ep := bridge.epoch
		bridge.mu.Unlock()
		if h == "revoked-handle-1" {
			triggered = true
			bridge.triggerGoAwayReconnect(ep, "1s")
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !triggered {
		t.Fatal("timed out waiting for initial resume handle")
	}

	select {
	case <-attempt1Seen:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for first GoAway reconnect attempt")
	}

	// Simulate SessionResumptionUpdate{resumable:false} clearing resumeHandle during backoff.
	bridge.mu.Lock()
	bridge.resumeHandle = ""
	bridge.mu.Unlock()

	select {
	case <-reconnected:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for second GoAway reconnect attempt")
	}

	mu.Lock()
	got := append([]string(nil), handles...)
	mu.Unlock()
	if len(got) != 3 {
		t.Fatalf("expected 3 dials (initial + rejected + clean reconnect), got %d (%v)", len(got), got)
	}
	if got[1] != "revoked-handle-1" {
		t.Fatalf("expected attempt 1 to use initial handle, got %q", got[1])
	}
	if got[2] != "" {
		t.Fatalf("expected attempt 2 to clear revoked handle after resumable=false during backoff, got %q", got[2])
	}
}

func TestVoiceHardenR89_GoAwayReconnectSyncsRevokedHandleBeforeAttemptZero(t *testing.T) {
	t.Parallel()

	var (
		mu      sync.Mutex
		handles []string
		dialNum int
	)
	reconnected := make(chan struct{})
	resolveEntered := make(chan struct{})
	releaseResolve := make(chan struct{})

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

		mu.Lock()
		dialNum++
		cur := dialNum
		handles = append(handles, setup.Setup.SessionResumption.Handle)
		mu.Unlock()

		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"setupComplete":{}}`))
		if cur == 1 {
			_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"sessionResumptionUpdate":{"newHandle":"stale-before-dial","resumable":true}}`))
		} else {
			close(reconnected)
		}
		for {
			if _, _, err := conn.Read(r.Context()); err != nil {
				return
			}
		}
	}))
	defer upSrv.Close()

	wsURL := "ws" + strings.TrimPrefix(upSrv.URL, "http")
	outCh := newOutChannel(16)
	target := aiclient.ForAPIKey("dummy-key-sync")
	var once atomic.Bool
	bridge := newLiveBridge(context.Background(), Config{Endpoint: wsURL}, nil, target, "env", outCh)
	bridge.resolveTarget = func(_ context.Context) (aiclient.Target, bool) {
		if once.CompareAndSwap(false, true) {
			close(resolveEntered)
			<-releaseResolve
		}
		return target, true
	}
	defer func() {
		bridge.Close()
		outCh.Close()
	}()

	if err := bridge.Start(context.Background(), DefaultVoice, "collection"); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	var triggered bool
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		bridge.mu.Lock()
		h := bridge.resumeHandle
		ep := bridge.epoch
		bridge.mu.Unlock()
		if h == "stale-before-dial" {
			triggered = true
			bridge.triggerGoAwayReconnect(ep, "1s")
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !triggered {
		t.Fatal("timed out waiting for initial handle")
	}

	select {
	case <-resolveEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for resolveTarget")
	}

	// Revoke handle while resolveTarget is blocked before attempt 0 dials.
	bridge.mu.Lock()
	bridge.resumeHandle = ""
	bridge.mu.Unlock()
	close(releaseResolve)

	select {
	case <-reconnected:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for reconnect")
	}

	mu.Lock()
	got := append([]string(nil), handles...)
	mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("expected 2 dials, got %d (%v)", len(got), got)
	}
	if got[1] != "" {
		t.Fatalf("expected attempt 0 to observe cleared handle before dialing, got %q", got[1])
	}
}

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

func TestVoiceHardenR94_GoAwayReconnectPromotesKeySourceToSettingsAndDetectsRemoval(t *testing.T) {
	t.Parallel()

	var (
		mu          sync.Mutex
		seenSources []string
		resolveStep atomic.Int32
	)
	readyReconn := make(chan struct{}, 2)

	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()

		if _, _, err := conn.Read(r.Context()); err != nil {
			return
		}
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"setupComplete":{}}`))
		if resolveStep.Load() == 1 {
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

	wsURL := "ws" + strings.TrimPrefix(upSrv.URL, "http")
	outCh := newOutChannel(32)
	bridge := newLiveBridge(context.Background(), Config{
		Endpoint: wsURL,
	}, nil, aiclient.ForAPIKey("server-dummy-key-r94"), "env", outCh)
	bridge.reconnectBackoff = 10 * time.Millisecond
	bridge.resolveTarget = func(_ context.Context) (aiclient.Target, bool) {
		step := resolveStep.Add(1)
		if step == 1 {
			// User switched from server env key to their own BYOK key.
			return aiclient.ForAPIKey("user-dummy-key-r94"), false
		}
		// User later removed their BYOK key; resolver falls back to server key.
		return aiclient.ForAPIKey("server-dummy-key-r94"), true
	}
	frames := make(chan outFrame, 64)
	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		for {
			f, ok := outCh.Pop()
			if !ok {
				return
			}
			frames <- f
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

	// First GoAway: env -> settings transition must record activeKeySource="settings".
	bridge.mu.Lock()
	ep1 := bridge.epoch
	bridge.mu.Unlock()
	bridge.triggerGoAwayReconnect(ep1, "1s")

	select {
	case <-readyReconn:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first reconnect")
	}

	deadline := time.Now().Add(2 * time.Second)
	var ep2 uint64
	for time.Now().Before(deadline) {
		bridge.mu.Lock()
		src := bridge.activeKeySource
		reconn := bridge.reconnecting
		ep2 = bridge.epoch
		bridge.mu.Unlock()
		if !reconn && ep2 > ep1 {
			mu.Lock()
			seenSources = append(seenSources, src)
			mu.Unlock()
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	mu.Lock()
	gotSrc := ""
	if len(seenSources) > 0 {
		gotSrc = seenSources[0]
	}
	mu.Unlock()
	if gotSrc != "settings" {
		t.Fatalf("expected keySource promoted to %q after env->BYOK transition, got %q", "settings", gotSrc)
	}

	// Second GoAway: BYOK key removed (fromServer=true) must emit USER_KEY_INVALID and stop.
	bridge.triggerGoAwayReconnect(ep2, "1s")

	sawUserKeyInvalid := false
	readDeadline := time.After(2 * time.Second)
	for !sawUserKeyInvalid {
		select {
		case <-readDeadline:
			t.Fatal("timed out waiting for USER_KEY_INVALID error frame")
		case f := <-frames:
			var payload map[string]any
			if err := json.Unmarshal(f.data, &payload); err == nil {
				if payload["type"] == "ERROR" && payload["code"] == "USER_KEY_INVALID" {
					sawUserKeyInvalid = true
				}
			}
		}
	}
}

func TestVoiceHardenR94_GoAwayReconnectChecksRevokedAfterBackoff(t *testing.T) {
	t.Parallel()

	var (
		dials   atomic.Int32
		revoked atomic.Bool
	)
	attempt1Seen := make(chan struct{})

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
		switch cur {
		case 1:
			_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"setupComplete":{}}`))
			for {
				if _, _, err := conn.Read(r.Context()); err != nil {
					return
				}
			}
		case 2:
			close(attempt1Seen)
			_ = conn.Close(websocket.StatusInternalError, "transient failure")
			return
		default:
			_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"setupComplete":{}}`))
		}
	}))
	defer upSrv.Close()

	wsURL := "ws" + strings.TrimPrefix(upSrv.URL, "http")
	outCh := newOutChannel(32)
	bridge := newLiveBridge(context.Background(), Config{
		Endpoint: wsURL,
		CheckRevoked: func(_ context.Context) bool {
			return revoked.Load()
		},
	}, nil, aiclient.ForAPIKey("dummy-key-r94"), "env", outCh)
	bridge.reconnectBackoff = 50 * time.Millisecond
	frames := make(chan outFrame, 64)
	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		for {
			f, ok := outCh.Pop()
			if !ok {
				return
			}
			frames <- f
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
	case <-attempt1Seen:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for reconnect attempt 1")
	}
	revoked.Store(true)

	sawRevoked := false
	readDeadline := time.After(2 * time.Second)
	for !sawRevoked {
		select {
		case <-readDeadline:
			t.Fatal("expected SESSION_REVOKED after session revoked during reconnect backoff")
		case f := <-frames:
			var payload map[string]any
			if err := json.Unmarshal(f.data, &payload); err == nil {
				if payload["type"] == "ERROR" && payload["code"] == "SESSION_REVOKED" {
					sawRevoked = true
				}
			}
		}
	}
	if got := dials.Load(); got != 2 {
		t.Fatalf("expected reconnect to stop before attempt 2 after revocation (2 dials total), got %d", got)
	}
}

func TestVoiceHardenR94_StartCancelClearsSessionFieldsWhenNotSuperseded(t *testing.T) {
	t.Parallel()

	startedDial := make(chan struct{})
	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		if _, _, err := conn.Read(r.Context()); err != nil {
			return
		}
		close(startedDial)
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"setupComplete":{}}`))
		for {
			if _, _, err := conn.Read(r.Context()); err != nil {
				return
			}
		}
	}))
	defer upSrv.Close()

	wsURL := "ws" + strings.TrimPrefix(upSrv.URL, "http")
	outCh := newOutChannel(16)
	bridge := newLiveBridge(context.Background(), Config{Endpoint: wsURL}, nil, aiclient.ForAPIKey("dummy-key-r94"), "env", outCh)
	defer func() {
		bridge.Close()
		outCh.Close()
	}()

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- bridge.Start(ctx, DefaultVoice, "collection")
	}()
	select {
	case <-startedDial:
		cancel()
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("timed out waiting for dial")
	}
	<-errCh

	bridge.mu.Lock()
	sCtx := bridge.sessionCtx
	sCancel := bridge.sessionCancel
	conn := bridge.conn
	bridge.mu.Unlock()
	if conn != nil && (sCtx == nil || sCancel == nil) {
		t.Fatalf("active conn must have live sessionCtx/sessionCancel")
	}
	if conn == nil && (sCtx != nil || sCancel != nil) {
		t.Fatalf("expected canceled Start without active conn to clear sessionCtx/sessionCancel")
	}
}

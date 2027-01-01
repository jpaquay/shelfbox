package voice

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/jpaquay/shelfbox/internal/aiclient"
)

func TestVoiceHardenR64_StartAbortsPromptlyOnCallerContextCancel(t *testing.T) {
	t.Parallel()

	entered := make(chan struct{})
	release := make(chan struct{})
	defer close(release)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-entered:
		default:
			close(entered)
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
		http.Error(w, "slow upstream", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	outCh := newOutChannel(16)
	bridge := newLiveBridge(
		context.Background(),
		Config{Endpoint: "ws" + strings.TrimPrefix(srv.URL, "http"), Model: DefaultModel, Voice: DefaultVoice},
		nil,
		aiclient.ForAPIKey("dummy-key-r64"),
		"settings",
		outCh,
	)
	defer bridge.Close()

	callCtx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- bridge.Start(callCtx, "Puck", "collection")
	}()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for upstream dial")
	}
	cancel()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled from Start, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Start did not abort promptly when caller context was canceled during dial")
	}
}

func TestVoiceHardenR64_GoAwayReconnectLimitResetsOnNewSession(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		ctx := r.Context()
		if _, _, err := conn.Read(ctx); err != nil {
			return
		}
		if err := conn.Write(ctx, websocket.MessageText, []byte(`{"setupComplete":{}}`)); err != nil {
			return
		}
		_, _, _ = conn.Read(ctx)
	}))
	defer srv.Close()

	outCh := newOutChannel(32)
	bridge := newLiveBridge(
		context.Background(),
		Config{Endpoint: "ws" + strings.TrimPrefix(srv.URL, "http"), Model: DefaultModel, Voice: DefaultVoice},
		nil,
		aiclient.ForAPIKey("dummy-key-r64"),
		"settings",
		outCh,
	)
	defer bridge.Close()

	if err := bridge.Start(context.Background(), "Puck", "collection"); err != nil {
		t.Fatalf("initial Start failed: %v", err)
	}
	bridge.mu.Lock()
	bridge.goAwayReconnects = maxGoAwayReconnects
	bridge.mu.Unlock()

	bridge.Stop()
	bridge.mu.Lock()
	afterStop := bridge.goAwayReconnects
	bridge.mu.Unlock()
	if afterStop != 0 {
		t.Fatalf("expected goAwayReconnects reset to 0 on Stop, got %d", afterStop)
	}

	if err := bridge.Start(context.Background(), "Aoede", "collection"); err != nil {
		t.Fatalf("re-Start after Stop failed: %v", err)
	}
	bridge.mu.Lock()
	bridge.goAwayReconnects = maxGoAwayReconnects
	epoch := bridge.epoch
	bridge.mu.Unlock()

	// Starting a brand-new session with a different voice also resets the counter.
	if err := bridge.Start(context.Background(), "Kore", "scan"); err != nil {
		t.Fatalf("voice switch Start failed: %v", err)
	}
	bridge.mu.Lock()
	afterRestart := bridge.goAwayReconnects
	newEpoch := bridge.epoch
	bridge.mu.Unlock()
	if newEpoch <= epoch {
		t.Fatalf("expected epoch to advance on voice switch: old=%d new=%d", epoch, newEpoch)
	}
	if afterRestart != 0 {
		t.Fatalf("expected goAwayReconnects reset to 0 on fresh Start, got %d", afterRestart)
	}
}

func TestVoiceHardenR64_HandleWSReleasesReservationOnStartFailure(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "upstream down", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	var releaseCalls, commitCalls atomic.Int32
	released := make(chan struct{}, 2)

	svc := NewService(Config{
		Endpoint: "ws" + strings.TrimPrefix(srv.URL, "http"),
		ReserveTarget: func(_ context.Context, _ *http.Request) (aiclient.Target, string, func(), func(), int, string, string) {
			commit := func() { commitCalls.Add(1) }
			release := func() {
				releaseCalls.Add(1)
				select {
				case released <- struct{}{}:
				default:
				}
			}
			return aiclient.ForAPIKey("dummy-key-r64"), "settings", commit, release, 0, "", ""
		},
	}, nil)

	wsSrv := httptest.NewServer(http.HandlerFunc(svc.HandleWS))
	defer wsSrv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	clientConn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(wsSrv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial client ws: %v", err)
	}
	defer clientConn.Close(websocket.StatusNormalClosure, "")

	readUntil := func(substr string) {
		for {
			_, raw, rErr := clientConn.Read(ctx)
			if rErr != nil {
				t.Fatalf("read waiting for %q: %v", substr, rErr)
			}
			if strings.Contains(string(raw), substr) {
				return
			}
		}
	}

	readUntil(`"state":"idle"`)
	if err := clientConn.Write(ctx, websocket.MessageText, []byte(`{"type":"START","voice":"Puck","route":"collection"}`)); err != nil {
		t.Fatalf("send START: %v", err)
	}
	readUntil(`"type":"ERROR"`)

	// Reservation must be released immediately while the client WS is still open.
	select {
	case <-released:
	case <-time.After(2 * time.Second):
		t.Fatal("expected quota reservation releaseFn to be called immediately on Start failure")
	}
	if commitCalls.Load() != 0 {
		t.Fatalf("expected 0 commit calls on Start failure, got %d", commitCalls.Load())
	}
	if got := releaseCalls.Load(); got != 1 {
		t.Fatalf("expected 1 release call on Start failure, got %d", got)
	}
}

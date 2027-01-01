package voice

import (
	"context"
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

func TestVoiceHardenR59_StartFailureStaleEpochDoesNotEmitIdleStatus(t *testing.T) {
	t.Parallel()

	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	var firstHit atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if firstHit.CompareAndSwap(false, true) {
			close(firstEntered)
			<-releaseFirst
			http.Error(w, "upstream busy", http.StatusServiceUnavailable)
			return
		}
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

	ep := "ws" + strings.TrimPrefix(srv.URL, "http")
	outCh := newOutChannel(32)
	bridge := newLiveBridge(
		context.Background(),
		Config{Endpoint: ep, Model: DefaultModel, Voice: DefaultVoice},
		nil,
		aiclient.ForAPIKey("dummy-key-r59"),
		"settings",
		outCh,
	)
	defer bridge.Close()

	firstDone := make(chan error, 1)
	go func() {
		firstDone <- bridge.Start(context.Background(), "Puck", "collection")
	}()

	<-firstEntered

	// Supersede the in-flight first Start with a healthy second Start.
	if err := bridge.Start(context.Background(), "Aoede", "scan"); err != nil {
		close(releaseFirst)
		t.Fatalf("second Start failed: %v", err)
	}

	close(releaseFirst)
	if err := <-firstDone; err == nil {
		t.Fatal("expected first Start to fail")
	}

	outCh.Close()
	var statuses []string
	for {
		f, ok := outCh.Pop()
		if !ok {
			break
		}
		msg := string(f.data)
		if strings.Contains(msg, `"type":"STATUS"`) {
			statuses = append(statuses, msg)
		}
	}
	if len(statuses) == 0 {
		t.Fatal("expected status frames")
	}
	last := statuses[len(statuses)-1]
	if strings.Contains(last, `"state":"idle"`) {
		t.Fatalf("stale failed Start clobbered active session with idle status; statuses=%v", statuses)
	}
	if !strings.Contains(last, `"state":"ready"`) || !strings.Contains(last, `"detail":"Aoede"`) {
		t.Fatalf("expected final status to remain ready/Aoede, got %s (all=%v)", last, statuses)
	}
}

func TestVoiceHardenR59_DeniedRestartStopsPreviousSession(t *testing.T) {
	t.Parallel()

	upstreamClosed := make(chan struct{})
	var closeOnce sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() {
			closeOnce.Do(func() { close(upstreamClosed) })
			_ = conn.Close(websocket.StatusNormalClosure, "")
		}()
		ctx := r.Context()
		if _, _, err := conn.Read(ctx); err != nil {
			return
		}
		if err := conn.Write(ctx, websocket.MessageText, []byte(`{"setupComplete":{}}`)); err != nil {
			return
		}
		for {
			if _, _, err := conn.Read(ctx); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	var reserveCalls atomic.Int32
	svc := NewService(Config{
		Endpoint: "ws" + strings.TrimPrefix(srv.URL, "http"),
		ReserveTarget: func(_ context.Context, _ *http.Request) (aiclient.Target, string, func(), func(), int, string, string) {
			if reserveCalls.Add(1) == 1 {
				return aiclient.ForAPIKey("dummy-key-r59"), "settings", nil, nil, 0, "", ""
			}
			return aiclient.Target{}, "", nil, nil, http.StatusTooManyRequests, "VOICE_QUOTA_EXCEEDED", "quota reached"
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

	readUntil := func(substr string) string {
		for {
			_, raw, rErr := clientConn.Read(ctx)
			if rErr != nil {
				t.Fatalf("read waiting for %q: %v", substr, rErr)
			}
			if strings.Contains(string(raw), substr) {
				return string(raw)
			}
		}
	}

	readUntil(`"state":"idle"`)
	if err := clientConn.Write(ctx, websocket.MessageText, []byte(`{"type":"START","voice":"Puck","route":"collection"}`)); err != nil {
		t.Fatalf("send first START: %v", err)
	}
	readUntil(`"state":"ready"`)

	if err := clientConn.Write(ctx, websocket.MessageText, []byte(`{"type":"START","voice":"Puck","route":"collection"}`)); err != nil {
		t.Fatalf("send second START: %v", err)
	}
	readUntil(`"code":"VOICE_QUOTA_EXCEEDED"`)

	select {
	case <-upstreamClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("expected previous upstream session to be stopped after denied re-START")
	}
}

package voice

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/jpaquay/shelfbox/internal/aiclient"
)

func TestVoiceHardenR79_StartReconnectsWhenTargetOrKeySourceChangesSameVoice(t *testing.T) {
	t.Parallel()

	type dialRecord struct {
		apiKey       string
		resumeHandle string
	}
	var (
		mu      sync.Mutex
		records []dialRecord
	)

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
		records = append(records, dialRecord{
			apiKey:       r.Header.Get("x-goog-api-key"),
			resumeHandle: setup.Setup.SessionResumption.Handle,
		})
		mu.Unlock()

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
	bridge := newLiveBridge(context.Background(), Config{Endpoint: wsURL}, nil, aiclient.ForAPIKey("dummy-key-alpha"), "env", outCh)
	defer func() {
		bridge.Close()
		outCh.Close()
	}()

	if err := bridge.Start(context.Background(), DefaultVoice, "collection"); err != nil {
		t.Fatalf("first Start failed: %v", err)
	}
	bridge.mu.Lock()
	bridge.resumeHandle = "handle-from-alpha"
	bridge.mu.Unlock()

	// Switching target/keySource on the same voice must dial a fresh upstream connection without reusing the old resume handle.
	bridge.SetTarget(aiclient.ForAPIKey("dummy-key-beta"), "settings")
	if err := bridge.Start(context.Background(), DefaultVoice, "collection"); err != nil {
		t.Fatalf("second Start after SetTarget failed: %v", err)
	}

	mu.Lock()
	got := append([]dialRecord(nil), records...)
	mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("expected 2 upstream dials after target change, got %d (%+v)", len(got), got)
	}
	if got[0].apiKey != "dummy-key-alpha" || got[1].apiKey != "dummy-key-beta" {
		t.Fatalf("unexpected dial api keys: %+v", got)
	}
	if got[1].resumeHandle != "" {
		t.Fatalf("expected resume handle cleared across target change, got %q", got[1].resumeHandle)
	}
}

func TestVoiceHardenR79_SessionResumptionFalseClearsResumeHandle(t *testing.T) {
	t.Parallel()

	sendFalse := make(chan struct{})
	done := make(chan struct{})
	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"sessionResumptionUpdate":{"newHandle":"resume-handle-r79","resumable":true}}`))
		<-sendFalse
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"sessionResumptionUpdate":{"resumable":false}}`))
		<-done
		_ = conn.Close(websocket.StatusNormalClosure, "done")
	}))
	defer upSrv.Close()

	wsURL := "ws" + strings.TrimPrefix(upSrv.URL, "http")
	conn, _, err := websocket.Dial(context.Background(), wsURL, nil)
	if err != nil {
		t.Fatalf("dial stub: %v", err)
	}
	defer conn.CloseNow()

	outCh := newOutChannel(8)
	bridge := newLiveBridge(context.Background(), Config{}, nil, aiclient.ForAPIKey("dummy-key-r79"), "env", outCh)
	sessionCtx, sessionCancel := context.WithCancel(context.Background())

	bridge.mu.Lock()
	bridge.conn = conn
	bridge.epoch = 1
	bridge.sessionCtx = sessionCtx
	bridge.sessionCancel = sessionCancel
	bridge.wg.Add(1)
	bridge.mu.Unlock()

	go bridge.readUpstreamLoop(conn, 1, sessionCtx)

	deadline := time.Now().Add(2 * time.Second)
	sawHandle := false
	for time.Now().Before(deadline) {
		bridge.mu.Lock()
		h := bridge.resumeHandle
		bridge.mu.Unlock()
		if h == "resume-handle-r79" {
			sawHandle = true
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !sawHandle {
		close(sendFalse)
		close(done)
		bridge.Close()
		outCh.Close()
		t.Fatal("expected resumable:true update to populate resumeHandle")
	}
	close(sendFalse)

	deadline = time.Now().Add(2 * time.Second)
	sawCleared := false
	for time.Now().Before(deadline) {
		bridge.mu.Lock()
		h := bridge.resumeHandle
		bridge.mu.Unlock()
		if h == "" {
			sawCleared = true
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(done)
	bridge.Close()
	outCh.Close()

	if !sawCleared {
		t.Fatal("expected resumable:false update to clear resumeHandle")
	}
}

func TestVoiceHardenR79_ConcurrentTargetChangeAndResumptionRace(t *testing.T) {
	t.Parallel()

	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		_, _, err = conn.Read(r.Context())
		if err != nil {
			return
		}
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"setupComplete":{}}`))
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"sessionResumptionUpdate":{"newHandle":"h1","resumable":true}}`))
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"sessionResumptionUpdate":{"resumable":false}}`))
		time.Sleep(20 * time.Millisecond)
		_ = conn.Close(websocket.StatusNormalClosure, "ok")
	}))
	defer upSrv.Close()

	wsURL := "ws" + strings.TrimPrefix(upSrv.URL, "http")
	outCh := newOutChannel(32)
	bridge := newLiveBridge(context.Background(), Config{Endpoint: wsURL}, nil, aiclient.ForAPIKey("dummy-key-0"), "env", outCh)
	defer func() {
		bridge.Close()
		outCh.Close()
	}()

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			key := "dummy-key-a"
			src := "env"
			if id%2 == 1 {
				key = "dummy-key-b"
				src = "settings"
			}
			bridge.SetTarget(aiclient.ForAPIKey(key), src)
			_ = bridge.Start(context.Background(), DefaultVoice, "collection")
			bridge.Stop()
		}(i)
	}
	wg.Wait()
}

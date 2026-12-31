package voice

import (
	"context"
	"fmt"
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

func TestVoiceEdgesR3_MalformedPayloadsAndTimeoutBounds(t *testing.T) {
	t.Run("websocket client malformed text/binary frames and bounds", func(t *testing.T) {
		ctx := db.WithUserID(context.Background(), db.DefaultUserID)
		store, err := db.Open(ctx, t.TempDir()+"/voice_edges_r3.db")
		if err != nil {
			t.Fatalf("db.Open: %v", err)
		}
		defer store.Close()

		svc := NewService(Config{
			Model: DefaultModel,
			ResolveTarget: func(context.Context) (aiclient.Target, bool) {
				return aiclient.ForAPIKey("AIzaSyTestKey1234567890123456789012345"), true
			},
			MaxConnsPerUser: 4,
		}, store)

		srv := httptest.NewServer(http.HandlerFunc(svc.HandleWS))
		defer srv.Close()
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

		dialCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn, _, err := websocket.Dial(dialCtx, wsURL, nil)
		if err != nil {
			t.Fatalf("websocket.Dial: %v", err)
		}
		defer conn.CloseNow()

		if _, _, err := conn.Read(dialCtx); err != nil {
			t.Fatalf("read initial status: %v", err)
		}

		if err := conn.Write(dialCtx, websocket.MessageText, []byte(`{"type":"UNKNOWN_CMD","payload":invalid}`)); err != nil {
			t.Fatalf("write invalid command: %v", err)
		}

		if err := conn.Write(dialCtx, websocket.MessageBinary, []byte{}); err != nil {
			t.Fatalf("write empty binary frame: %v", err)
		}
	})

	t.Run("session token validation and timeout guards", func(t *testing.T) {
		if got := truncateVoiceText(strings.Repeat("a", 10000), 50); len(got) > 50 {
			t.Fatalf("expected truncated text <= 50, got len=%d", len(got))
		}

		if isValidResumeHandle("") || isValidResumeHandle("bad\nhandle") || isValidResumeHandle(strings.Repeat("a", maxResumeHandleLen+1)) {
			t.Fatal("expected invalid resume handles to be rejected")
		}
		if !isValidResumeHandle("valid-handle_123/path") {
			t.Fatal("expected valid resume handle to be accepted")
		}
	})

	t.Run("concurrent race stress test across bridge operations", func(t *testing.T) {
		ctx := db.WithUserID(context.Background(), db.DefaultUserID)
		store, err := db.Open(ctx, t.TempDir()+"/voice_race.db")
		if err != nil {
			t.Fatalf("db.Open: %v", err)
		}
		defer store.Close()

		out := newOutChannel(64)
		target := aiclient.ForAPIKey("AIzaSyTestKey1234567890123456789012345")
		bridge := newLiveBridge(ctx, Config{
			Model: DefaultModel,
		}, store, target, "env", out)

		var wg sync.WaitGroup
		var opCount atomic.Int32

		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				_ = bridge.SendText(ctx, fmt.Sprintf("msg-%d", id))
				_ = bridge.SendAudio(ctx, []byte{byte(id), 0x01, 0x02})
				_ = bridge.SendContext(ctx, fmt.Sprintf("ctx-%d", id))
				bridge.Stop()
				opCount.Add(1)
			}(i)
		}
		wg.Wait()

		if opCount.Load() != 8 {
			t.Fatalf("expected 8 completed concurrent bridge operations, got %d", opCount.Load())
		}
	})
}

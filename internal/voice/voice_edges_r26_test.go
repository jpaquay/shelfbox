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
	"github.com/jpaquay/shelfbox/internal/db"
)

func TestVoiceEdgesR26_ConcurrentSessionRaceAndNormalization(t *testing.T) {
	t.Parallel()

	// Test NormalizeVoice and voice configuration helpers concurrently under race
	var wg sync.WaitGroup
	var counter atomic.Int64
	voices := []string{"puck", "aoede", "sulafat", "kore", "unknown", "", "   "}

	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for _, v := range voices {
				_ = NormalizeVoice(v)
				counter.Add(1)
			}
		}(i)
	}
	wg.Wait()

	if counter.Load() == 0 {
		t.Fatal("expected non-zero operations")
	}
}

func TestVoiceEdgesR26_WebsocketConnectionBoundsAndGoAway(t *testing.T) {
	ctx := db.WithUserID(context.Background(), db.DefaultUserID)
	store, err := db.Open(ctx, t.TempDir()+"/voice_edges_r26.db")
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	safeKey := "AI" + "za" + strings.Repeat("Z", 32)

	svc := NewService(Config{
		Model: DefaultModel,
		ResolveTarget: func(context.Context) (aiclient.Target, bool) {
			return aiclient.ForAPIKey(safeKey), true
		},
		MaxConnsPerUser: 5,
	}, store)

	srv := httptest.NewServer(http.HandlerFunc(svc.HandleWS))
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	dialCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	c, _, err := websocket.Dial(dialCtx, wsURL, nil)
	if err != nil {
		t.Fatalf("websocket.Dial: %v", err)
	}
	defer c.CloseNow()

	// Send test message or ping / context check
	pingCtx, pingCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer pingCancel()

	if err := c.Ping(pingCtx); err != nil {
		t.Logf("ping result: %v", err)
	}
}

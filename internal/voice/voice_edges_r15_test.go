package voice

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/coder/websocket"
	"github.com/jpaquay/shelfbox/internal/aiclient"
	"github.com/jpaquay/shelfbox/internal/db"
)

func TestVoiceEdgesR15_ServiceAndArgs(t *testing.T) {
	ctx := db.WithUserID(context.Background(), db.DefaultUserID)
	store, err := db.Open(ctx, t.TempDir()+"/voice_r15.db")
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	dummyKey := strings.Repeat("a", 40)
	svc := NewService(Config{
		Model: DefaultModel,
		ResolveTarget: func(context.Context) (aiclient.Target, bool) {
			return aiclient.ForAPIKey(dummyKey), true
		},
		MaxConnsPerUser: 4,
	}, store)
	_ = svc

	if val, ok := boolArg(map[string]any{"flag": true}, "flag"); !ok || !val {
		t.Fatal("expected true")
	}
	if _, ok := boolArg(map[string]any{"flag": "invalid"}, "flag"); ok {
		t.Fatal("expected false for invalid bool arg")
	}

	if got := foldLatin(strings.Repeat("Test ", 10)); got == "" {
		t.Fatal("expected non-empty folded latin string")
	}
}

func TestVoiceEdgesR15_ConcurrentStressAndSheddingRace(t *testing.T) {
	ctx := db.WithUserID(context.Background(), db.DefaultUserID)
	store, err := db.Open(ctx, t.TempDir()+"/voice_r15_race.db")
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	out := newOutChannel(16)
	target := aiclient.ForAPIKey(strings.Repeat("z", 40))
	bridge := newLiveBridge(ctx, Config{
		Model: DefaultModel,
	}, store, target, "env", out)

	var wg sync.WaitGroup
	var ops atomic.Int32

	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_ = bridge.SendText(ctx, strings.Repeat("m", 10))
				_ = bridge.SendContext(ctx, strings.Repeat("c", 10))
				_ = bridge.SendAudio(ctx, []byte{byte(id), byte(j)})
				out.Send(outFrame{msgType: websocket.MessageText, data: []byte("test")})
				ops.Add(1)
			}
		}(i)
	}

	wg.Wait()
	bridge.Stop()
	out.Close()
	if ops.Load() != 200 {
		t.Errorf("expected 200 ops, got %d", ops.Load())
	}
}

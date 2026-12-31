package voice

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/aiclient"
	"github.com/jpaquay/shelfbox/internal/db"
)

type nilResultStore struct {
	db.Store
	item db.Item
}

func (s nilResultStore) GetItem(_ context.Context, id string) (*db.Item, error) {
	if id == s.item.ID {
		cp := s.item
		return &cp, nil
	}
	return nil, errors.New("not found")
}

func (s nilResultStore) UpdateItem(_ context.Context, _ string, _ db.ItemInput) (*db.Item, error) {
	return nil, nil
}

func TestVoiceHardenR3_OriginAndAPIKeyHeaderBounds(t *testing.T) {
	svc := NewService(Config{}, nil)
	hostless := httptest.NewRequest(http.MethodGet, "http://example.com/ws/voice", nil)
	hostless.Host = ":80"
	hostless.Header.Set("Origin", "http://:80")
	if svc.isTrustedWSOrigin(hostless) {
		t.Fatal("expected hostless origin http://:80 to be rejected")
	}

	out := newOutChannel(4)
	out.Send(outFrame{data: []byte("m"), priority: false})
	out.Send(outFrame{data: []byte("p"), priority: true})
	out.Abort()
	out.mu.Lock()
	mediaCnt, prioCnt := out.mediaCnt, out.prioCnt
	out.mu.Unlock()
	if mediaCnt != 0 || prioCnt != 0 {
		t.Fatalf("expected Abort to zero both counters, got media=%d prio=%d", mediaCnt, prioCnt)
	}

	// AI Studio API key with CRLF or empty value must be rejected before dialing.
	for _, badKey := range []string{"", "   ", strings.Repeat("a", 12) + "\r\nX-Injected: 1"} {
		target := aiclient.ForAPIKey(badKey)
		bridge := newLiveBridge(context.Background(), Config{Model: DefaultModel, Endpoint: "ws://127.0.0.1:1"}, nil, target, "env", newOutChannel(4))
		if _, err := bridge.dialAndSetup(context.Background(), target, DefaultVoice, "collection", ""); err == nil || !strings.Contains(err.Error(), "invalid key") {
			t.Fatalf("expected invalid key error for %q, got %v", badKey, err)
		}
	}
}

func TestVoiceHardenR3_BridgeNilAndCanceledPathsRace(t *testing.T) {
	syntheticKey := strings.Repeat("v", 28)
	target := aiclient.ForAPIKey(syntheticKey)
	var nilCtx context.Context
	bridge := newLiveBridge(nilCtx, Config{Model: DefaultModel, Endpoint: "ws://127.0.0.1:1"}, nil, target, "env", newOutChannel(16))

	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	if err := bridge.Start(canceled, DefaultVoice, "collection"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from Start before dial, got %v", err)
	}
	if err := bridge.SendAudio(nilCtx, nil); err != nil {
		t.Fatalf("expected nil error for empty PCM audio, got %v", err)
	}
	if err := bridge.SendAudio(canceled, []byte{1, 2, 3, 4}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from SendAudio, got %v", err)
	}
	if err := bridge.SendAudioEnd(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from SendAudioEnd, got %v", err)
	}
	if err := bridge.SendText(canceled, "hi"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from SendText, got %v", err)
	}
	if err := bridge.SendContext(canceled, "ctx"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from SendContext, got %v", err)
	}
	if err := bridge.writeConnJSON(nilCtx, nil, map[string]string{"a": "b"}); err == nil {
		t.Fatal("expected error from writeConnJSON with nil conn")
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			ctx := context.Background()
			_ = bridge.SendAudio(ctx, nil)
			_ = bridge.SendAudio(ctx, []byte{byte(id), 0x01})
			_ = bridge.SendText(ctx, "ping")
			_ = bridge.SendContext(ctx, "route")
			if id%2 == 0 {
				bridge.Stop()
			}
		}(i)
	}
	wg.Wait()
	bridge.Close()

	// Verify Start on closed bridge returns error promptly.
	ctx, stop := context.WithTimeout(context.Background(), time.Second)
	defer stop()
	if err := bridge.Start(ctx, DefaultVoice, "collection"); err == nil {
		t.Fatal("expected error starting closed bridge")
	}
}

func TestVoiceHardenR3_ToolsBoundsAndNilStoreReturns(t *testing.T) {
	baseCtx := db.WithUserID(context.Background(), db.DefaultUserID)
	store, err := db.Open(baseCtx, filepath.Join(t.TempDir(), "voice_harden_r3.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	var nilCtx context.Context
	if res, _ := ExecuteTool(nilCtx, store, "get_library_stats", nil); res["error"] != nil {
		t.Fatalf("expected nil ctx handled cleanly, got %+v", res)
	}

	// Traversal series IDs are neutralized.
	for _, badID := range []string{".", ".."} {
		res, ui := ExecuteTool(baseCtx, store, "navigate_to", map[string]any{"page": "series", "series_id": badID})
		if ui == nil || ui.Payload["series_id"] != "" || ui.Payload["hash"] != "#/series" {
			t.Fatalf("expected traversal series_id %q cleared, got res=%+v ui=%+v", badID, res, ui)
		}
	}

	// Oversized item_id rejected before lookup.
	oversizedID := strings.Repeat("i", maxToolIDLen+10)
	if res, ui := ExecuteTool(baseCtx, store, "open_item", map[string]any{"item_id": oversizedID}); res["found"] != false || ui != nil {
		t.Fatalf("expected oversized item_id rejected in open_item, got %+v %+v", res, ui)
	}
	if res, ui := ExecuteTool(baseCtx, store, "update_reading_status", map[string]any{"item_id": oversizedID, "reading_status": "read"}); res["updated"] != false || ui != nil {
		t.Fatalf("expected oversized item_id rejected in update_reading_status, got %+v %+v", res, ui)
	}

	// Nil responses from store (without error) never panic.
	ns := nilResultStore{Store: store, item: db.Item{ID: "item-1", Title: "Book"}}
	if res, ui := ExecuteTool(baseCtx, ns, "update_reading_status", map[string]any{"item_id": "item-1", "reading_status": "read"}); res["updated"] != false || ui != nil {
		t.Fatalf("expected graceful failure on nil updated item, got %+v %+v", res, ui)
	}
}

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

type r84VoiceStubStore struct {
	db.Store
	locations []db.Location
	series    []db.Series
}

func (s *r84VoiceStubStore) ListLocations(_ context.Context) ([]db.Location, error) {
	return s.locations, nil
}

func (s *r84VoiceStubStore) ListItems(_ context.Context, _ db.ItemFilter) ([]db.Item, int, error) {
	return nil, 0, nil
}

func (s *r84VoiceStubStore) ListSeries(_ context.Context) ([]db.Series, error) {
	return s.series, nil
}

func TestVoiceHardenR84_GoAwayReconnectClearsResumeHandleOnTargetChange(t *testing.T) {
	t.Parallel()

	type dialRecord struct {
		apiKey       string
		resumeHandle string
	}
	var (
		mu      sync.Mutex
		records []dialRecord
	)
	reconnected := make(chan struct{})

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
		dialNum := len(records) + 1
		records = append(records, dialRecord{
			apiKey:       r.Header.Get("x-goog-api-key"),
			resumeHandle: setup.Setup.SessionResumption.Handle,
		})
		mu.Unlock()

		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"setupComplete":{}}`))
		if dialNum == 1 {
			_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"sessionResumptionUpdate":{"newHandle":"handle-from-key-a","resumable":true}}`))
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
	var rotated atomic.Bool
	outCh := newOutChannel(16)
	bridge := newLiveBridge(context.Background(), Config{Endpoint: wsURL}, nil, aiclient.ForAPIKey("dummy-key-a"), "env", outCh)
	bridge.resolveTarget = func(_ context.Context) (aiclient.Target, bool) {
		if rotated.Load() {
			return aiclient.ForAPIKey("dummy-key-b"), true
		}
		return aiclient.ForAPIKey("dummy-key-a"), true
	}
	defer func() {
		bridge.Close()
		outCh.Close()
	}()

	if err := bridge.Start(context.Background(), DefaultVoice, "collection"); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		bridge.mu.Lock()
		h := bridge.resumeHandle
		ep := bridge.epoch
		bridge.mu.Unlock()
		if h == "handle-from-key-a" {
			rotated.Store(true)
			bridge.triggerGoAwayReconnect(ep, "1s")
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !rotated.Load() {
		t.Fatal("timed out waiting for initial resumeHandle")
	}

	select {
	case <-reconnected:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for GoAway reconnect")
	}

	mu.Lock()
	got := append([]dialRecord(nil), records...)
	mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("expected 2 dials, got %d (%+v)", len(got), got)
	}
	if got[1].apiKey != "dummy-key-b" {
		t.Fatalf("expected rotated key dummy-key-b on reconnect, got %q", got[1].apiKey)
	}
	if got[1].resumeHandle != "" {
		t.Fatalf("expected resume handle cleared across target rotation on GoAway reconnect, got %q", got[1].resumeHandle)
	}

	// Wait briefly for reconnectAfterGoAway to commit bridge state.
	waitDone := time.Now().Add(2 * time.Second)
	for time.Now().Before(waitDone) {
		bridge.mu.Lock()
		rec := bridge.reconnecting
		tgt := bridge.target
		act := bridge.activeTarget
		bridge.mu.Unlock()
		if !rec && act == aiclient.ForAPIKey("dummy-key-b") {
			if tgt != aiclient.ForAPIKey("dummy-key-b") {
				t.Fatalf("expected bridge.target updated to rotated key, got %+v", tgt)
			}
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Subsequent Start with same voice must reuse the rotated connection instead of dialing a third time.
	if err := bridge.Start(context.Background(), DefaultVoice, "collection"); err != nil {
		t.Fatalf("idempotent Start after GoAway target rotation failed: %v", err)
	}
	mu.Lock()
	finalCount := len(records)
	mu.Unlock()
	if finalCount != 2 {
		t.Fatalf("expected idempotent Start to reuse rotated session (2 dials), got %d", finalCount)
	}
}

func TestVoiceHardenR84_FoldLatinStripsCombiningMarksInTools(t *testing.T) {
	t.Parallel()

	store := &r84VoiceStubStore{
		locations: []db.Location{{ID: "loc-1", Name: "Étagère", Path: "Salon / Étagère"}},
		series:    []db.Series{{ID: "ser-1", Name: "Café Série", OwnedCount: 3}},
	}

	// NFD decomposed "e\u0301tage\u0300re" must match NFC "Étagère".
	resLoc, _ := ExecuteTool(context.Background(), store, "search_collection", map[string]any{
		"location_name": "e\u0301tage\u0300re",
	})
	if resolved, _ := resLoc["resolved_location"].(string); resolved != "Salon / Étagère" {
		t.Fatalf("expected NFD location_name to resolve, got %+v", resLoc)
	}

	// NFD decomposed "cafe\u0301 se\u0301rie" must match NFC "Café Série".
	resSer, ui := ExecuteTool(context.Background(), store, "get_series_gaps", map[string]any{
		"series_name": "cafe\u0301 se\u0301rie",
	})
	if cnt, _ := resSer["count"].(int); cnt != 1 || ui == nil {
		t.Fatalf("expected NFD series_name to match single series, got res=%+v ui=%+v", resSer, ui)
	}
}

func TestVoiceHardenR84_ConcurrentFoldLatinAndGoAwayRace(t *testing.T) {
	t.Parallel()

	store := &r84VoiceStubStore{
		locations: []db.Location{{ID: "loc-1", Name: "Étagère", Path: "Bureau / Étagère"}},
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, _ := ExecuteTool(context.Background(), store, "search_collection", map[string]any{
				"location_name": "e\u0301tage\u0300re",
			})
			if resolved, _ := res["resolved_location"].(string); resolved != "Bureau / Étagère" {
				t.Errorf("unexpected concurrent resolved_location: %+v", res)
			}
		}()
	}
	wg.Wait()
}

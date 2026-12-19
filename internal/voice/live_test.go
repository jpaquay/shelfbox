package voice

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/jpaquay/shelfbox/internal/db"
)

func TestExecuteToolsAgainstStore(t *testing.T) {
	ctx := db.WithUserID(context.Background(), db.DefaultUserID)
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "voice.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	loc, err := store.CreateLocation(ctx, "Living Room", "", "")
	if err != nil {
		t.Fatalf("CreateLocation: %v", err)
	}
	_, err = store.CreateItem(ctx, db.ItemInput{
		Title:         "Astérix le Gaulois",
		SeriesName:    "Astérix",
		VolumeNumber:  "1",
		Authors:       "René Goscinny",
		ItemType:      "comic",
		LocationID:    loc.ID,
		ReadingStatus: "read",
	})
	if err != nil {
		t.Fatalf("CreateItem 1: %v", err)
	}
	_, err = store.CreateItem(ctx, db.ItemInput{
		Title:         "La Serpe d'or",
		SeriesName:    "Astérix",
		VolumeNumber:  "3",
		Authors:       "René Goscinny",
		ItemType:      "comic",
		LocationID:    loc.ID,
		ReadingStatus: "unread",
	})
	if err != nil {
		t.Fatalf("CreateItem 3: %v", err)
	}

	// 1. Stats
	res, _ := ExecuteTool(ctx, store, "get_library_stats", nil)
	if res["total_items"] != 2 {
		t.Fatalf("expected total_items=2, got %+v", res)
	}

	// 2. Search collection + location name resolution
	res, ui := ExecuteTool(ctx, store, "search_collection", map[string]any{
		"query":         "Astérix",
		"location_name": "living",
	})
	if res["total"] != 2 || ui == nil || ui.Action != "filter_collection" {
		t.Fatalf("unexpected search_collection result: res=%+v ui=%+v", res, ui)
	}

	// 3. Series gaps
	res, ui = ExecuteTool(ctx, store, "get_series_gaps", map[string]any{"series_name": "Astérix"})
	if res["count"] != 1 || ui == nil || ui.Action != "navigate" {
		t.Fatalf("unexpected get_series_gaps result: res=%+v ui=%+v", res, ui)
	}

	// 4. Open item & update reading status
	res, ui = ExecuteTool(ctx, store, "open_item", map[string]any{"title_query": "Serpe"})
	if res["found"] != true || ui == nil || ui.Action != "open_item" {
		t.Fatalf("unexpected open_item result: res=%+v ui=%+v", res, ui)
	}

	res, ui = ExecuteTool(ctx, store, "update_reading_status", map[string]any{
		"title_query":    "Serpe",
		"reading_status": "reading",
	})
	if res["updated"] != true || res["reading_status"] != "reading" || ui == nil || ui.Action != "refresh" {
		t.Fatalf("unexpected update_reading_status result: res=%+v ui=%+v", res, ui)
	}

	// 5. Theme & Quick Add & Navigate
	_, ui = ExecuteTool(ctx, store, "set_theme", map[string]any{"theme": "dark"})
	if ui == nil || ui.Action != "set_theme" || ui.Payload["theme"] != "dark" {
		t.Fatalf("unexpected set_theme ui: %+v", ui)
	}
	_, ui = ExecuteTool(ctx, store, "open_quick_add", map[string]any{"isbn": "9782012101333"})
	if ui == nil || ui.Action != "open_quick_add" {
		t.Fatalf("unexpected open_quick_add ui: %+v", ui)
	}
}

func TestGeminiLiveWebSocketBridgeWithToolCall(t *testing.T) {
	ctx := db.WithUserID(context.Background(), db.DefaultUserID)
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "bridge.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	_, _ = store.CreateItem(ctx, db.ItemInput{Title: "Tintin au Tibet", SeriesName: "Tintin", VolumeNumber: "20", ItemType: "comic"})

	var gotSetupModel string
	var gotToolResponseName string
	var gotInputAudio bool

	mockGemini := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-goog-api-key") != "test-key" {
			http.Error(w, "missing api key", http.StatusUnauthorized)
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")

		// 1. Read setup
		_, setupRaw, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		var setup map[string]any
		_ = json.Unmarshal(setupRaw, &setup)
		if sMap, ok := setup["setup"].(map[string]any); ok {
			if m, ok := sMap["model"].(string); ok {
				gotSetupModel = m
			}
		}

		// 2. Reply setupComplete
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"setupComplete":{}}`))

		// 3. Read audio chunk from client
		_, msgRaw, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		if strings.Contains(string(msgRaw), "realtimeInput") {
			gotInputAudio = true
		}

		// 4. Ask client bridge to execute get_library_stats tool
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{
			"toolCall": {
				"functionCalls": [{"id": "call-1", "name": "get_library_stats", "args": {}}]
			}
		}`))

		// 5. Read toolResponse back from ShelfBox bridge
		_, toolRespRaw, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		var tr struct {
			ToolResponse struct {
				FunctionResponses []struct {
					Name string `json:"name"`
				} `json:"functionResponses"`
			} `json:"toolResponse"`
		}
		_ = json.Unmarshal(toolRespRaw, &tr)
		if len(tr.ToolResponse.FunctionResponses) > 0 {
			gotToolResponseName = tr.ToolResponse.FunctionResponses[0].Name
		}

		// 6. Send audio + transcript + turnComplete back to browser
		pcmOut := base64.StdEncoding.EncodeToString([]byte{0x01, 0x02, 0x03, 0x04})
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{
			"serverContent": {
				"modelTurn": {"parts": [{"inlineData": {"mimeType": "audio/pcm;rate=24000", "data": "`+pcmOut+`"}}]},
				"outputTranscription": {"text": "You have 1 comic."},
				"turnComplete": true
			}
		}`))
		time.Sleep(150 * time.Millisecond)
	}))
	defer mockGemini.Close()

	wsEndpoint := "ws" + strings.TrimPrefix(mockGemini.URL, "http")
	svc := NewService(Config{
		Model:    DefaultModel,
		Voice:    "Aoede",
		Endpoint: wsEndpoint,
		ResolveKey: func(_ context.Context) (string, bool) {
			return "test-key", true
		},
	}, store)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/voice/status", svc.HandleStatus)
	mux.HandleFunc("GET /ws/voice", svc.HandleWS)
	apiSrv := httptest.NewServer(mux)
	defer apiSrv.Close()

	// Check /api/voice/status
	resp, err := http.Get(apiSrv.URL + "/api/voice/status")
	if err != nil {
		t.Fatalf("GET /api/voice/status: %v", err)
	}
	var statusPayload map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&statusPayload)
	_ = resp.Body.Close()
	if statusPayload["enabled"] != true || statusPayload["model"] != DefaultModel {
		t.Fatalf("unexpected voice status: %+v", statusPayload)
	}

	// Connect browser WS
	dialCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cConn, _, err := websocket.Dial(dialCtx, "ws"+strings.TrimPrefix(apiSrv.URL, "http")+"/ws/voice", nil)
	if err != nil {
		t.Fatalf("dial /ws/voice: %v", err)
	}
	defer cConn.Close(websocket.StatusNormalClosure, "")

	// Read initial idle status
	_, _, _ = cConn.Read(dialCtx)

	// Send START
	_ = cConn.Write(dialCtx, websocket.MessageText, []byte(`{"type":"START","voice":"Aoede","route":"collection"}`))

	// Expect connecting -> ready
	var sawReady bool
	for i := 0; i < 4; i++ {
		_, raw, err := cConn.Read(dialCtx)
		if err != nil {
			t.Fatalf("read status: %v", err)
		}
		if strings.Contains(string(raw), `"ready"`) {
			sawReady = true
			break
		}
	}
	if !sawReady {
		t.Fatal("expected ready status after START")
	}

	// Send binary PCM audio chunk
	_ = cConn.Write(dialCtx, websocket.MessageBinary, []byte{0x10, 0x00, 0x20, 0x00})

	// Expect binary PCM audio, OUTPUT_TRANSCRIPT, TURN_COMPLETE
	var sawBinary, sawTranscript, sawTurnComplete bool
	for i := 0; i < 6; i++ {
		mt, raw, err := cConn.Read(dialCtx)
		if err != nil {
			break
		}
		if mt == websocket.MessageBinary && len(raw) == 4 {
			sawBinary = true
		} else if strings.Contains(string(raw), "OUTPUT_TRANSCRIPT") {
			sawTranscript = true
		} else if strings.Contains(string(raw), "TURN_COMPLETE") {
			sawTurnComplete = true
			break
		}
	}
	if !sawBinary || !sawTranscript || !sawTurnComplete {
		t.Fatalf("missing bridge outputs: binary=%v transcript=%v turnComplete=%v", sawBinary, sawTranscript, sawTurnComplete)
	}
	if gotSetupModel != "models/gemini-live-1" || !gotInputAudio || gotToolResponseName != "get_library_stats" {
		t.Fatalf("unexpected upstream assertions: model=%q audio=%v toolResp=%q", gotSetupModel, gotInputAudio, gotToolResponseName)
	}
}

package voice

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/jpaquay/shelfbox/internal/aiclient"
	"github.com/jpaquay/shelfbox/internal/db"
)

func TestVoiceServiceNilAndTargetPrecedenceR119(t *testing.T) {
	t.Parallel()

	var nilSvc *Service
	if tgt, ok := nilSvc.resolveTarget(context.Background()); ok || tgt.IsConfigured() {
		t.Fatalf("nil resolveTarget = (%+v, %v), want empty/false", tgt, ok)
	}
	if _, _, _, _, status, code, _ := nilSvc.reserveTarget(context.Background(), nil); status != http.StatusPreconditionRequired || code != "GEMINI_KEY_REQUIRED" {
		t.Fatalf("nil reserveTarget = (%d, %q), want 428 GEMINI_KEY_REQUIRED", status, code)
	}
	nilSvc.HandleStatus(nil, nil)
	nilSvc.HandleWS(nil, nil)

	// resolveTarget falls back to ServerTarget when ResolveKey returns empty.
	srvTarget := aiclient.ForAPIKey("dummy-server-r119")
	svc := NewService(Config{
		ServerTarget: srvTarget,
		ResolveKey:   func(context.Context) (string, bool) { return "  ", false },
	}, nil)
	if tgt, fromServer := svc.resolveTarget(nil); !fromServer || tgt.APIKey != "dummy-server-r119" {
		t.Fatalf("expected ServerTarget fallback, got (%+v, %v)", tgt, fromServer)
	}

	// reserveTarget with ReserveTarget returning empty target falls back to ServerTarget.
	svcReserveFallback := NewService(Config{
		ServerTarget: srvTarget,
		ReserveTarget: func(context.Context, *http.Request) (aiclient.Target, string, func(), func(), int, string, string) {
			return aiclient.Target{}, "settings", nil, nil, 0, "", ""
		},
	}, nil)
	if tgt, _, _, _, status, _, _ := svcReserveFallback.reserveTarget(nil, nil); status != 0 || tgt.APIKey != "dummy-server-r119" {
		t.Fatalf("expected ReserveTarget fallback to ServerTarget, got (%+v, status=%d)", tgt, status)
	}

	// reserveTarget releases slot when target stays unconfigured.
	released := false
	svcReserveEmpty := NewService(Config{
		ReserveTarget: func(context.Context, *http.Request) (aiclient.Target, string, func(), func(), int, string, string) {
			return aiclient.Target{}, "settings", nil, func() { released = true }, 0, "", ""
		},
	}, nil)
	if _, _, _, _, status, code, _ := svcReserveEmpty.reserveTarget(context.Background(), nil); status != http.StatusPreconditionRequired || code != "GEMINI_KEY_REQUIRED" {
		t.Fatalf("expected 428 GEMINI_KEY_REQUIRED, got (%d, %q)", status, code)
	}
	if !released {
		t.Fatal("expected release callback to run on unconfigured target")
	}

	// reserveTarget via AllowSession quota denial returns 429 VOICE_QUOTA_EXCEEDED.
	svcQuota := NewService(Config{
		ServerTarget: srvTarget,
		AllowSession: func(context.Context, bool) bool { return false },
	}, nil)
	if _, _, _, _, status, code, _ := svcQuota.reserveTarget(context.Background(), nil); status != http.StatusTooManyRequests || code != "VOICE_QUOTA_EXCEEDED" {
		t.Fatalf("expected 429 VOICE_QUOTA_EXCEEDED, got (%d, %q)", status, code)
	}

	// reserveTarget via ReserveSession releases on invalid target.
	sessionReleased := false
	svcSession := NewService(Config{
		ReserveSession: func(context.Context, *http.Request) (string, string, func(), func(), int, string, string) {
			return "", "settings", nil, func() { sessionReleased = true }, 0, "", ""
		},
	}, nil)
	if _, _, _, _, status, _, _ := svcSession.reserveTarget(context.Background(), nil); status != http.StatusPreconditionRequired {
		t.Fatalf("expected 428 from empty ReserveSession, got %d", status)
	}
	if !sessionReleased {
		t.Fatal("expected ReserveSession release callback to be called")
	}
}

func TestVoiceTrustedWSOriginAndHandleWSGuardsR119(t *testing.T) {
	t.Parallel()

	svc := NewService(Config{
		ServerTarget:          aiclient.ForAPIKey("dummy-origin-r119"),
		AllowedOriginPatterns: []string{"shelfbox.example.com"},
		CheckRevoked: func(ctx context.Context) bool {
			return ctx.Value("revoked") == true
		},
	}, nil)

	// Multiple Origin headers must be rejected.
	multiReq := httptest.NewRequest(http.MethodGet, "https://shelfbox.example.com/api/voice/ws", nil)
	multiReq.Header.Add("Origin", "https://shelfbox.example.com")
	multiReq.Header.Add("Origin", "https://evil.example.com")
	if svc.isTrustedWSOrigin(multiReq) {
		t.Fatal("expected multiple Origin headers to be rejected")
	}

	// Empty Origin rejected when AllowedOriginPatterns is configured.
	emptyOriginReq := httptest.NewRequest(http.MethodGet, "https://shelfbox.example.com/api/voice/ws", nil)
	if svc.isTrustedWSOrigin(emptyOriginReq) {
		t.Fatal("expected empty Origin to be rejected when patterns are set")
	}

	// Downgraded http Origin over X-Forwarded-Proto: https must be rejected.
	downgradeReq := httptest.NewRequest(http.MethodGet, "http://shelfbox.example.com/api/voice/ws", nil)
	downgradeReq.Header.Set("Origin", "http://shelfbox.example.com")
	downgradeReq.Header.Set("X-Forwarded-Proto", "https, http")
	if svc.isTrustedWSOrigin(downgradeReq) {
		t.Fatal("expected http Origin over https proxy to be rejected")
	}

	// Valid https Origin matches pattern.
	okReq := httptest.NewRequest(http.MethodGet, "http://shelfbox.example.com/api/voice/ws", nil)
	okReq.Header.Set("Origin", "https://shelfbox.example.com")
	okReq.Header.Set("X-Forwarded-Proto", "https")
	if !svc.isTrustedWSOrigin(okReq) {
		t.Fatal("expected matching https Origin to be trusted")
	}

	// Revoked session returns 401 SESSION_REVOKED.
	revW := httptest.NewRecorder()
	revReq := okReq.WithContext(context.WithValue(okReq.Context(), "revoked", true))
	svc.HandleWS(revW, revReq)
	if revW.Code != http.StatusUnauthorized || !strings.Contains(revW.Body.String(), "SESSION_REVOKED") {
		t.Fatalf("expected 401 SESSION_REVOKED, got %d %s", revW.Code, revW.Body.String())
	}

	// Untrusted origin returns 403 CSRF_ORIGIN_REJECTED.
	badOriginW := httptest.NewRecorder()
	badOriginReq := httptest.NewRequest(http.MethodGet, "https://shelfbox.example.com/api/voice/ws", nil)
	badOriginReq.Header.Set("Origin", "https://other.example.com")
	svc.HandleWS(badOriginW, badOriginReq)
	if badOriginW.Code != http.StatusForbidden || !strings.Contains(badOriginW.Body.String(), "CSRF_ORIGIN_REJECTED") {
		t.Fatalf("expected 403 CSRF_ORIGIN_REJECTED, got %d %s", badOriginW.Code, badOriginW.Body.String())
	}
}

func TestVoiceBridgeSendAndOutChannelRaceR119(t *testing.T) {
	t.Parallel()

	// newOutChannel defaults cap when <= 0.
	ch := newOutChannel(0)
	if ch.maxMedia != defaultOutMediaCap {
		t.Fatalf("newOutChannel(0).maxMedia = %d, want %d", ch.maxMedia, defaultOutMediaCap)
	}

	// liveBridge with nil outCh/conn returns safe false/errors.
	b := newLiveBridge(context.Background(), Config{}, nil, aiclient.ForAPIKey("dummy-bridge-r119"), "env", nil)
	if b.sendFrame(outFrame{msgType: websocket.MessageText, data: []byte("{}")}) {
		t.Fatal("expected sendFrame with nil outCh to return false")
	}
	if err := b.writeConnJSON(context.Background(), nil, map[string]string{"a": "b"}); err == nil {
		t.Fatal("expected error for nil conn in writeConnJSON")
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := b.SendAudioEnd(canceledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from SendAudioEnd, got %v", err)
	}
	if err := b.SendAudioEnd(nil); err == nil {
		t.Fatal("expected error from SendAudioEnd with no active connection")
	}
	if err := b.SendText(canceledCtx, "hi"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from SendText, got %v", err)
	}
	if err := b.SendText(nil, "hi"); err == nil {
		t.Fatal("expected error from SendText with no active connection")
	}
	if err := b.SendContext(nil, "route=collection"); err != nil {
		t.Fatalf("expected nil from SendContext when not connected, got %v", err)
	}

	// vertexAccessToken delegates to VertexTokenSource when provided.
	b.cfg.VertexTokenSource = func(context.Context) (string, error) {
		return "dummy-vertex-token-r119", nil
	}
	if tok, err := b.vertexAccessToken(context.Background()); err != nil || tok != "dummy-vertex-token-r119" {
		t.Fatalf("vertexAccessToken = (%q, %v)", tok, err)
	}

	// Concurrent sendJSON/sendPriorityJSON/sendFrame while popping and closing under -race.
	out := newOutChannel(8)
	b2 := newLiveBridge(context.Background(), Config{}, nil, aiclient.ForAPIKey("dummy-bridge2-r119"), "env", out)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				b2.sendJSON(map[string]int{"id": id, "j": j})
				b2.sendPriorityJSON(map[string]int{"prio": id, "j": j})
			}
		}(i)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			if _, ok := out.Pop(); !ok {
				return
			}
		}
		out.Close()
	}()
	wg.Wait()
	out.Close()
	b2.Stop()

	// ValidateAndNormalizeConfigR114 fills defaults cleanly.
	norm := ValidateAndNormalizeConfigR114(Config{Voice: "  "})
	if norm.MaxConnsPerUser != defaultMaxWSConnsPerUser || norm.PingInterval != defaultWSPingInterval ||
		norm.PingTimeout != defaultWSPingTimeout || norm.MaxSessionDuration != defaultMaxWSSessionDur ||
		norm.IdleTimeout != defaultWSIdleTimeout || norm.Voice == "" {
		t.Fatalf("unexpected normalized config: %+v", norm)
	}

	// triggerGoAwayReconnect respects maxGoAwayReconnects limit safely.
	b3 := newLiveBridge(context.Background(), Config{}, nil, aiclient.ForAPIKey("dummy-goaway-r119"), "env", newOutChannel(8))
	b3.goAwayReconnects = maxGoAwayReconnects
	b3.triggerGoAwayReconnect(b3.epoch, "1s")
	f, ok := b3.outCh.Pop()
	if !ok || !strings.Contains(string(f.data), "SESSION_LIMIT_REACHED") {
		t.Fatalf("expected SESSION_LIMIT_REACHED frame, got (%v, %q)", ok, string(f.data))
	}
	b3.outCh.Close()
	b3.Stop()
}

func TestVoiceToolHelpersAndFoldLatinR119(t *testing.T) {
	t.Parallel()

	// foldLatin covers ligatures, diacritics, and sharp s.
	cases := map[string]string{
		"  L'Été à Zürich  ": "l'ete a zurich",
		"Cœur & Façade":      "coeur & facade",
		"Æther Straße":       "aether strasse",
		"El Niño Ångström":   "el nino angstrom",
		"Ýÿ Ìíîï Òóôõöø":     "yy iiii oooooo",
	}
	for in, want := range cases {
		if got := foldLatin(in); got != want {
			t.Fatalf("foldLatin(%q) = %q, want %q", in, got, want)
		}
	}

	// uniqueExactTitleMatch handles empty, none, unique, and ambiguous matches.
	items := []db.Item{
		{ID: "1", Title: "Dune"},
		{ID: "2", Title: "Foundation"},
		{ID: "3", Title: " foundation "},
	}
	if uniqueExactTitleMatch(items, "") != nil {
		t.Fatal("expected nil for empty query")
	}
	if uniqueExactTitleMatch(items, "Hyperion") != nil {
		t.Fatal("expected nil for no match")
	}
	if m := uniqueExactTitleMatch(items, "  dune "); m == nil || m.ID != "1" {
		t.Fatalf("expected unique match ID=1, got %+v", m)
	}
	if uniqueExactTitleMatch(items, "Foundation") != nil {
		t.Fatal("expected nil for ambiguous duplicate title")
	}

	// strArg / boolArg edge cases.
	if got := strArg(nil, "k"); got != "" {
		t.Fatalf("nil strArg = %q", got)
	}
	if got := strArg(map[string]any{"n": 42, "ctrl": "ab\x00\x7fcd", "long": strings.Repeat("é", maxToolArgRunes+10)}, "n"); got != "42" {
		t.Fatalf("non-string strArg = %q, want 42", got)
	}
	if got := strArg(map[string]any{"ctrl": "ab\x00\x7fcd"}, "ctrl"); got != "abcd" {
		t.Fatalf("ctrl strArg = %q, want abcd", got)
	}
	if got := strArg(map[string]any{"long": strings.Repeat("é", maxToolArgRunes+10)}, "long"); len([]rune(got)) != maxToolArgRunes {
		t.Fatalf("truncated strArg len = %d, want %d", len([]rune(got)), maxToolArgRunes)
	}
	if _, ok := boolArg(nil, "flag"); ok {
		t.Fatal("expected false ok for nil map")
	}
	if _, ok := boolArg(map[string]any{"flag": "true"}, "flag"); ok {
		t.Fatal("expected false ok for non-bool value")
	}
	if v, ok := boolArg(map[string]any{"flag": true}, "flag"); !ok || !v {
		t.Fatalf("expected (true, true), got (%v, %v)", v, ok)
	}

	// locationCandidates caps at 10 entries.
	locs := make([]db.Location, 14)
	for i := range locs {
		locs[i] = db.Location{ID: "loc", Name: "Shelf", Path: "Room/Shelf", TotalCount: i}
	}
	if got := locationCandidates(locs); len(got) != 10 {
		t.Fatalf("locationCandidates len = %d, want 10", len(got))
	}
	_ = time.Millisecond
}

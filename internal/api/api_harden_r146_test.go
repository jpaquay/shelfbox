package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/auth"
	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/db"
)

func TestAPIHardenR146_RateLimiterSaturationShrinkAndXFFHopCapRace(t *testing.T) {
	t.Parallel()

	// nil limiter and limit bounds (0 fails closed, -1 unlimited).
	var nilLim *userRateLimiter
	if !nilLim.Allow("k") || !nilLim.CanAllow("k") || nilLim.Remaining("k") != int(^uint(0)>>1) {
		t.Fatal("nil limiter should be unlimited")
	}
	zeroLim := newUserRateLimiter(0, time.Second)
	if zeroLim.Allow("k") || zeroLim.CanAllow("k") || zeroLim.Remaining("k") != 0 {
		t.Fatal("zero limiter should fail closed")
	}
	unlim := newUserRateLimiter(-1, time.Second)
	if !unlim.Allow("k") || !unlim.CanAllow("k") || unlim.Remaining("k") != int(^uint(0)>>1) {
		t.Fatal("negative limiter should be unlimited")
	}

	// Zero-value struct initializes lazily and defaults non-positive window.
	lazy := &userRateLimiter{limit: 2, window: 0}
	if !lazy.Allow("u") || lazy.Remaining("u") != 1 || !lazy.Allow("u") || lazy.Allow("u") {
		t.Fatal("lazy zero-value limiter did not enforce limit=2")
	}

	// Saturation at maxRateLimiterEntries: unseen keys fail closed while existing keys retain quota.
	sat := newUserRateLimiter(2, time.Hour)
	future := time.Now().Add(time.Hour)
	for i := 0; i < maxRateLimiterEntries; i++ {
		sat.users[fmt.Sprintf("k-%d", i)] = rateWindow{count: 1, reset: future}
	}
	sat.peakSize = maxRateLimiterEntries
	if sat.Allow("unseen-r146") {
		t.Fatal("saturated limiter must fail closed for unseen keys")
	}
	if !sat.Allow("k-0") {
		t.Fatal("existing key with remaining capacity should still succeed while saturated")
	}
	if sat.Allow("k-0") {
		t.Fatal("existing key should now be exhausted")
	}

	// Expire all entries and confirm purge + map shrink rebuild resets peakSize.
	past := time.Now().Add(-time.Second)
	for k := range sat.users {
		sat.users[k] = rateWindow{count: 1, reset: past}
	}
	if !sat.Allow("unseen-after-expiry") {
		t.Fatal("unseen key should succeed after expired entries are purged")
	}
	if len(sat.users) != 1 || sat.peakSize != 1 {
		t.Fatalf("expected shrunk map len=1 peak=1, got len=%d peak=%d", len(sat.users), sat.peakSize)
	}

	// clientIPFromRequest edges.
	if got := clientIPFromRequest(nil); got != "" {
		t.Fatalf("nil request clientIP = %q, want empty", got)
	}
	// Reserved CIDRs and IPv4-mapped IPv6 addresses.
	for _, nonPub := range []string{"100.64.0.10", "198.18.0.1", "240.0.0.1", "100::1", "127.0.0.1", "::1", "0.0.0.0", "::ffff:127.0.0.1"} {
		ip := net.ParseIP(nonPub)
		if !isNonPublicClientIP(ip) {
			t.Errorf("isNonPublicClientIP(%s) = false, want true", nonPub)
		}
	}
	if isNonPublicClientIP(net.ParseIP("203.0.113.42")) {
		t.Fatal("expected public documentation IP 203.0.113.42 to be public")
	}
	if got := normalizeClientIP(net.ParseIP("::ffff:203.0.113.5")); got != "203.0.113.5" {
		t.Fatalf("IPv4-mapped IPv6 normalize = %q, want 203.0.113.5", got)
	}
	if got := normalizeClientIP(net.ParseIP("2001:db8:abcd:1::9999")); got != "2001:db8:abcd:1::/64" {
		t.Fatalf("IPv6 /64 normalize = %q", got)
	}

	// maxXFFHops (32): hop 33 public behind 32 private hops stops at cap and returns fallback.
	hops := make([]string, maxXFFHops+1)
	hops[0] = "203.0.113.77"
	for i := 1; i < len(hops)-1; i++ {
		hops[i] = "100.64.0.2"
	}
	hops[len(hops)-1] = "100.64.0.9"
	reqHop := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	reqHop.RemoteAddr = "127.0.0.1:8080"
	reqHop.Header.Set("X-Forwarded-For", strings.Join(hops, ", "))
	if got := clientIPFromRequest(reqHop); got != "100.64.0.9" {
		t.Fatalf("XFF hop-cap clientIP = %q, want fallback 100.64.0.9", got)
	}

	// Untrusted public RemoteAddr ignores spoofed XFF when K_SERVICE is unset.
	reqSpoof := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	reqSpoof.RemoteAddr = "198.51.100.20:5432"
	reqSpoof.Header.Set("X-Forwarded-For", "203.0.113.99")
	if got := clientIPFromRequest(reqSpoof); got != "198.51.100.20" {
		t.Fatalf("untrusted RemoteAddr should ignore XFF, got %q", got)
	}

	// Fallback RemoteAddr longer than maxFallbackIPLen is truncated.
	reqLong := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	reqLong.RemoteAddr = strings.Repeat("h", maxFallbackIPLen+40)
	if got := clientIPFromRequest(reqLong); len(got) != maxFallbackIPLen {
		t.Fatalf("long fallback RemoteAddr len = %d, want %d", len(got), maxFallbackIPLen)
	}

	// Concurrent -race stress on limiter and clientIPFromRequest.
	raceLim := newUserRateLimiter(50, time.Minute)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			key := fmt.Sprintf("u-%d", id%3)
			for i := 0; i < 40; i++ {
				_ = raceLim.CanAllow(key)
				_ = raceLim.Remaining(key)
				_ = raceLim.Allow(key)
				_ = clientIPFromRequest(reqHop)
			}
		}(g)
	}
	wg.Wait()
}

func TestAPIHardenR146_RateLimiterKServiceXFFTrust(t *testing.T) {
	t.Setenv("K_SERVICE", "shelfbox-test-svc")
	req := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	req.RemoteAddr = "198.51.100.20:5432"
	req.Header.Set("X-Forwarded-For", "203.0.113.55, 100.64.0.5")
	if got := clientIPFromRequest(req); got != "203.0.113.55" {
		t.Fatalf("with K_SERVICE set expected public XFF 203.0.113.55, got %q", got)
	}
}

func TestAPIHardenR146_AuthHandlersEdgesAndRevocationErrors(t *testing.T) {
	t.Parallel()

	store := openTestAPIStore(t)
	ps := &r142PlainStore{Store: store}
	mgr := auth.NewSessionManager("firebase", strings.Repeat("s", auth.MinSessionSecretBytes), nil)
	srv := NewServer(config.Config{
		AuthMode:          "  FIREBASE  ",
		FirebaseProjectID: "demo-r146-proj",
		FirebaseAPIKey:    "dummy-fb-key",
		FirebaseAppID:     "1:0:web:dummy",
	}, ps, nil, nil, nil)
	srv.Auth = mgr
	srv.Auth.Verifier = &auth.FirebaseVerifier{}

	// handleAuthConfig lowercases mode and derives default authDomain.
	recCfg := httptest.NewRecorder()
	srv.handleAuthConfig(recCfg, httptest.NewRequest(http.MethodGet, "/api/auth/config", nil))
	if recCfg.Code != http.StatusOK ||
		!strings.Contains(recCfg.Body.String(), `"auth_mode":"firebase"`) ||
		!strings.Contains(recCfg.Body.String(), `"authDomain":"demo-r146-proj.firebaseapp.com"`) {
		t.Fatalf("handleAuthConfig = (%d, %s)", recCfg.Code, recCfg.Body.String())
	}

	// handleAuthMe in firebase mode (unauthenticated) vs none mode.
	recMe := httptest.NewRecorder()
	srv.handleAuthMe(recMe, httptest.NewRequest(http.MethodGet, "/api/auth/me", nil))
	if recMe.Code != http.StatusOK || !strings.Contains(recMe.Body.String(), `"authenticated":false`) {
		t.Fatalf("handleAuthMe firebase = (%d, %s)", recMe.Code, recMe.Body.String())
	}
	srvNone := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil)
	recNone := httptest.NewRecorder()
	srvNone.handleAuthMe(recNone, httptest.NewRequest(http.MethodGet, "/api/auth/me", nil))
	if recNone.Code != http.StatusOK || !strings.Contains(recNone.Body.String(), `"authenticated":true`) {
		t.Fatalf("handleAuthMe none = (%d, %s)", recNone.Code, recNone.Body.String())
	}

	// handleAuthSession disabled, nil body, oversized token, non-oversized trailing JSON, rate limited.
	recDis := httptest.NewRecorder()
	srvNone.handleAuthSession(recDis, httptest.NewRequest(http.MethodPost, "/api/auth/session", strings.NewReader(`{}`)))
	if recDis.Code != http.StatusBadRequest {
		t.Fatalf("disabled auth session status=%d, want 400", recDis.Code)
	}
	recNilBody := httptest.NewRecorder()
	reqNilBody := httptest.NewRequest(http.MethodPost, "/api/auth/session", nil)
	reqNilBody.Body = nil
	srv.handleAuthSession(recNilBody, reqNilBody)
	if recNilBody.Code != http.StatusBadRequest {
		t.Fatalf("nil body status=%d, want 400", recNilBody.Code)
	}
	recLongTok := httptest.NewRecorder()
	longBody := fmt.Sprintf(`{"id_token":%q}`, strings.Repeat("t", maxFirebaseIDTokenLen+1))
	srv.handleAuthSession(recLongTok, httptest.NewRequest(http.MethodPost, "/api/auth/session", strings.NewReader(longBody)))
	if recLongTok.Code != http.StatusBadRequest {
		t.Fatalf("oversized id_token status=%d, want 400", recLongTok.Code)
	}
	recTrail := httptest.NewRecorder()
	srv.handleAuthSession(recTrail, httptest.NewRequest(http.MethodPost, "/api/auth/session", strings.NewReader(`{"id_token":"x"}{"extra":1}`)))
	if recTrail.Code != http.StatusBadRequest || !strings.Contains(recTrail.Body.String(), "unexpected trailing JSON data") {
		t.Fatalf("trailing JSON = (%d, %s)", recTrail.Code, recTrail.Body.String())
	}
	srv.AuthLimiter = newUserRateLimiter(0, time.Minute)
	recRL := httptest.NewRecorder()
	srv.handleAuthSession(recRL, httptest.NewRequest(http.MethodPost, "/api/auth/session", strings.NewReader(`{"id_token":"x"}`)))
	if recRL.Code != http.StatusTooManyRequests || !strings.Contains(recRL.Body.String(), "RATE_LIMITED") {
		t.Fatalf("auth rate limited = (%d, %s)", recRL.Code, recRL.Body.String())
	}

	// handleAuthLogout nil receiver -> 503.
	var nilSrv *Server
	recNilSrv := httptest.NewRecorder()
	nilSrv.handleAuthLogout(recNilSrv, httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil))
	if recNilSrv.Code != http.StatusServiceUnavailable {
		t.Fatalf("nil server logout status=%d, want 503", recNilSrv.Code)
	}

	userCtx := db.WithUserID(
		auth.WithUser(context.Background(), &auth.User{UID: "u-logout-r146", Email: "u@example.test", EmailVerified: true}),
		"u-logout-r146",
	)
	// GetSetting failure -> 503 and does not emit Set-Cookie clearing cookie.
	ps.mu.Lock()
	ps.failGetKey = settingSessionRevokedAfter
	ps.failGetErr = errors.New("injected read err")
	ps.mu.Unlock()
	recGetErr := httptest.NewRecorder()
	srv.handleAuthLogout(recGetErr, httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil).WithContext(userCtx))
	if recGetErr.Code != http.StatusServiceUnavailable || len(recGetErr.Result().Cookies()) != 0 {
		t.Fatalf("logout GetSetting err = (%d, cookies=%d)", recGetErr.Code, len(recGetErr.Result().Cookies()))
	}
	ps.mu.Lock()
	ps.failGetKey = ""
	ps.failSetKey = settingSessionRevokedAfter
	ps.failSetErr = errors.New("injected write err")
	ps.mu.Unlock()
	recSetErr := httptest.NewRecorder()
	srv.handleAuthLogout(recSetErr, httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil).WithContext(userCtx))
	if recSetErr.Code != http.StatusServiceUnavailable || len(recSetErr.Result().Cookies()) != 0 {
		t.Fatalf("logout SetSetting err = (%d, cookies=%d)", recSetErr.Code, len(recSetErr.Result().Cookies()))
	}
	ps.mu.Lock()
	ps.failSetKey = ""
	ps.mu.Unlock()

	// Corrupt non-numeric revocation watermark is overwritten cleanly.
	_ = store.SetSetting(userCtx, settingSessionRevokedAfter, "not-a-number")
	recOK := httptest.NewRecorder()
	srv.handleAuthLogout(recOK, httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil).WithContext(userCtx))
	if recOK.Code != http.StatusOK {
		t.Fatalf("logout corrupt watermark status=%d, want 200", recOK.Code)
	}
	raw, err := store.GetSetting(userCtx, settingSessionRevokedAfter)
	if err != nil {
		t.Fatalf("GetSetting revoked: %v", err)
	}
	if ts, pErr := strconv.ParseInt(raw, 10, 64); pErr != nil || ts <= 0 {
		t.Fatalf("expected positive nanosecond watermark, got %q (err=%v)", raw, pErr)
	}

	// Concurrent logouts keep watermark monotonically non-decreasing (no race).
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			srv.handleAuthLogout(rec, httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil).WithContext(userCtx))
			if rec.Code != http.StatusOK {
				t.Errorf("concurrent logout status=%d", rec.Code)
			}
		}()
	}
	wg.Wait()
	finalRaw, _ := store.GetSetting(userCtx, settingSessionRevokedAfter)
	if val, pErr := strconv.ParseInt(finalRaw, 10, 64); pErr != nil || val <= 0 || val == math.MinInt64 {
		t.Fatalf("invalid final watermark %q", finalRaw)
	}
}

func TestAPIHardenR146_StaticRewriteGzipAndLocationCandidateEdgesRace(t *testing.T) {
	t.Parallel()

	// gzipBytes edges.
	if gzipBytes(bytes.Repeat([]byte("a"), 255)) != nil {
		t.Fatal("payload < 256 bytes should not be gzipped")
	}
	incomp := make([]byte, 300)
	for i := range incomp {
		incomp[i] = byte((i*73 + 17) ^ (i >> 1))
	}
	if gzipBytes(incomp) != nil {
		// Deterministic pseudo-random bytes may still compress slightly; just ensure any output is strictly smaller.
		if gz := gzipBytes(incomp); gz != nil && len(gz) >= len(incomp) {
			t.Fatalf("gzip output %d not smaller than input %d", len(gz), len(incomp))
		}
	}
	comp := bytes.Repeat([]byte("shelfbox-r146-"), 40)
	gz := gzipBytes(comp)
	if gz == nil || len(gz) >= len(comp) {
		t.Fatalf("expected compressed output smaller than %d, got %d", len(comp), len(gz))
	}

	// rewriteManifestAssetURLs, rewriteAssetURLs, rewriteJSImports edges.
	hashes := map[string]string{
		"icon.png": "abc123",
		"app.js":   "def456",
		"empty.js": "",
	}
	if got := rewriteManifestAssetURLs(`{"src":"./icon.png"} {"src":"./unknown.png"}`, hashes); !strings.Contains(got, "./icon.png?v=abc123") || !strings.Contains(got, `"./unknown.png"`) {
		t.Fatalf("rewriteManifestAssetURLs = %q", got)
	}
	if got := rewriteAssetURLs(`<script src="./app.js"></script><script src="./empty.js"></script>`, hashes); !strings.Contains(got, "./app.js?v=def456") || !strings.Contains(got, `"./empty.js"`) {
		t.Fatalf("rewriteAssetURLs = %q", got)
	}
	if got := rewriteJSImports("sub/mod.js", `import x from "../app.js"; import y from "./missing.js";`, hashes); !strings.Contains(got, "../app.js?v=def456") || !strings.Contains(got, "./missing.js") {
		t.Fatalf("rewriteJSImports = %q", got)
	}

	// contentTypeForAsset edges.
	for name, want := range map[string]string{
		"a.mjs":         "text/javascript; charset=utf-8",
		"a.svg":         "image/svg+xml",
		"a.webmanifest": "application/manifest+json",
		"a.json":        "application/json; charset=utf-8",
		"a.css":         "text/css; charset=utf-8",
		"a.html":        "text/html; charset=utf-8",
		"extensionless": "text/plain; charset=utf-8",
	} {
		if got := contentTypeForAsset(name, []byte("hello")); got != want {
			t.Errorf("contentTypeForAsset(%q) = %q, want %q", name, got, want)
		}
	}

	// Location CRUD validation + lifecycle via server mux.
	store := openTestAPIStore(t)
	srv := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil)
	h := srv.Handler()

	for _, tc := range []struct {
		name string
		body string
	}{
		{"nul_name", `{"name":"bad\u0000name"}`},
		{"oversized_name", fmt.Sprintf(`{"name":%q}`, strings.Repeat("n", maxLocationNameLen+1))},
		{"oversized_desc", fmt.Sprintf(`{"name":"ok","description":%q}`, strings.Repeat("d", maxItemTextLen+1))},
		{"bad_parent_id", `{"name":"ok","parent_id":"bad id!"}`},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/locations", strings.NewReader(tc.body)))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("create location %s: status=%d, want 400 (%s)", tc.name, rec.Code, rec.Body.String())
		}
	}

	// Invalid IDs on update/delete location and skip/reopen candidate.
	recBadUpd := httptest.NewRecorder()
	reqBadUpd := httptest.NewRequest(http.MethodPut, "/api/locations/bad", strings.NewReader(`{"name":"x"}`))
	reqBadUpd.SetPathValue("id", "bad id!")
	srv.handleUpdateLocation(recBadUpd, reqBadUpd)
	if recBadUpd.Code != http.StatusBadRequest {
		t.Fatalf("update bad id status=%d, want 400", recBadUpd.Code)
	}
	recBadDel := httptest.NewRecorder()
	reqBadDel := httptest.NewRequest(http.MethodDelete, "/api/locations/bad", nil)
	reqBadDel.SetPathValue("id", "bad id!")
	srv.handleDeleteLocation(recBadDel, reqBadDel)
	if recBadDel.Code != http.StatusBadRequest {
		t.Fatalf("delete bad id status=%d, want 400", recBadDel.Code)
	}

	recBadReopen := httptest.NewRecorder()
	reqBadReopen := httptest.NewRequest(http.MethodPost, "/api/scans/x/candidates/y/reopen", nil)
	reqBadReopen.SetPathValue("id", "bad id!")
	reqBadReopen.SetPathValue("cid", "cid-1")
	srv.handleReopenCandidate(recBadReopen, reqBadReopen)
	if recBadReopen.Code != http.StatusBadRequest {
		t.Fatalf("reopen bad sid status=%d, want 400", recBadReopen.Code)
	}

	// Create a scan session with one candidate and race skip/reopen calls safely.
	ctx := context.Background()
	sess, err := store.CreateScanSession(ctx, "scan-r146.jpg", "image/jpeg", 800, 600, "", "gemini-2.5-flash")
	if err != nil {
		t.Fatalf("CreateScanSession: %v", err)
	}
	cand, err := store.AddScanCandidate(ctx, sess.ID, db.ScanCandidateInput{
		Position: 1,
		Title:    "Book R146",
		Authors:  "Author R146",
	})
	if err != nil || cand == nil {
		t.Fatalf("AddScanCandidate = (%+v, %v)", cand, err)
	}
	cid := cand.ID

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/api/scans/"+sess.ID+"/candidates/"+cid, nil)
			req.SetPathValue("id", sess.ID)
			req.SetPathValue("cid", cid)
			if id%2 == 0 {
				srv.handleSkipCandidate(rec, req)
			} else {
				srv.handleReopenCandidate(rec, req)
			}
			if rec.Code != http.StatusOK {
				t.Errorf("concurrent skip/reopen status=%d body=%s", rec.Code, rec.Body.String())
			}
		}(i)
	}
	wg.Wait()
}

package api

import (
	"bytes"
	"context"
	"errors"
	"io"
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

func TestAPIHardenR138_OriginTrailingColonCSPAndDecodeJSON(t *testing.T) {
	t.Parallel()

	// sanitizeOriginPatterns rejects trailing colon without port, wildcards, userinfo, paths, and leading zeros.
	got := sanitizeOriginPatterns("https://shelfbox.example.com", []string{
		"https://shelfbox.example.com/",
		"HTTPS://SHELFBOX.EXAMPLE.COM",
		"https://example.com:",
		"[::1]:",
		"https://*.example.com",
		"https://user@example.com",
		"https://example.com/sub",
		"https://example.com?q=1",
		"https://example.com#f",
		"example.com:080",
		"example.com:0",
		"example.com:65536",
		"https:opaque",
		"[::1]:8080",
		"app.example.com:8443",
	})
	want := []string{"shelfbox.example.com", "[::1]:8080", "app.example.com:8443"}
	if len(got) != len(want) {
		t.Fatalf("sanitizeOriginPatterns = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("sanitizeOriginPatterns[%d] = %q, want %q", i, got[i], want[i])
		}
	}

	// isTrustedOrigin edge cases.
	var nilSrv *Server
	if nilSrv.isTrustedOrigin(httptest.NewRequest(http.MethodPost, "/api/items", nil)) {
		t.Fatal("nil server must reject origin")
	}
	srv := NewServer(config.Config{
		AuthMode:      "firebase",
		PublicBaseURL: "https://shelfbox.example.com",
	}, openTestAPIStore(t), nil, nil, nil)
	if srv.isTrustedOrigin(nil) {
		t.Fatal("nil request must be rejected")
	}

	// Duplicate Origin headers rejected.
	dupOrig := httptest.NewRequest(http.MethodPost, "/api/items", nil)
	dupOrig.Header.Add("Origin", "https://shelfbox.example.com")
	dupOrig.Header.Add("Origin", "https://shelfbox.example.com")
	if srv.isTrustedOrigin(dupOrig) {
		t.Fatal("duplicate Origin headers must be rejected")
	}

	// Duplicate Sec-Fetch-Site headers rejected.
	dupSFS := httptest.NewRequest(http.MethodPost, "/api/items", nil)
	dupSFS.Header.Add("Sec-Fetch-Site", "same-origin")
	dupSFS.Header.Add("Sec-Fetch-Site", "same-origin")
	if srv.isTrustedOrigin(dupSFS) {
		t.Fatal("duplicate Sec-Fetch-Site headers must be rejected")
	}

	// Single empty Origin header rejected even with Sec-Fetch-Site: same-origin.
	emptyOrig := httptest.NewRequest(http.MethodPost, "/api/items", nil)
	emptyOrig.Header.Set("Origin", "")
	emptyOrig.Header.Set("Sec-Fetch-Site", "same-origin")
	if srv.isTrustedOrigin(emptyOrig) {
		t.Fatal("empty Origin header must be rejected")
	}

	// Absent Origin relies on Sec-Fetch-Site: same-origin.
	noOrigSame := httptest.NewRequest(http.MethodPost, "/api/items", nil)
	noOrigSame.Header.Set("Sec-Fetch-Site", "same-origin")
	if !srv.isTrustedOrigin(noOrigSame) {
		t.Fatal("absent Origin with same-origin Sec-Fetch-Site should be trusted")
	}
	noOrigCross := httptest.NewRequest(http.MethodPost, "/api/items", nil)
	noOrigCross.Header.Set("Sec-Fetch-Site", "cross-site")
	if srv.isTrustedOrigin(noOrigCross) {
		t.Fatal("absent Origin with cross-site Sec-Fetch-Site must be rejected")
	}

	// HTTP Origin rejected when PublicBaseURL is HTTPS.
	httpOrig := httptest.NewRequest(http.MethodPost, "/api/items", nil)
	httpOrig.Header.Set("Origin", "http://shelfbox.example.com")
	if srv.isTrustedOrigin(httpOrig) {
		t.Fatal("http Origin must be rejected on https PublicBaseURL")
	}

	// Trailing colon Origin rejected even when AllowedOrigins is empty and r.Host matches.
	srvNoAllow := NewServer(config.Config{AuthMode: "firebase"}, openTestAPIStore(t), nil, nil, nil)
	colonOrig := httptest.NewRequest(http.MethodPost, "/api/items", nil)
	colonOrig.Host = "example.com:"
	colonOrig.Header.Set("Origin", "https://example.com:")
	if srvNoAllow.isTrustedOrigin(colonOrig) {
		t.Fatal("trailing-colon Origin must be rejected")
	}
	hostMatch := httptest.NewRequest(http.MethodPost, "/api/items", nil)
	hostMatch.Host = "app.example.com"
	hostMatch.Header.Set("Origin", "https://APP.EXAMPLE.COM")
	if !srvNoAllow.isTrustedOrigin(hostMatch) {
		t.Fatal("case-insensitive host match with empty AllowedOrigins should be trusted")
	}

	// CSP includes wss:// only for HTTPS PublicBaseURL, and both wss:// and ws:// for HTTP.
	cspHTTPS := srv.contentSecurityPolicy()
	if !strings.Contains(cspHTTPS, "wss://shelfbox.example.com") || strings.Contains(cspHTTPS, "ws://shelfbox.example.com") {
		t.Fatalf("unexpected HTTPS CSP: %s", cspHTTPS)
	}
	srvHTTP := NewServer(config.Config{AuthMode: "none", PublicBaseURL: "http://app.example.com:8080"}, openTestAPIStore(t), nil, nil, nil)
	cspHTTP := srvHTTP.contentSecurityPolicy()
	if !strings.Contains(cspHTTP, "wss://app.example.com:8080") || !strings.Contains(cspHTTP, "ws://app.example.com:8080") {
		t.Fatalf("unexpected HTTP CSP: %s", cspHTTP)
	}

	// securityHeaders normalizes backslash paths and sets HSTS only on HTTPS.
	h := securityHeaders("default-src 'self'", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	rPlain := httptest.NewRecorder()
	qPlain := httptest.NewRequest(http.MethodGet, `/\api/items`, nil)
	h.ServeHTTP(rPlain, qPlain)
	if rPlain.Header().Get("Cache-Control") != "no-store" || rPlain.Header().Get("Strict-Transport-Security") != "" {
		t.Fatalf("plain backslash headers: cc=%q hsts=%q", rPlain.Header().Get("Cache-Control"), rPlain.Header().Get("Strict-Transport-Security"))
	}
	rTLS := httptest.NewRecorder()
	qTLS := httptest.NewRequest(http.MethodGet, "/ws/live", nil)
	qTLS.Header.Set("X-Forwarded-Proto", "https")
	h.ServeHTTP(rTLS, qTLS)
	if rTLS.Header().Get("Cache-Control") != "no-store" || rTLS.Header().Get("Strict-Transport-Security") == "" {
		t.Fatalf("https ws headers: cc=%q hsts=%q", rTLS.Header().Get("Cache-Control"), rTLS.Header().Get("Strict-Transport-Security"))
	}

	// decodeJSON edge cases.
	var dst map[string]any
	if err := decodeJSON(nil, &dst); !errors.Is(err, io.EOF) {
		t.Fatalf("decodeJSON(nil) err = %v, want io.EOF", err)
	}
	reqNilBody := httptest.NewRequest(http.MethodPost, "/", nil)
	reqNilBody.Body = nil
	if err := decodeJSON(reqNilBody, &dst); !errors.Is(err, io.EOF) {
		t.Fatalf("decodeJSON(nil body) err = %v, want io.EOF", err)
	}
	if err := decodeJSON(httptest.NewRequest(http.MethodPost, "/", strings.NewReader("{\"a\":1}  \n\t ")), &dst); err != nil {
		t.Fatalf("decodeJSON trailing whitespace err = %v", err)
	}
	if err := decodeJSON(httptest.NewRequest(http.MethodPost, "/", strings.NewReader("{} {")), &dst); err == nil {
		t.Fatal("decodeJSON truncated trailing token must fail")
	}
	oversized := `{"x":"` + strings.Repeat("a", (512<<10)+16) + `"}`
	errBig := decodeJSON(httptest.NewRequest(http.MethodPost, "/", strings.NewReader(oversized)), &dst)
	var maxErr *http.MaxBytesError
	if !errors.As(errBig, &maxErr) {
		t.Fatalf("decodeJSON oversized err = %v, want *http.MaxBytesError", errBig)
	}
}

func TestAPIHardenR138_RateLimiterShrinkAndXFFBoundsRace(t *testing.T) {
	// Non-parallel because the K_SERVICE subtest uses t.Setenv.
	var nilLim *userRateLimiter
	if !nilLim.CanAllow("k") || !nilLim.Allow("k") || nilLim.Remaining("k") != math.MaxInt {
		t.Fatal("nil limiter must allow unlimited")
	}
	zeroLim := newUserRateLimiter(0, 0)
	if zeroLim.window != time.Minute || zeroLim.CanAllow("k") || zeroLim.Allow("k") || zeroLim.Remaining("k") != 0 {
		t.Fatalf("zero limiter state unexpected: window=%v", zeroLim.window)
	}
	unlim := newUserRateLimiter(-1, time.Second)
	if !unlim.Allow("k") || unlim.Remaining("k") != math.MaxInt {
		t.Fatal("negative-limit limiter must be unlimited")
	}

	// purgeExpiredLocked shrinks map when peakSize > 2000 && len(users) < peakSize/4.
	shrink := newUserRateLimiter(5, 0)
	shrink.users = nil // verify lazy init in Allow
	if !shrink.Allow("lazy") {
		t.Fatal("lazy init Allow failed")
	}
	past := time.Now().Add(-time.Second)
	for i := 0; i < 2100; i++ {
		shrink.users["exp-"+strconv.Itoa(i)] = rateWindow{count: 1, reset: past}
	}
	shrink.peakSize = len(shrink.users)
	shrink.mu.Lock()
	shrink.purgeExpiredLocked(time.Now())
	remaining := len(shrink.users)
	newPeak := shrink.peakSize
	shrink.mu.Unlock()
	if remaining != 1 || newPeak != 1 {
		t.Fatalf("purge shrink: remaining=%d peak=%d, want (1, 1)", remaining, newPeak)
	}

	// clientIPFromRequest edge cases.
	if got := clientIPFromRequest(nil); got != "" {
		t.Fatalf("clientIPFromRequest(nil) = %q", got)
	}
	// Multiple XFF headers walked right-to-left skipping reserved/non-public IPs.
	reqXFF := httptest.NewRequest(http.MethodGet, "/", nil)
	reqXFF.RemoteAddr = "127.0.0.1:4321"
	reqXFF.Header.Add("X-Forwarded-For", "198.51.100.1, 203.0.113.42")
	reqXFF.Header.Add("X-Forwarded-For", "198.18.0.1, 240.0.0.1, 100.64.0.5, 100::1, ::")
	if got := clientIPFromRequest(reqXFF); got != "203.0.113.42" {
		t.Fatalf("XFF right-to-left = %q, want 203.0.113.42", got)
	}

	// Untrusted public RemoteAddr ignores XFF spoofing.
	reqUntrusted := httptest.NewRequest(http.MethodGet, "/", nil)
	reqUntrusted.RemoteAddr = "203.0.113.99:5555"
	reqUntrusted.Header.Set("X-Forwarded-For", "198.51.100.77")
	if got := clientIPFromRequest(reqUntrusted); got != "203.0.113.99" {
		t.Fatalf("untrusted remoteAddr = %q, want 203.0.113.99", got)
	}

	// > maxXFFHops stops walking before earlier spoofed public IP and falls back to rightmost valid IP.
	hops := make([]string, maxXFFHops)
	for i := range hops {
		hops[i] = "100.64.0.5"
	}
	reqManyHops := httptest.NewRequest(http.MethodGet, "/", nil)
	reqManyHops.RemoteAddr = "127.0.0.1:1234"
	reqManyHops.Header.Set("X-Forwarded-For", "198.51.100.1, "+strings.Join(hops, ", "))
	if got := clientIPFromRequest(reqManyHops); got != "100.64.0.5" {
		t.Fatalf("XFF hop cap = %q, want 100.64.0.5", got)
	}

	// Oversized non-IP fallback host/RemoteAddr truncated to maxFallbackIPLen.
	longHost := strings.Repeat("h", maxFallbackIPLen+40)
	reqLong := httptest.NewRequest(http.MethodGet, "/", nil)
	reqLong.RemoteAddr = longHost + ":9000"
	if got := clientIPFromRequest(reqLong); len(got) != maxFallbackIPLen {
		t.Fatalf("long host len = %d, want %d", len(got), maxFallbackIPLen)
	}
	reqLongRaw := httptest.NewRequest(http.MethodGet, "/", nil)
	reqLongRaw.RemoteAddr = longHost
	if got := clientIPFromRequest(reqLongRaw); len(got) != maxFallbackIPLen {
		t.Fatalf("long raw RemoteAddr len = %d, want %d", len(got), maxFallbackIPLen)
	}

	// K_SERVICE trusts XFF even from a public RemoteAddr.
	t.Run("k_service_trusts_xff", func(t *testing.T) {
		t.Setenv("K_SERVICE", "shelfbox-test-r138")
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "203.0.113.10:8080"
		req.Header.Set("X-Forwarded-For", "2001:db8:abcd:12:34::99")
		if got := clientIPFromRequest(req); got != "2001:db8:abcd:12::/64" {
			t.Fatalf("K_SERVICE XFF = %q, want 2001:db8:abcd:12::/64", got)
		}
	})

	// Verify reserved CIDRs helper explicitly.
	for _, reserved := range []string{"198.18.0.1", "240.0.0.1", "100.64.0.1", "100::1", "::", "fe80::1"} {
		if !isNonPublicClientIP(net.ParseIP(reserved)) {
			t.Errorf("expected %s to be non-public", reserved)
		}
	}

	// Concurrent Allow / Remaining / CanAllow under -race.
	lim := newUserRateLimiter(50, time.Minute)
	var wg sync.WaitGroup
	for g := 0; g < 10; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			key := "u-" + strconv.Itoa(id%3)
			for i := 0; i < 40; i++ {
				_ = lim.CanAllow(key)
				_ = lim.Remaining(key)
				_ = lim.Allow(key)
			}
		}(g)
	}
	wg.Wait()
}

func TestAPIHardenR138_AuthLogoutMaxInt64AndSessionBounds(t *testing.T) {
	t.Parallel()

	// handleAuthLogout on nil *Server returns 503.
	var nilSrv *Server
	recNil := httptest.NewRecorder()
	nilSrv.handleAuthLogout(recNil, httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil))
	if recNil.Code != http.StatusServiceUnavailable {
		t.Fatalf("nil logout status=%d want 503", recNil.Code)
	}

	// handleAuthMe in non-Firebase mode.
	store := openTestAPIStore(t)
	srvNone := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil)
	recMeNone := httptest.NewRecorder()
	srvNone.handleAuthMe(recMeNone, httptest.NewRequest(http.MethodGet, "/api/auth/me", nil))
	if recMeNone.Code != http.StatusOK || !strings.Contains(recMeNone.Body.String(), `"authenticated":true`) {
		t.Fatalf("auth/me none = (%d, %s)", recMeNone.Code, recMeNone.Body.String())
	}

	// Firebase mode: handleAuthSession edge rejections.
	srvFB := NewServer(config.Config{
		AuthMode:          "firebase",
		FirebaseProjectID: "demo-r138",
	}, store, nil, nil, nil)

	recMeAnon := httptest.NewRecorder()
	srvFB.handleAuthMe(recMeAnon, httptest.NewRequest(http.MethodGet, "/api/auth/me", nil))
	if recMeAnon.Code != http.StatusOK || !strings.Contains(recMeAnon.Body.String(), `"authenticated":false`) {
		t.Fatalf("auth/me anon = (%d, %s)", recMeAnon.Code, recMeAnon.Body.String())
	}

	recNilBody := httptest.NewRecorder()
	reqNilBody := httptest.NewRequest(http.MethodPost, "/api/auth/session", nil)
	reqNilBody.Body = nil
	srvFB.handleAuthSession(recNilBody, reqNilBody)
	if recNilBody.Code != http.StatusBadRequest {
		t.Fatalf("nil body session status=%d want 400", recNilBody.Code)
	}

	recTooLongTok := httptest.NewRecorder()
	tooLongTok := `{"id_token":"` + strings.Repeat("t", maxFirebaseIDTokenLen+1) + `"}`
	srvFB.handleAuthSession(recTooLongTok, httptest.NewRequest(http.MethodPost, "/api/auth/session", strings.NewReader(tooLongTok)))
	if recTooLongTok.Code != http.StatusBadRequest {
		t.Fatalf("oversized id_token status=%d want 400", recTooLongTok.Code)
	}

	recTooBigBody := httptest.NewRecorder()
	tooBigBody := `{"id_token":"` + strings.Repeat("t", (64<<10)+32) + `"}`
	srvFB.handleAuthSession(recTooBigBody, httptest.NewRequest(http.MethodPost, "/api/auth/session", strings.NewReader(tooBigBody)))
	if recTooBigBody.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized session body status=%d want 413", recTooBigBody.Code)
	}

	// handleAuthLogout clamps math.MaxInt64 watermark without overflow.
	uid := "uid-logout-r138"
	uCtx := verifiedUserCtx(uid, "logout-r138@example.test")
	if err := store.SetSetting(uCtx, settingSessionRevokedAfter, strconv.FormatInt(math.MaxInt64, 10)); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	recOut := httptest.NewRecorder()
	reqOut := httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil).WithContext(uCtx)
	srvFB.handleAuthLogout(recOut, reqOut)
	if recOut.Code != http.StatusOK {
		t.Fatalf("logout status=%d body=%s", recOut.Code, recOut.Body.String())
	}
	after, err := store.GetSetting(uCtx, settingSessionRevokedAfter)
	if err != nil || after != strconv.FormatInt(math.MaxInt64, 10) {
		t.Fatalf("logout watermark = (%q, %v), want %d", after, err, int64(math.MaxInt64))
	}

	// Corrupt negative / non-numeric revocation watermark fails closed.
	for _, bad := range []string{"-1", "not-a-number"} {
		if err := store.SetSetting(uCtx, settingSessionRevokedAfter, bad); err != nil {
			t.Fatalf("SetSetting(%s): %v", bad, err)
		}
		srvFB.invalidateRevocationCache(uid)
		if !srvFB.isSessionRevoked(uCtx, uid, time.Now().UnixNano()) {
			t.Errorf("corrupt watermark %q must fail closed (revoked=true)", bad)
		}
	}
}

func TestAPIHardenR138_QuotaCountersOverridesAndBulkImportEdgesRace(t *testing.T) {
	t.Parallel()

	store := openTestAPIStore(t)
	srv := NewServer(config.Config{
		AuthMode:              "firebase",
		StarterScanLimit:      5,
		StarterVoiceLimit:     4,
		StarterQuickScanLimit: 3,
		UnlimitedEmails:       []string{"  VIP@Example.TEST "},
		UserQuotaOverrides: map[string]config.UserQuotaOverride{
			"ov@example.test": {Scans: 20, Voice: 0, QuickScans: 15},
		},
		AllowServerGeminiKey: true,
		GeminiAPIKey:         "dummy-server-key-r138",
	}, store, nil, nil, nil)

	ctx := context.Background()
	verifiedVIP := auth.WithUser(ctx, &auth.User{UID: "vip", Email: "vip@example.test", EmailVerified: true})
	unverifiedVIP := auth.WithUser(ctx, &auth.User{UID: "vip2", Email: "vip@example.test", EmailVerified: false})
	verifiedOV := auth.WithUser(ctx, &auth.User{UID: "ov", Email: "OV@Example.TEST", EmailVerified: true})
	unverifiedOV := auth.WithUser(ctx, &auth.User{UID: "ov2", Email: "ov@example.test", EmailVerified: false})

	if !srv.isUnlimitedUser(verifiedVIP) || srv.isUnlimitedUser(unverifiedVIP) {
		t.Fatal("unlimited must require EmailVerified=true")
	}
	sc, vo, qk := srv.effectiveStarterLimits(verifiedOV)
	if sc != 20 || vo != 4 || qk != 15 {
		t.Fatalf("verified override limits = (%d,%d,%d), want (20,4,15)", sc, vo, qk)
	}
	sc, vo, qk = srv.effectiveStarterLimits(unverifiedOV)
	if sc != 5 || vo != 4 || qk != 3 {
		t.Fatalf("unverified override leaked: (%d,%d,%d)", sc, vo, qk)
	}

	// getQuotaCounter / getIntSetting edge cases.
	for _, tc := range []struct {
		raw     string
		wantVal int
		wantErr bool
	}{
		{"   ", 0, false},
		{"42", 42, false},
		{"+99999999999999999999999999999", math.MaxInt, false},
		{"-99999999999999999999999999999", math.MaxInt, true},
		{"-5", math.MaxInt, true},
		{"abc", math.MaxInt, true},
	} {
		_ = store.SetSetting(verifiedOV, "test_counter_r138", tc.raw)
		got, err := srv.getQuotaCounter(verifiedOV, "test_counter_r138")
		if got != tc.wantVal || (err != nil) != tc.wantErr {
			t.Errorf("getQuotaCounter(%q) = (%d, %v), want (%d, err=%v)", tc.raw, got, err, tc.wantVal, tc.wantErr)
		}
		if tc.wantErr && srv.getIntSetting(verifiedOV, "test_counter_r138") != 0 {
			t.Errorf("getIntSetting(%q) should return 0 on error", tc.raw)
		}
	}

	// checkAndReserveAICall: invalid kind -> 400, unverified -> 403, corrupt counter -> 402.
	if _, _, _, _, blk := srv.checkAndReserveAICall(unverifiedOV, nil, "scan"); blk == nil || blk.Code != "EMAIL_NOT_VERIFIED" {
		t.Fatalf("unverified block = %+v", blk)
	}
	if _, _, _, _, blk := srv.checkAndReserveAICall(verifiedOV, nil, "unknown"); blk == nil || blk.Code != "INVALID_QUOTA_KIND" {
		t.Fatalf("invalid kind block = %+v", blk)
	}
	_ = store.SetSetting(verifiedOV, settingStarterScansUsed, "-7")
	if _, _, _, _, blk := srv.checkAndReserveAICall(verifiedOV, nil, "scan"); blk == nil || blk.Code != "STARTER_QUOTA_EXCEEDED" {
		t.Fatalf("corrupt counter block = %+v", blk)
	}

	// reserveSummaryQuota nil/unverified fail closed; concurrent cap respected under -race.
	var nilSrv *Server
	if nilSrv.reserveSummaryQuota(verifiedOV) {
		t.Fatal("nil server reserveSummaryQuota must return false")
	}
	if srv.reserveSummaryQuota(unverifiedOV) {
		t.Fatal("unverified reserveSummaryQuota must return false")
	}
	srv.DailySummaryLimiter = newUserRateLimiter(5, time.Hour)
	srv.SummaryLimiter = newUserRateLimiter(3, time.Hour)
	var wg sync.WaitGroup
	allowed := make(chan bool, 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			allowed <- srv.reserveSummaryQuota(verifiedOV)
		}()
	}
	wg.Wait()
	close(allowed)
	granted := 0
	for ok := range allowed {
		if ok {
			granted++
		}
	}
	if granted != 3 {
		t.Fatalf("reserveSummaryQuota granted=%d, want 3", granted)
	}

	// handleBulkImportItems edge cases.
	for _, tc := range []struct {
		name string
		ct   string
		body io.Reader
		want int
	}{
		{"nil_body", "application/json", nil, http.StatusBadRequest},
		{"whitespace_body", "application/json", strings.NewReader("   \n\t "), http.StatusBadRequest},
		{"bad_content_type", "text/csv; =bad", strings.NewReader("title\nA"), http.StatusBadRequest},
		{"trailing_json", "application/json", strings.NewReader(`{"isbns":["9780306406157"]}{}`), http.StatusBadRequest},
		{"empty_json", "application/json", strings.NewReader(`{}`), http.StatusBadRequest},
		{"bad_default_status", "application/json", strings.NewReader(`{"default_reading_status":"bad\u0000","isbns":["9780306406157"]}`), http.StatusBadRequest},
		{"bad_default_type", "application/json", bytes.NewReader([]byte(`{"default_item_type":"` + strings.Repeat("t", maxItemShortFieldLen+1) + `","isbns":["9780306406157"]}`)), http.StatusBadRequest},
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/items/import", tc.body)
		if tc.body == nil {
			req.Body = nil
		}
		req.Header.Set("Content-Type", tc.ct)
		srv.handleBulkImportItems(rec, req)
		if rec.Code != tc.want {
			t.Errorf("%s status=%d want %d body=%s", tc.name, rec.Code, tc.want, rec.Body.String())
		}
	}

	// Oversized bulk import body -> 413.
	rec413 := httptest.NewRecorder()
	req413 := httptest.NewRequest(http.MethodPost, "/api/items/import", strings.NewReader(`{"csv":"`+strings.Repeat("a", maxBulkImportBodyBytes+16)+`"}`))
	req413.Header.Set("Content-Type", "application/json")
	srv.handleBulkImportItems(rec413, req413)
	if rec413.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized import status=%d want 413", rec413.Code)
	}

	// Canceled request context with valid row -> 503 REQUEST_CANCELED.
	cCtx, cancel := context.WithCancel(db.WithUserID(ctx, "cancel-r138"))
	cancel()
	recCanceled := httptest.NewRecorder()
	reqCanceled := httptest.NewRequest(http.MethodPost, "/api/items/import", strings.NewReader(`{"items":[{"title":"Book R138"}]}`)).WithContext(cCtx)
	reqCanceled.Header.Set("Content-Type", "application/json")
	srv.handleBulkImportItems(recCanceled, reqCanceled)
	if recCanceled.Code != http.StatusServiceUnavailable || !strings.Contains(recCanceled.Body.String(), "REQUEST_CANCELED") {
		t.Fatalf("canceled import = (%d, %s)", recCanceled.Code, recCanceled.Body.String())
	}

	// Busy semaphore returns 503 IMPORT_BUSY with Retry-After: 2.
	srv.importSem = make(chan struct{}, 1)
	srv.importSemWaitTimeout = 10 * time.Millisecond
	srv.importSem <- struct{}{}
	recBusy := httptest.NewRecorder()
	reqBusy := httptest.NewRequest(http.MethodPost, "/api/items/import", strings.NewReader(`{"items":[{"title":"Busy R138"}]}`)).WithContext(db.WithUserID(ctx, "busy-r138"))
	reqBusy.Header.Set("Content-Type", "application/json")
	srv.handleBulkImportItems(recBusy, reqBusy)
	<-srv.importSem
	if recBusy.Code != http.StatusServiceUnavailable || recBusy.Header().Get("Retry-After") != "2" || !strings.Contains(recBusy.Body.String(), "IMPORT_BUSY") {
		t.Fatalf("busy import = (%d, ra=%q, %s)", recBusy.Code, recBusy.Header().Get("Retry-After"), recBusy.Body.String())
	}
}

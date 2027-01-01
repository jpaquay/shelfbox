package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"

	"github.com/jpaquay/shelfbox/internal/auth"
	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/web"
)

func TestStaticEmbedNoDirListingDotfileOrWSFallbackR60(t *testing.T) {
	store := openTestAPIStore(t)

	// Custom FS containing a dotdir, dotfile, and .go source to verify buildStaticAssets
	// enforces embed hygiene even when callers pass a non-embed fs.FS.
	customFS := fstest.MapFS{
		"index.html":        {Data: []byte("<!doctype html><html><body>ok</body></html>")},
		"app.js":            {Data: []byte("console.log('ok');")},
		"embed.go":          {Data: []byte("package web\n")},
		".env":              {Data: []byte("SECRET=dummy-val")},
		".hidden/leak.txt":  {Data: []byte("hidden")},
		"views/item.js":     {Data: []byte("export const x = 1;")},
		"views/.secret.txt": {Data: []byte("secret")},
		"views/extra.go":    {Data: []byte("package views\n")},
	}

	hashes, cache := buildStaticAssets(customFS)
	for _, forbidden := range []string{"embed.go", ".env", ".hidden/leak.txt", "views/.secret.txt", "views/extra.go"} {
		if _, ok := cache[forbidden]; ok {
			t.Errorf("buildStaticAssets cached forbidden file %q", forbidden)
		}
		if _, ok := hashes[forbidden]; ok {
			t.Errorf("buildStaticAssets hashed forbidden file %q", forbidden)
		}
	}
	if _, ok := cache["views/item.js"]; !ok {
		t.Fatal("expected legitimate asset views/item.js to be cached")
	}

	srv := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, web.Assets)
	h := srv.Handler()

	// Directory paths must return 404 (no HTML directory listing or redirect).
	for _, p := range []string{"/views", "/views/", "/locales", "/locales/"} {
		req := httptest.NewRequest(http.MethodGet, "https://shelfbox.example.test"+p, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s status = %d body=%q, want 404", p, rec.Code, rec.Body.String())
		}
	}

	// Dot-prefixed paths without a dedicated mux route must return 404 (not SPA index.html).
	for _, p := range []string{"/.env", "/.git/config", "/.htaccess", "/views/.secret", "/.well-known/unknown"} {
		req := httptest.NewRequest(http.MethodGet, "https://shelfbox.example.test"+p, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s status = %d, want 404", p, rec.Code)
		}
	}

	// Exact /api, /ws, and /ws/* (unregistered or when Voice is nil) must return 404 JSON
	// with Cache-Control: no-store instead of falling back to index.html.
	for _, p := range []string{"/api", "/ws", "/ws/unknown"} {
		req := httptest.NewRequest(http.MethodGet, "https://shelfbox.example.test"+p, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s status = %d body=%q, want 404", p, rec.Code, rec.Body.String())
		}
		if gotCC := rec.Header().Get("Cache-Control"); gotCC != "no-store" {
			t.Errorf("GET %s Cache-Control = %q, want 'no-store'", p, gotCC)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
			t.Errorf("GET %s Content-Type = %q, want application/json", p, ct)
		}
	}
	// Registered /ws/voice must also carry Cache-Control: no-store on non-101 error responses.
	wsVoiceReq := httptest.NewRequest(http.MethodGet, "https://shelfbox.example.test/ws/voice", nil)
	wsVoiceRec := httptest.NewRecorder()
	h.ServeHTTP(wsVoiceRec, wsVoiceReq)
	if wsVoiceRec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("GET /ws/voice Cache-Control = %q, want 'no-store'", wsVoiceRec.Header().Get("Cache-Control"))
	}
	// Direct handleStatic call for /ws/voice must return 404 JSON (never index.html).
	wsStaticRec := httptest.NewRecorder()
	srv.handleStatic(wsStaticRec, httptest.NewRequest(http.MethodGet, "https://shelfbox.example.test/ws/voice", nil))
	if wsStaticRec.Code != http.StatusNotFound {
		t.Errorf("handleStatic /ws/voice status = %d, want 404", wsStaticRec.Code)
	}

	// Well-known security.txt route remains registered and served cleanly.
	secReq := httptest.NewRequest(http.MethodGet, "https://shelfbox.example.test/.well-known/security.txt", nil)
	secRec := httptest.NewRecorder()
	h.ServeHTTP(secRec, secReq)
	if secRec.Code != http.StatusOK {
		t.Fatalf("GET /.well-known/security.txt status = %d, want 200", secRec.Code)
	}

	// SPA route without extension still serves index.html.
	spaReq := httptest.NewRequest(http.MethodGet, "https://shelfbox.example.test/collection", nil)
	spaRec := httptest.NewRecorder()
	h.ServeHTTP(spaRec, spaReq)
	if spaRec.Code != http.StatusOK || !strings.Contains(spaRec.Body.String(), "<!doctype html>") {
		t.Fatalf("GET /collection status = %d, want 200 index.html", spaRec.Code)
	}

	// Nil WebFS fails closed with 404 instead of panicking.
	nilSrv := &Server{}
	nilRec := httptest.NewRecorder()
	nilSrv.handleStatic(nilRec, httptest.NewRequest(http.MethodGet, "/", nil))
	if nilRec.Code != http.StatusNotFound {
		t.Fatalf("nil WebFS status = %d, want 404", nilRec.Code)
	}
}

func TestPublicBaseURLWhitespaceAndOriginPortValidationR60(t *testing.T) {
	store := openTestAPIStore(t)

	// Invalid empty-host ports and non-canonical port strings must be dropped.
	raw := []string{
		":8080",
		"https://:8080",
		"[]:8080",
		"[]",
		"app.example.test:080",
		"app.example.test:+80",
		"app.example.test:443",
		"  https://valid.example.test  ",
	}
	got := sanitizeOriginPatterns("  https://shelfbox.example.test  ", raw)
	want := []string{
		"shelfbox.example.test",
		"app.example.test:443",
		"valid.example.test",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("sanitizeOriginPatterns = %#v, want %#v", got, want)
	}

	// Padded https:// PublicBaseURL must still enable ForceSecureCookie, block http://
	// Origin downgrade, and omit ws:// from CSP connect-src.
	srv, err := NewServerWithError(config.Config{
		AuthMode:            "  Firebase ",
		FirebaseProjectID:   "proj-r60",
		StorageBackend:      "firestore",
		PublicBaseURL:       "  https://shelfbox.example.test  ",
		SessionSecret:       strings.Repeat("s", 32),
		KeyEncryptionSecret: strings.Repeat("k", 32),
	}, store, nil, nil, web.Assets)
	if err != nil {
		t.Fatalf("NewServerWithError: %v", err)
	}
	if !srv.Auth.ForceSecureCookie {
		t.Fatal("expected ForceSecureCookie=true for whitespace-padded https:// PublicBaseURL")
	}

	csp := srv.contentSecurityPolicy()
	if strings.Contains(csp, "ws://shelfbox.example.test") {
		t.Fatalf("CSP must not emit ws:// when PublicBaseURL is https://: %s", csp)
	}
	if !strings.Contains(csp, "wss://shelfbox.example.test") {
		t.Fatalf("CSP missing wss://shelfbox.example.test: %s", csp)
	}

	// Mixed-case / padded AuthMode must enforce CSRF on /api and /ws/* (not just /ws/voice).
	cookieTok, err := srv.Auth.SignToken(auth.User{UID: "uid-r60", EmailVerified: true})
	if err != nil {
		t.Fatalf("SignToken: %v", err)
	}
	h := srv.Handler()

	// HTTP origin downgrade must be rejected even without X-Forwarded-Proto.
	reqDown := httptest.NewRequest(http.MethodPost, "http://shelfbox.example.test/api/locations", strings.NewReader(`{"name":"X"}`))
	reqDown.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: cookieTok})
	reqDown.Header.Set("Origin", "http://shelfbox.example.test")
	recDown := httptest.NewRecorder()
	h.ServeHTTP(recDown, reqDown)
	if recDown.Code != http.StatusForbidden {
		t.Fatalf("http downgrade with padded https PublicBaseURL = %d, want 403", recDown.Code)
	}

	// Explicit empty Origin header must fail closed even with Sec-Fetch-Site: same-origin.
	reqEmptyOrigin := httptest.NewRequest(http.MethodPost, "https://shelfbox.example.test/api/locations", strings.NewReader(`{"name":"X"}`))
	reqEmptyOrigin.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: cookieTok})
	reqEmptyOrigin.Header.Set("Origin", "   ")
	reqEmptyOrigin.Header.Set("Sec-Fetch-Site", "same-origin")
	recEmptyOrigin := httptest.NewRecorder()
	h.ServeHTTP(recEmptyOrigin, reqEmptyOrigin)
	if recEmptyOrigin.Code != http.StatusForbidden {
		t.Fatalf("explicit empty Origin with Sec-Fetch-Site: same-origin = %d, want 403", recEmptyOrigin.Code)
	}

	// Non-voice /ws/* path must enforce CSRF and return Cache-Control: no-store.
	reqWS := httptest.NewRequest(http.MethodGet, "https://shelfbox.example.test/ws/other", nil)
	reqWS.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: cookieTok})
	reqWS.Header.Set("Origin", "https://evil.example.test")
	recWS := httptest.NewRecorder()
	h.ServeHTTP(recWS, reqWS)
	if recWS.Code != http.StatusForbidden {
		t.Fatalf("GET /ws/other with untrusted origin = %d, want 403", recWS.Code)
	}
	if recWS.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("GET /ws/other Cache-Control = %q, want 'no-store'", recWS.Header().Get("Cache-Control"))
	}

	// /api/auth/me and /api/auth/config must honor normalized AuthMode ("firebase").
	reqMe := httptest.NewRequest(http.MethodGet, "https://shelfbox.example.test/api/auth/me", nil)
	recMe := httptest.NewRecorder()
	h.ServeHTTP(recMe, reqMe)
	if !strings.Contains(recMe.Body.String(), `"auth_mode":"firebase"`) || !strings.Contains(recMe.Body.String(), `"authenticated":false`) {
		t.Fatalf("/api/auth/me mismatched normalized AuthMode: %s", recMe.Body.String())
	}

	// /api exact path must return 401 with no-store in firebase mode.
	reqAPIExact := httptest.NewRequest(http.MethodGet, "https://shelfbox.example.test/api", nil)
	recAPIExact := httptest.NewRecorder()
	h.ServeHTTP(recAPIExact, reqAPIExact)
	if recAPIExact.Code != http.StatusUnauthorized || recAPIExact.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("GET /api status=%d cc=%q, want 401 no-store", recAPIExact.Code, recAPIExact.Header().Get("Cache-Control"))
	}

	// Concurrent verification of middleware invariants under -race.
	var wg sync.WaitGroup
	var bad atomic.Int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 15; j++ {
				ctx := context.Background()
				r1 := httptest.NewRequest(http.MethodGet, "https://shelfbox.example.test/views/", nil).WithContext(ctx)
				w1 := httptest.NewRecorder()
				h.ServeHTTP(w1, r1)
				if w1.Code != http.StatusNotFound {
					bad.Add(1)
				}
				r2 := httptest.NewRequest(http.MethodPost, "https://shelfbox.example.test/api/locations", strings.NewReader(`{"name":"X"}`)).WithContext(ctx)
				r2.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: cookieTok})
				r2.Header.Set("Origin", "")
				r2.Header.Set("Sec-Fetch-Site", "same-origin")
				w2 := httptest.NewRecorder()
				h.ServeHTTP(w2, r2)
				if w2.Code != http.StatusForbidden {
					bad.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	if bad.Load() != 0 {
		t.Fatalf("concurrent R60 middleware checks had %d failures", bad.Load())
	}
}

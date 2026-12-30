package api

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jpaquay/shelfbox/internal/auth"
	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/crypto"
	"github.com/jpaquay/shelfbox/internal/db"
	"github.com/jpaquay/shelfbox/web"
)

func TestSecurityHeadersRegressionSuite(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Config{
		DataDir:   tmp,
		DBPath:    filepath.Join(tmp, "shelfbox.db"),
		CoversDir: filepath.Join(tmp, "covers"),
		ScansDir:  filepath.Join(tmp, "scans"),
		AuthMode:  "none",
	}
	ctx := context.Background()
	store, err := db.Open(ctx, cfg.DBPath)
	if err != nil {
		t.Fatalf("Open DB: %v", err)
	}
	defer store.Close()

	srv := NewServer(cfg, store, nil, nil, web.Assets)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	endpoints := []struct {
		name       string
		method     string
		path       string
		body       string
		wantStatus int
		isAPI      bool
	}{
		{
			name:       "root HTML",
			method:     http.MethodGet,
			path:       "/",
			wantStatus: http.StatusOK,
			isAPI:      false,
		},
		{
			name:       "security metadata txt",
			method:     http.MethodGet,
			path:       "/.well-known/security.txt",
			wantStatus: http.StatusOK,
			isAPI:      false,
		},
		{
			name:       "liveness probe",
			method:     http.MethodGet,
			path:       "/livez",
			wantStatus: http.StatusOK,
			isAPI:      false,
		},
		{
			name:       "readiness probe",
			method:     http.MethodGet,
			path:       "/readyz",
			wantStatus: http.StatusOK,
			isAPI:      false,
		},
		{
			name:       "health probe",
			method:     http.MethodGet,
			path:       "/healthz",
			wantStatus: http.StatusOK,
			isAPI:      false,
		},
		{
			name:       "pwa manifest",
			method:     http.MethodGet,
			path:       "/manifest.webmanifest",
			wantStatus: http.StatusOK,
			isAPI:      false,
		},
		{
			name:       "favicon SVG",
			method:     http.MethodGet,
			path:       "/favicon.svg",
			wantStatus: http.StatusOK,
			isAPI:      false,
		},
		{
			name:       "api list items",
			method:     http.MethodGet,
			path:       "/api/items",
			wantStatus: http.StatusOK,
			isAPI:      true,
		},
		{
			name:       "api 404 missing endpoint",
			method:     http.MethodGet,
			path:       "/api/nonexistent-route-for-regression-test",
			wantStatus: http.StatusNotFound,
			isAPI:      true,
		},
		{
			name:       "api 400 bad request",
			method:     http.MethodPost,
			path:       "/api/items",
			body:       "{malformed-json:",
			wantStatus: http.StatusBadRequest,
			isAPI:      true,
		},
	}

	for _, ep := range endpoints {
		t.Run(ep.name, func(t *testing.T) {
			var bodyReader *strings.Reader
			if ep.body != "" {
				bodyReader = strings.NewReader(ep.body)
			} else {
				bodyReader = strings.NewReader("")
			}
			req, err := http.NewRequest(ep.method, ts.URL+ep.path, bodyReader)
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			if ep.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}

			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("Do request: %v", err)
			}
			res.Body.Close()

			if res.StatusCode != ep.wantStatus {
				t.Errorf("status = %d, want %d", res.StatusCode, ep.wantStatus)
			}

			// 1. Mandatory base security headers
			if got := res.Header.Get("X-Content-Type-Options"); got != "nosniff" {
				t.Errorf("X-Content-Type-Options = %q, want 'nosniff'", got)
			}
			if got := res.Header.Get("X-Frame-Options"); got != "DENY" {
				t.Errorf("X-Frame-Options = %q, want 'DENY'", got)
			}
			if got := res.Header.Get("Referrer-Policy"); got != "strict-origin-when-cross-origin" {
				t.Errorf("Referrer-Policy = %q, want 'strict-origin-when-cross-origin'", got)
			}
			if got := res.Header.Get("Cross-Origin-Opener-Policy"); got != "same-origin-allow-popups" {
				t.Errorf("Cross-Origin-Opener-Policy = %q, want 'same-origin-allow-popups'", got)
			}
			if got := res.Header.Get("Cross-Origin-Resource-Policy"); got != "same-origin" {
				t.Errorf("Cross-Origin-Resource-Policy = %q, want 'same-origin'", got)
			}
			if got := res.Header.Get("Permissions-Policy"); got != "camera=(self), microphone=(self), geolocation=(), payment=(), usb=(), interest-cohort=()" {
				t.Errorf("Permissions-Policy = %q, unexpected", got)
			}

			// 2. Strict Content-Security-Policy invariants
			csp := res.Header.Get("Content-Security-Policy")
			if csp == "" {
				t.Fatal("missing Content-Security-Policy header")
			}

			// Required directives (strict CSP preserving Firebase Auth origins without inline styles or blob:)
			mandatoryCSPDirectives := []string{
				"default-src 'self'",
				"object-src 'none'",
				"base-uri 'self'",
				"form-action 'self'",
				"frame-ancestors 'none'",
				"upgrade-insecure-requests",
				"style-src-elem 'self'",
				"style-src-attr 'none'",
				"script-src 'self' https://www.gstatic.com https://apis.google.com https://www.googletagmanager.com",
			}
			for _, directive := range mandatoryCSPDirectives {
				if !strings.Contains(csp, directive) {
					t.Errorf("CSP missing mandatory directive %q; got CSP=%q", directive, csp)
				}
			}
			// Forbidden directives (regression prevention)
			if strings.Contains(csp, "'unsafe-eval'") {
				t.Errorf("CSP must not contain 'unsafe-eval'; got %q", csp)
			}
			if strings.Contains(csp, "fonts.googleapis.com") {
				t.Errorf("CSP must not allow unused fonts.googleapis.com; got %q", csp)
			}
			// script-src must never contain unsafe-inline or blob:
			if scriptIdx := strings.Index(csp, "script-src "); scriptIdx >= 0 {
				scriptSection := csp[scriptIdx:]
				if semi := strings.Index(scriptSection, ";"); semi >= 0 {
					scriptSection = scriptSection[:semi]
				}
				if strings.Contains(scriptSection, "'unsafe-inline'") {
					t.Errorf("script-src must not contain 'unsafe-inline'; got %q", scriptSection)
				}
				if strings.Contains(scriptSection, "blob:") {
					t.Errorf("script-src must not contain blob:; got %q", scriptSection)
				}
			}
			// worker-src must never contain blob:
			if workerIdx := strings.Index(csp, "worker-src "); workerIdx >= 0 {
				workerSection := csp[workerIdx:]
				if semi := strings.Index(workerSection, ";"); semi >= 0 {
					workerSection = workerSection[:semi]
				}
				if strings.Contains(workerSection, "blob:") {
					t.Errorf("worker-src must not contain blob:; got %q", workerSection)
				}
			}
			// style-src-elem must never contain unsafe-inline
			styleElemIdx := strings.Index(csp, "style-src-elem ")
			if styleElemIdx >= 0 {
				styleElemSection := csp[styleElemIdx:]
				if semi := strings.Index(styleElemSection, ";"); semi >= 0 {
					styleElemSection = styleElemSection[:semi]
				}
				if strings.Contains(styleElemSection, "'unsafe-inline'") {
					t.Errorf("style-src-elem must not contain 'unsafe-inline'; got %q", styleElemSection)
				}
			}

			// 3. API Cache-Control isolation
			if ep.isAPI {
				if cc := res.Header.Get("Cache-Control"); cc != "no-store" {
					t.Errorf("API endpoint %s Cache-Control = %q, want 'no-store'", ep.path, cc)
				}
			}
		})
	}
}

func TestHSTSHeaderRegressionBehavior(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Config{
		DataDir:   tmp,
		DBPath:    filepath.Join(tmp, "shelfbox.db"),
		CoversDir: filepath.Join(tmp, "covers"),
		ScansDir:  filepath.Join(tmp, "scans"),
		AuthMode:  "none",
	}
	ctx := context.Background()
	store, err := db.Open(ctx, cfg.DBPath)
	if err != nil {
		t.Fatalf("Open DB: %v", err)
	}
	defer store.Close()

	srv := NewServer(cfg, store, nil, nil, web.Assets)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	const expectedHSTS = "max-age=31536000; includeSubDomains; preload"

	tests := []struct {
		name          string
		forwardProto  string
		wantHSTS      bool
		wantHSTSValue string
	}{
		{
			name:          "plain HTTP request without forward header omits HSTS (RFC 6797 §7.2)",
			forwardProto:  "",
			wantHSTS:      false,
			wantHSTSValue: "",
		},
		{
			name:          "explicit HTTP proto omits HSTS",
			forwardProto:  "http",
			wantHSTS:      false,
			wantHSTSValue: "",
		},
		{
			name:          "HTTPS forwarded proto injects preload HSTS",
			forwardProto:  "https",
			wantHSTS:      true,
			wantHSTSValue: expectedHSTS,
		},
		{
			name:          "case-insensitive HTTPS forwarded proto injects preload HSTS",
			forwardProto:  "HTTPS",
			wantHSTS:      true,
			wantHSTSValue: expectedHSTS,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, ts.URL+"/livez", nil)
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			if tc.forwardProto != "" {
				req.Header.Set("X-Forwarded-Proto", tc.forwardProto)
			}

			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("Do request: %v", err)
			}
			res.Body.Close()

			gotHSTS := res.Header.Get("Strict-Transport-Security")
			if tc.wantHSTS {
				if gotHSTS != tc.wantHSTSValue {
					t.Fatalf("Strict-Transport-Security = %q, want %q", gotHSTS, tc.wantHSTSValue)
				}
			} else {
				if gotHSTS != "" {
					t.Fatalf("Strict-Transport-Security must be empty for non-HTTPS request, got %q", gotHSTS)
				}
			}
		})
	}
}

func TestSanitizeOriginPatternsAndCSPInjectionGuard(t *testing.T) {
	raw := []string{
		"https://app.example.com",
		"APP.EXAMPLE.COM",
		"http://localhost:8080",
		"http://[::1]:8080",
		"*.example.com",
		"evil.example;script-src 'unsafe-inline'",
		"evil.example,https://other.example",
		"evil.example\" onload=\"alert(1)",
		"evil.example\r\nX-Injected: 1",
		"ftp://files.example.com",
		"javascript://alert(1)",
		"https://user:pass@app.example.com",
		"https://evil.example/path",
		"evil.example?q=1",
		"evil.example#frag",
		"   ",
	}
	got := sanitizeOriginPatterns("https://shelfbox.example.com", raw)
	want := []string{
		"shelfbox.example.com",
		"app.example.com",
		"localhost:8080",
		"[::1]:8080",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("sanitizeOriginPatterns = %#v, want %#v", got, want)
	}

	srv := NewServer(config.Config{
		AuthMode:       "firebase",
		PublicBaseURL:  "https://shelfbox.example.com",
		AllowedOrigins: raw,
		SessionSecret:  strings.Repeat("s", 32),
	}, openTestAPIStore(t), nil, nil, web.Assets)
	csp := srv.contentSecurityPolicy()
	for _, forbidden := range []string{"'unsafe-inline'", "'unsafe-eval'", "X-Injected", "files.example.com", "javascript", "user:pass", "*.example.com"} {
		if strings.Contains(csp, forbidden) {
			t.Fatalf("CSP leaked forbidden token %q: %s", forbidden, csp)
		}
	}
}

func TestConcurrentCORSOriginGuardAndSecurityHeadersRace(t *testing.T) {
	store := openTestAPIStore(t)
	srv := NewServer(config.Config{
		AuthMode:            "firebase",
		FirebaseProjectID:   "test-project",
		StorageBackend:      "firestore",
		PublicBaseURL:       "https://shelfbox.example.com",
		AllowedOrigins:      []string{"https://app.example.com", "evil.example;script-src 'unsafe-inline'"},
		SessionSecret:       strings.Repeat("s", 32),
		KeyEncryptionSecret: strings.Repeat("k", 32),
	}, store, nil, nil, web.Assets)
	h := srv.Handler()
	cookieTok, err := srv.Auth.SignToken(auth.User{UID: "uid-cors-race", Email: "race@example.com", EmailVerified: true})
	if err != nil {
		t.Fatalf("SignToken: %v", err)
	}

	cases := []struct {
		method     string
		path       string
		origin     string
		sfs        string
		proto      string
		withCookie bool
		wantStatus int
		wantHSTS   bool
	}{
		{http.MethodPost, "/api/locations", "https://evil.example", "", "https", true, http.StatusForbidden, true},
		{http.MethodPost, "/api/locations", "http://shelfbox.example.com", "", "https", true, http.StatusForbidden, true},
		{http.MethodPost, "/api/locations", "https://user@shelfbox.example.com", "", "https", true, http.StatusForbidden, true},
		{http.MethodPost, "/api/locations", "https://shelfbox.example.com/extra", "", "https", true, http.StatusForbidden, true},
		{http.MethodPost, "/api/locations", "", "cross-site", "https", true, http.StatusForbidden, true},
		{http.MethodPost, "/api/locations", "https://app.example.com", "", "https", false, http.StatusUnauthorized, true},
		{http.MethodGet, "/livez", "https://evil.example", "", "http", false, http.StatusOK, false},
		{http.MethodGet, "/api/items", "", "", "https, http", false, http.StatusUnauthorized, true},
	}

	var wg sync.WaitGroup
	var failures atomic.Int64
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for iter := 0; iter < 15; iter++ {
				for _, tc := range cases {
					req := httptest.NewRequest(tc.method, "http://shelfbox.example.com"+tc.path, nil)
					if tc.withCookie {
						req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: cookieTok})
					}
					if tc.origin != "" {
						req.Header.Set("Origin", tc.origin)
					}
					if tc.sfs != "" {
						req.Header.Set("Sec-Fetch-Site", tc.sfs)
					}
					if tc.proto != "" {
						req.Header.Set("X-Forwarded-Proto", tc.proto)
					}
					rec := httptest.NewRecorder()
					h.ServeHTTP(rec, req)
					if rec.Code != tc.wantStatus {
						t.Errorf("%s %s origin=%q sfs=%q status=%d want=%d", tc.method, tc.path, tc.origin, tc.sfs, rec.Code, tc.wantStatus)
						failures.Add(1)
					}
					if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
						failures.Add(1)
					}
					if tc.wantStatus == http.StatusForbidden && !strings.Contains(rec.Body.String(), "CSRF_ORIGIN_REJECTED") {
						t.Errorf("expected CSRF_ORIGIN_REJECTED, got %s", rec.Body.String())
						failures.Add(1)
					}
					hasHSTS := rec.Header().Get("Strict-Transport-Security") != ""
					if hasHSTS != tc.wantHSTS {
						t.Errorf("proto=%q hasHSTS=%v want=%v", tc.proto, hasHSTS, tc.wantHSTS)
						failures.Add(1)
					}
				}
			}
		}()
	}
	wg.Wait()
	if failures.Load() != 0 {
		t.Fatalf("encountered %d concurrent header/origin guard failures", failures.Load())
	}
}

func TestVaultKeyRotationAndLegacyUpgradeRace(t *testing.T) {
	store := openTestAPIStore(t)
	ctx := db.WithUserID(context.Background(), "uid-rot-1")
	oldSecret := strings.Repeat("1", crypto.MinVaultSecretBytes)
	newSecret := strings.Repeat("2", crypto.MinVaultSecretBytes)
	serverSyntheticKey := "AI" + "za" + strings.Repeat("S", 35)
	userSyntheticKey := "AI" + "za" + strings.Repeat("U", 35)

	// Seal legacy enc:v1: ciphertext with oldSecret.
	keyV1 := sha256.Sum256([]byte(oldSecret))
	block, err := aes.NewCipher(keyV1[:])
	if err != nil {
		t.Fatalf("aes.NewCipher: %v", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatalf("cipher.NewGCM: %v", err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		t.Fatalf("rand nonce: %v", err)
	}
	sealedV1 := gcm.Seal(nonce, nonce, []byte(userSyntheticKey), []byte("uid-rot-1:"+settingGeminiKey))
	legacyV1 := crypto.EncPrefixV1 + base64.RawStdEncoding.EncodeToString(sealedV1)
	if err := store.SetSetting(ctx, settingGeminiKey, legacyV1); err != nil {
		t.Fatalf("SetSetting legacyV1: %v", err)
	}

	// 1. Concurrent resolveGeminiConfigStatus with oldSecret upgrades enc:v1: -> enc:v2: without races.
	srvOld := NewServer(config.Config{
		AuthMode:             "none",
		AllowServerGeminiKey: true,
		GeminiAPIKey:         serverSyntheticKey,
		KeyEncryptionSecret:  oldSecret,
	}, store, nil, nil, nil)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, src, _, _, _, unreadable := srvOld.resolveGeminiConfigStatus(ctx)
			if unreadable || src != "settings" || got != userSyntheticKey {
				t.Errorf("unexpected resolve result: got=%q src=%q unreadable=%v", got, src, unreadable)
			}
		}()
	}
	wg.Wait()
	upgraded, err := store.GetSetting(ctx, settingGeminiKey)
	if err != nil || !strings.HasPrefix(upgraded, crypto.EncPrefixV2) {
		t.Fatalf("expected upgraded enc:v2: ciphertext, got %q err=%v", upgraded, err)
	}

	// 2. Rotating to newSecret must report unreadable and MUST NOT fall back to serverSyntheticKey.
	srvRotated := NewServer(config.Config{
		AuthMode:             "none",
		AllowServerGeminiKey: true,
		GeminiAPIKey:         serverSyntheticKey,
		KeyEncryptionSecret:  newSecret,
	}, store, nil, nil, nil)
	gotKey, gotSrc, _, _, _, unreadable := srvRotated.resolveGeminiConfigStatus(ctx)
	if !unreadable || gotSrc != "settings" || gotKey != "" {
		t.Fatalf("after rotation expected (\"\", \"settings\", unreadable=true), got (%q, %q, %v)", gotKey, gotSrc, unreadable)
	}

	// 3. handleTestAPIKey with use_saved=true returns 428 USER_KEY_UNREADABLE without leaking secrets.
	reqTest := httptest.NewRequest(http.MethodPost, "/api/settings/test-key", strings.NewReader(`{"use_saved":true}`)).WithContext(ctx)
	recTest := httptest.NewRecorder()
	srvRotated.handleTestAPIKey(recTest, reqTest)
	if recTest.Code != http.StatusPreconditionRequired {
		t.Fatalf("expected 428 USER_KEY_UNREADABLE, got %d body=%s", recTest.Code, recTest.Body.String())
	}
	var errOut map[string]any
	if err := json.Unmarshal(recTest.Body.Bytes(), &errOut); err != nil {
		t.Fatalf("decode error JSON: %v", err)
	}
	if errOut["code"] != "USER_KEY_UNREADABLE" {
		t.Fatalf("expected code USER_KEY_UNREADABLE, got %+v", errOut)
	}
	if strings.Contains(recTest.Body.String(), userSyntheticKey) || strings.Contains(recTest.Body.String(), newSecret) || strings.Contains(recTest.Body.String(), oldSecret) {
		t.Fatalf("error response leaked secret material: %s", recTest.Body.String())
	}

	// 4. handlePutSettings with broken VaultErr fails closed with 500 without leaking raw vault error.
	srvBrokenVault := NewServer(config.Config{
		AuthMode:            "firebase",
		StorageBackend:      "firestore",
		KeyEncryptionSecret: "too-short",
	}, store, nil, nil, nil)
	putBody, _ := json.Marshal(map[string]any{"gemini_api_key": userSyntheticKey, "verify_key": false})
	reqPut := httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(string(putBody))).WithContext(ctx)
	recPut := httptest.NewRecorder()
	srvBrokenVault.handlePutSettings(recPut, reqPut)
	if recPut.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on VaultErr, got %d body=%s", recPut.Code, recPut.Body.String())
	}
	if strings.Contains(recPut.Body.String(), "too-short") || strings.Contains(recPut.Body.String(), userSyntheticKey) {
		t.Fatalf("VaultErr response leaked sensitive detail: %s", recPut.Body.String())
	}

	// 5. Re-saving key with rotated secret clears unreadable state cleanly.
	reqReSave := httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(string(putBody))).WithContext(ctx)
	recReSave := httptest.NewRecorder()
	srvRotated.handlePutSettings(recReSave, reqReSave)
	if recReSave.Code != http.StatusOK {
		t.Fatalf("expected 200 re-saving key after rotation, got %d body=%s", recReSave.Code, recReSave.Body.String())
	}
	afterKey, afterSrc, _, _, _, afterUnreadable := srvRotated.resolveGeminiConfigStatus(ctx)
	if afterUnreadable || afterSrc != "settings" || afterKey != userSyntheticKey {
		t.Fatalf("after re-save expected (%q, \"settings\", false), got (%q, %q, %v)", userSyntheticKey, afterKey, afterSrc, afterUnreadable)
	}
}

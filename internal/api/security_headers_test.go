package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jpaquay/shelfbox/internal/config"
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

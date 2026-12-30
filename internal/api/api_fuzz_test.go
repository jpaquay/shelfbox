package api

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/db"
)

func FuzzSanitizeOriginPatterns(f *testing.F) {
	f.Add("https://shelfbox.example.com", "https://app.example.com:8443", "http://localhost:8080")
	f.Add("https://*.evil.com", "*", "https://user:pass@evil.com/path?q=1#frag")
	f.Add("", "   ", "HTTP://UPPER.EXAMPLE.COM")
	f.Add("://broken-url", "example.com/slash", "example.com\\backslash")

	f.Fuzz(func(t *testing.T, publicBaseURL, origin1, origin2 string) {
		out := sanitizeOriginPatterns(publicBaseURL, []string{origin1, origin2})
		seen := make(map[string]struct{}, len(out))
		for _, pat := range out {
			if pat == "" {
				t.Fatalf("returned empty origin pattern")
			}
			if strings.ContainsAny(pat, "* /\\?#@") {
				t.Fatalf("returned unsafe origin pattern %q", pat)
			}
			if pat != strings.ToLower(pat) {
				t.Fatalf("returned non-lowercased origin pattern %q", pat)
			}
			if _, dup := seen[pat]; dup {
				t.Fatalf("returned duplicate origin pattern %q", pat)
			}
			seen[pat] = struct{}{}
		}
	})
}

func FuzzIfNoneMatchMatches(f *testing.F) {
	f.Add(`"abc123"`, `"abc123"`)
	f.Add(`W/"abc123"`, `"abc123"`)
	f.Add(`"first", W/"second", "third"`, `"second"`)
	f.Add(`*`, `"anything"`)
	f.Add(`"unterminated`, `"unterminated"`)
	f.Add(`"escaped\"quote", "ok"`, `"ok"`)
	f.Add("", "")

	f.Fuzz(func(t *testing.T, header, etag string) {
		got := ifNoneMatchMatches(header, etag)
		if strings.TrimSpace(header) == "*" && !got {
			t.Fatalf("wildcard If-None-Match must match, etag=%q", etag)
		}
		if strings.TrimSpace(header) == "" && got {
			t.Fatalf("empty If-None-Match must not match, etag=%q", etag)
		}
	})
}

func FuzzSanitizeCSVCell(f *testing.F) {
	f.Add("=SUM(A1:A2)")
	f.Add("+1+1")
	f.Add("-2+3")
	f.Add("@HYPERLINK(\"http://evil.example\")")
	f.Add("|cmd|'/C calc'!A0")
	f.Add(" \t=cmd|' /C calc'!A0")
	f.Add("\xff=1+1")
	f.Add("\r\n=1")
	f.Add("Normal Book Title")
	f.Add("")

	f.Fuzz(func(t *testing.T, cell string) {
		out := sanitizeCSVCell(cell)
		if out == "" {
			return
		}
		switch out[0] {
		case '=', '+', '-', '@', '|', '\t', '\r':
			t.Fatalf("sanitizeCSVCell(%q) left dangerous leading byte %q in %q", cell, out[0], out)
		}
	})
}

func FuzzDecodeJSONAndOriginGuard(f *testing.F) {
	f.Add([]byte(`{"title":"Dune","item_type":"book","rating":5}`), "https://shelfbox.example.com", "shelfbox.example.com", "same-origin")
	f.Add([]byte(`{"title":"","item_type":"invalid","rating":"not-an-int"}`), "https://evil.example.com", "shelfbox.example.com", "cross-site")
	f.Add([]byte(`{{{broken`), "javascript:alert(1)", "localhost:8080", "")
	f.Add([]byte{}, "", "localhost:8080", "none")

	srv := &Server{
		Cfg: config.Config{
			AuthMode:       "firebase",
			PublicBaseURL:  "https://shelfbox.example.com",
			AllowedOrigins: []string{"https://app.example.com"},
		},
	}

	f.Fuzz(func(t *testing.T, body []byte, origin, host, secFetchSite string) {
		req := httptest.NewRequest(http.MethodPost, "https://shelfbox.example.com/api/items", bytes.NewReader(body))
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if host != "" {
			req.Host = host
		}
		if secFetchSite != "" {
			req.Header.Set("Sec-Fetch-Site", secFetchSite)
		}

		var in db.ItemInput
		_ = decodeJSON(req, &in)
		_ = srv.isTrustedOrigin(req)
	})
}

func FuzzListItemsQueryParsing(f *testing.F) {
	f.Add("q=dune&item_type=book&limit=20&offset=0&loaned=true&sort=title")
	f.Add("q=hello world&limit=10")
	f.Add("limit=-1&offset=-999&loaned=maybe&sort=unknown")
	f.Add("q=%00%ff%fe&limit=999999999999999999999&offset=abc")
	f.Add("")

	store, err := db.Open(context.Background(), filepath.Join(f.TempDir(), "fuzz.db"))
	if err != nil {
		f.Fatalf("db.Open: %v", err)
	}
	f.Cleanup(func() { _ = store.Close() })

	srv := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil)

	f.Fuzz(func(t *testing.T, rawQuery string) {
		req := httptest.NewRequest(http.MethodGet, "/api/items", nil)
		req.URL.RawQuery = rawQuery
		rec := httptest.NewRecorder()
		srv.handleListItems(rec, req)
		switch rec.Code {
		case http.StatusOK, http.StatusBadRequest, http.StatusInternalServerError:
			// Must always emit valid JSON with application/json content type.
			if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
				t.Fatalf("expected JSON content-type for status %d, got %q", rec.Code, ct)
			}
		default:
			t.Fatalf("unexpected status %d for query %q: %s", rec.Code, rawQuery, rec.Body.String())
		}
	})
}

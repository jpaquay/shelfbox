package api

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jpaquay/shelfbox/internal/auth"
	"github.com/jpaquay/shelfbox/internal/blob"
	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/db"
	"github.com/jpaquay/shelfbox/internal/enrich"
)

type failingStore struct {
	db.Store
	pingErr          error
	getSettingErr    error
	setSettingErr    error
	listSeriesErr    error
	listLocationsErr error
	listLabelsErr    error
	setItemCoverErr  error
	getItemErr       error
}

func (f *failingStore) Ping(ctx context.Context) error {
	if f.pingErr != nil {
		return f.pingErr
	}
	return f.Store.Ping(ctx)
}

func (f *failingStore) GetSetting(ctx context.Context, key string) (string, error) {
	if f.getSettingErr != nil {
		return "", f.getSettingErr
	}
	return f.Store.GetSetting(ctx, key)
}

func (f *failingStore) SetSetting(ctx context.Context, key, value string) error {
	if f.setSettingErr != nil {
		return f.setSettingErr
	}
	return f.Store.SetSetting(ctx, key, value)
}

func (f *failingStore) ListSeries(ctx context.Context) ([]db.Series, error) {
	if f.listSeriesErr != nil {
		return nil, f.listSeriesErr
	}
	return f.Store.ListSeries(ctx)
}

func (f *failingStore) ListLocations(ctx context.Context) ([]db.Location, error) {
	if f.listLocationsErr != nil {
		return nil, f.listLocationsErr
	}
	return f.Store.ListLocations(ctx)
}

func (f *failingStore) ListLabels(ctx context.Context) ([]db.Label, error) {
	if f.listLabelsErr != nil {
		return nil, f.listLabelsErr
	}
	return f.Store.ListLabels(ctx)
}

func (f *failingStore) SetItemCover(ctx context.Context, id, coverPath, sourceURL string) error {
	if f.setItemCoverErr != nil {
		return f.setItemCoverErr
	}
	return f.Store.SetItemCover(ctx, id, coverPath, sourceURL)
}

func (f *failingStore) GetItem(ctx context.Context, id string) (*db.Item, error) {
	if f.getItemErr != nil {
		return nil, f.getItemErr
	}
	return f.Store.GetItem(ctx, id)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func newEdgeTestStore(t *testing.T) db.Store {
	t.Helper()
	tmp := t.TempDir()
	store, err := db.Open(context.Background(), filepath.Join(tmp, "edge.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestHandleReadyz(t *testing.T) {
	baseStore := newEdgeTestStore(t)

	okSrv := NewServer(config.Config{DataDir: t.TempDir()}, baseStore, nil, nil, nil)
	rec := httptest.NewRecorder()
	okSrv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for healthy store, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"ready"`) {
		t.Fatalf("expected ready payload, got %s", rec.Body.String())
	}

	badStore := &failingStore{Store: baseStore, pingErr: errors.New("ping boom")}
	badSrv := NewServer(config.Config{DataDir: t.TempDir()}, badStore, nil, nil, nil)
	rec = httptest.NewRecorder()
	badSrv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 for failing Ping, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "database unavailable") {
		t.Fatalf("expected database unavailable message, got %s", rec.Body.String())
	}
}

func TestAcceptsGzip(t *testing.T) {
	cases := []struct {
		header string
		want   bool
	}{
		{"", false},
		{"gzip", true},
		{"br, GZIP;q=0.8", true},
		{"gzip;q=0", false},
		{"gzip;q=0, br", false},
		{"gzip;q=0.0", false},
		{"gzip;q=0.000", false},
		{"gzip;q=invalid", false},
		{"gzip;q=-0.5", false},
		{"gzip;q=0.5", true},
		{"deflate, br", false},
		{"gzip;q=0.001, identity", true},
	}
	for _, tc := range cases {
		if got := acceptsGzip(tc.header); got != tc.want {
			t.Errorf("acceptsGzip(%q) = %v, want %v", tc.header, got, tc.want)
		}
	}
}

func TestGzipBytes(t *testing.T) {
	if got := gzipBytes(bytes.Repeat([]byte("a"), 255)); got != nil {
		t.Fatalf("expected nil for input shorter than 256 bytes, got %d bytes", len(got))
	}

	raw := bytes.Repeat([]byte("shelfbox-compressible-payload-"), 20)
	gz := gzipBytes(raw)
	if len(gz) == 0 {
		t.Fatalf("expected compressed output for compressible input")
	}
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	defer zr.Close()
	decoded, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("io.ReadAll: %v", err)
	}
	if !bytes.Equal(decoded, raw) {
		t.Fatalf("decompressed payload mismatch")
	}

	// Deterministic pseudo-random incompressible input >= 256 bytes.
	incomp := make([]byte, 300)
	var x uint32 = 0x12345678
	for i := range incomp {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		incomp[i] = byte(x)
	}
	if got := gzipBytes(incomp); got != nil {
		t.Fatalf("expected nil for incompressible input, got %d bytes", len(got))
	}
}

func TestAssetContentTypeAndCompressible(t *testing.T) {
	ctCases := []struct {
		name string
		raw  []byte
		want string
	}{
		{"index.html", nil, "text/html; charset=utf-8"},
		{"page.HTM", nil, "text/html; charset=utf-8"},
		{"app.js", nil, "text/javascript; charset=utf-8"},
		{"mod.mjs", nil, "text/javascript; charset=utf-8"},
		{"style.css", nil, "text/css; charset=utf-8"},
		{"icon.svg", nil, "image/svg+xml"},
		{"manifest.webmanifest", nil, "application/manifest+json"},
		{"data.json", nil, "application/json; charset=utf-8"},
		{"pic.png", nil, "image/png"},
		{"blob.unknownext", testPNG, "image/png"},
	}
	for _, tc := range ctCases {
		if got := contentTypeForAsset(tc.name, tc.raw); got != tc.want {
			t.Errorf("contentTypeForAsset(%q) = %q, want %q", tc.name, got, tc.want)
		}
	}

	compCases := []struct {
		name string
		want bool
	}{
		{"index.html", true},
		{"app.JS", true},
		{"style.css", true},
		{"icon.svg", true},
		{"manifest.webmanifest", true},
		{"robots.txt", true},
		{"feed.xml", true},
		{"photo.png", false},
		{"font.woff2", false},
	}
	for _, tc := range compCases {
		if got := isCompressibleAsset(tc.name); got != tc.want {
			t.Errorf("isCompressibleAsset(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestRewriteJSImports(t *testing.T) {
	src := strings.Join([]string{
		`import { x } from "./views/home.js";`,
		`import("../shared.mjs");`,
		`import "./missing.js";`,
		`import { y } from "./empty.js";`,
		`import z from "bare-pkg";`,
	}, "\n")
	out := rewriteJSImports("js/app.js", src, map[string]string{
		"js/views/home.js": "abc123",
		"shared.mjs":       "def456",
		"js/empty.js":      "",
	})
	if !strings.Contains(out, `"./views/home.js?v=abc123"`) {
		t.Fatalf("expected hashed relative import, got:\n%s", out)
	}
	if !strings.Contains(out, `"../shared.mjs?v=def456"`) {
		t.Fatalf("expected hashed parent import, got:\n%s", out)
	}
	if !strings.Contains(out, `"./missing.js"`) {
		t.Fatalf("expected missing import untouched, got:\n%s", out)
	}
	if !strings.Contains(out, `"./empty.js"`) {
		t.Fatalf("expected empty-hash import untouched, got:\n%s", out)
	}
	if !strings.Contains(out, `"bare-pkg"`) {
		t.Fatalf("expected bare import untouched, got:\n%s", out)
	}
}

func TestHandleStaticEdgeBranches(t *testing.T) {
	store := newEdgeTestStore(t)
	webFS := fstest.MapFS{
		"index.html":           &fstest.MapFile{Data: []byte(`<!doctype html><script src="./app.js"></script>`)},
		"app.js":               &fstest.MapFile{Data: []byte(`console.log("ok");`)},
		"sw.js":                &fstest.MapFile{Data: []byte(`self.addEventListener("fetch", () => {});`)},
		"manifest.webmanifest": &fstest.MapFile{Data: []byte(`{"name":"ShelfBox"}`)},
	}
	srv := NewServer(config.Config{DataDir: t.TempDir()}, store, nil, nil, webFS)

	// /api/* missing route returns 404 JSON error.
	rec := httptest.NewRecorder()
	srv.handleStatic(rec, httptest.NewRequest(http.MethodGet, "/api/does-not-exist", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown /api/ path, got %d", rec.Code)
	}

	// Root serves cached index.html with no-cache.
	rec = httptest.NewRecorder()
	srv.handleStatic(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("unexpected / response: code=%d cc=%q", rec.Code, rec.Header().Get("Cache-Control"))
	}

	// Cached sw.js uses no-cache.
	rec = httptest.NewRecorder()
	srv.handleStatic(rec, httptest.NewRequest(http.MethodGet, "/sw.js", nil))
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("unexpected /sw.js response: code=%d cc=%q", rec.Code, rec.Header().Get("Cache-Control"))
	}

	// Cached hashed asset with matching ?v= is immutable.
	appHash := srv.assetHashes["app.js"]
	rec = httptest.NewRecorder()
	srv.handleStatic(rec, httptest.NewRequest(http.MethodGet, "/app.js?v="+appHash, nil))
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Fatalf("unexpected hashed /app.js response: code=%d cc=%q", rec.Code, rec.Header().Get("Cache-Control"))
	}

	// Missing static asset extension returns 404 instead of index.html fallback.
	rec = httptest.NewRecorder()
	srv.handleStatic(rec, httptest.NewRequest(http.MethodGet, "/missing.js", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing .js asset, got %d", rec.Code)
	}

	// Unknown SPA route falls back to index.html.
	rec = httptest.NewRecorder()
	srv.handleStatic(rec, httptest.NewRequest(http.MethodGet, "/library/series/42", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "<!doctype html>") {
		t.Fatalf("expected SPA fallback to index.html, got code=%d body=%q", rec.Code, rec.Body.String())
	}

	// Uncached fallback branches when staticAssets map is empty.
	uncached := NewServer(config.Config{DataDir: t.TempDir()}, store, nil, nil, webFS)
	uncached.staticAssets = map[string]staticAssetEntry{}

	for _, tc := range []struct {
		url    string
		wantCC string
	}{
		{"/index.html", "no-cache"},
		{"/sw.js", "no-cache"},
		{"/app.js?v=" + uncached.assetHashes["app.js"], "public, max-age=31536000, immutable"},
		{"/app.js", "public, max-age=300, stale-while-revalidate=600"},
	} {
		rec = httptest.NewRecorder()
		uncached.handleStatic(rec, httptest.NewRequest(http.MethodGet, tc.url, nil))
		if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != tc.wantCC {
			t.Errorf("uncached %s: got code=%d cc=%q, want 200 %q", tc.url, rec.Code, rec.Header().Get("Cache-Control"), tc.wantCC)
		}
	}

	// Missing index.html returns 404 "ui not found".
	emptyFS := NewServer(config.Config{DataDir: t.TempDir()}, store, nil, nil, fstest.MapFS{})
	rec = httptest.NewRecorder()
	emptyFS.handleStatic(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "ui not found") {
		t.Fatalf("expected 404 ui not found, got code=%d body=%q", rec.Code, rec.Body.String())
	}
}

func TestRevocationCacheAndIDTokenBranches(t *testing.T) {
	store := newEdgeTestStore(t)
	srv := NewServer(config.Config{DataDir: t.TempDir()}, store, nil, nil, nil)

	// No-op invalidate for empty UID.
	srv.invalidateRevocationCache("")

	// Nil store and empty UID return (0, nil).
	nilStoreSrv := &Server{}
	if got, err := nilStoreSrv.getSessionRevokedAfter(context.Background(), "u1"); err != nil || got != 0 {
		t.Fatalf("expected (0, nil) for nil store, got (%d, %v)", got, err)
	}
	if got, err := srv.getSessionRevokedAfter(context.Background(), ""); err != nil || got != 0 {
		t.Fatalf("expected (0, nil) for empty uid, got (%d, %v)", got, err)
	}

	// Nil user or empty UID is always treated as revoked.
	if !srv.isIDTokenRevoked(context.Background(), nil) {
		t.Fatalf("expected nil user to be revoked")
	}
	if !srv.isIDTokenRevoked(context.Background(), &auth.User{UID: ""}) {
		t.Fatalf("expected empty UID to be revoked")
	}

	// Zero revokedAfter means not revoked.
	if srv.isIDTokenRevoked(context.Background(), &auth.User{UID: "clean-user", IssuedAt: 0}) {
		t.Fatalf("expected unrevoked user to pass even with zero IssuedAt")
	}

	// Non-zero revokedAfter rejects IssuedAt <= 0.
	now := time.Now().UnixNano()
	if err := store.SetSetting(db.WithUserID(context.Background(), "revoked-user"), settingSessionRevokedAfter, strconv.FormatInt(now, 10)); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	srv.invalidateRevocationCache("revoked-user")
	if !srv.isIDTokenRevoked(context.Background(), &auth.User{UID: "revoked-user", IssuedAt: 0}) {
		t.Fatalf("expected zero IssuedAt to be rejected when revokedAfter > 0")
	}

	// Second lookup hits in-memory cache.
	if got, err := srv.getSessionRevokedAfter(context.Background(), "revoked-user"); err != nil || got != now {
		t.Fatalf("expected cached revokedAfter=%d, got (%d, %v)", now, got, err)
	}

	// Store error fails closed for ID token check.
	errSrv := NewServer(config.Config{DataDir: t.TempDir()}, &failingStore{Store: store, getSettingErr: errors.New("boom")}, nil, nil, nil)
	if !errSrv.isIDTokenRevoked(context.Background(), &auth.User{UID: "err-user", IssuedAt: time.Now().Unix()}) {
		t.Fatalf("expected store error to fail closed")
	}

	// Cache eviction path with >= 1024 entries (expired entries pruned first).
	srv.revocationCache = nil
	expired := time.Now().Add(-time.Minute)
	future := time.Now().Add(time.Minute)
	srv.revocationCache = make(map[string]revocationCacheEntry, 1024)
	for i := 0; i < 1024; i++ {
		exp := future
		if i%2 == 0 {
			exp = expired
		}
		srv.revocationCache["u-"+strconv.Itoa(i)] = revocationCacheEntry{expiresAt: exp}
	}
	if _, err := srv.getSessionRevokedAfter(context.Background(), "trigger-prune"); err != nil {
		t.Fatalf("getSessionRevokedAfter prune: %v", err)
	}
	if len(srv.revocationCache) >= 1024 {
		t.Fatalf("expected expired entries to be pruned, got len=%d", len(srv.revocationCache))
	}

	// Full reset path when all 1024 entries are still unexpired.
	srv.revocationCache = make(map[string]revocationCacheEntry, 1024)
	for i := 0; i < 1024; i++ {
		srv.revocationCache["a-"+strconv.Itoa(i)] = revocationCacheEntry{expiresAt: future}
	}
	if _, err := srv.getSessionRevokedAfter(context.Background(), "trigger-reset"); err != nil {
		t.Fatalf("getSessionRevokedAfter reset: %v", err)
	}
	if len(srv.revocationCache) != 1 {
		t.Fatalf("expected cache reset leaving only new entry, got len=%d", len(srv.revocationCache))
	}
}

func TestContentSecurityPolicyOrigins(t *testing.T) {
	httpSrv := &Server{Cfg: config.Config{PublicBaseURL: "http://shelfbox.local:8080"}}
	httpCSP := httpSrv.contentSecurityPolicy()
	if !strings.Contains(httpCSP, "wss://shelfbox.local:8080") || !strings.Contains(httpCSP, "ws://shelfbox.local:8080") {
		t.Fatalf("expected both wss:// and ws:// for http origin, got: %s", httpCSP)
	}

	httpsSrv := &Server{Cfg: config.Config{PublicBaseURL: "https://shelfbox.example.com"}}
	httpsCSP := httpsSrv.contentSecurityPolicy()
	if !strings.Contains(httpsCSP, "wss://shelfbox.example.com") || strings.Contains(httpsCSP, "ws://shelfbox.example.com") {
		t.Fatalf("expected wss:// without ws:// for https origin, got: %s", httpsCSP)
	}
}

func TestHandleEnrichItemBranches(t *testing.T) {
	store := newEdgeTestStore(t)
	tmp := t.TempDir()
	blobs := blob.NewLocalStore(tmp)

	item, err := store.CreateItem(context.Background(), db.ItemInput{Title: "Dune"})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}

	// Nil Enrich service -> 503.
	noEnrich := NewServer(config.Config{DataDir: tmp}, store, nil, nil, nil, blobs)
	rec := httptest.NewRecorder()
	noEnrich.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/items/"+item.ID+"/enrich", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when Enrich is nil, got %d", rec.Code)
	}

	// Invalid item id -> 400.
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/items/bad/enrich", nil)
	req.SetPathValue("id", "..")
	noEnrich.handleEnrichItem(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid id, got %d", rec.Code)
	}

	enrichSvc := enrich.NewService(store, filepath.Join(tmp, "covers"), "", "", blobs)
	defer enrichSvc.Stop()
	enrichSvc.CoverClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if strings.Contains(r.URL.Path, "fail") {
				return nil, errors.New("network down")
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"image/png"}},
				Body:       io.NopCloser(bytes.NewReader(testPNG)),
				Request:    r,
			}, nil
		}),
	}
	srv := NewServer(config.Config{DataDir: tmp}, store, nil, enrichSvc, nil, blobs)

	// Invalid JSON -> 400.
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/items/"+item.ID+"/enrich", strings.NewReader("{bad")))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid JSON, got %d", rec.Code)
	}

	// Invalid cover_source_url scheme -> 400.
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/items/"+item.ID+"/enrich", strings.NewReader(`{"cover_source_url":"ftp://example.com/a.png"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid cover_source_url, got %d", rec.Code)
	}

	// Download failure -> 400.
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/items/"+item.ID+"/enrich", strings.NewReader(`{"cover_source_url":"https://covers.example.com/fail.png"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for cover download failure, got %d: %s", rec.Code, rec.Body.String())
	}

	// Download success -> 200.
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/items/"+item.ID+"/enrich", strings.NewReader(`{"cover_source_url":"https://covers.example.com/ok.png"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for cover download success, got %d: %s", rec.Code, rec.Body.String())
	}

	// SetItemCover failure -> 500.
	setFailSrv := NewServer(config.Config{DataDir: tmp}, &failingStore{Store: store, setItemCoverErr: errors.New("write failed")}, nil, enrichSvc, nil, blobs)
	rec = httptest.NewRecorder()
	setFailSrv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/items/"+item.ID+"/enrich", strings.NewReader(`{"cover_source_url":"https://covers.example.com/ok.png"}`)))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 when SetItemCover fails, got %d", rec.Code)
	}

	// GetItem failure after SetItemCover -> 500.
	getFailSrv := NewServer(config.Config{DataDir: tmp}, &failingStore{Store: store, getItemErr: errors.New("read failed")}, nil, enrichSvc, nil, blobs)
	rec = httptest.NewRecorder()
	getFailSrv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/items/"+item.ID+"/enrich", strings.NewReader(`{"cover_source_url":"https://covers.example.com/ok.png"}`)))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 when GetItem fails, got %d", rec.Code)
	}

	// Empty body for nonexistent item -> EnrichItem returns not found (404).
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/items/nonexistent-item-id/enrich", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown item enrich, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestListAndDeleteHandlerStoreErrors(t *testing.T) {
	base := newEdgeTestStore(t)
	bad := &failingStore{
		Store:            base,
		setSettingErr:    errors.New("setting err"),
		listSeriesErr:    errors.New("series err"),
		listLocationsErr: errors.New("locations err"),
		listLabelsErr:    errors.New("labels err"),
	}
	srv := NewServer(config.Config{DataDir: t.TempDir()}, bad, nil, nil, nil)

	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodDelete, "/api/settings/api-key"},
		{http.MethodGet, "/api/series"},
		{http.MethodGet, "/api/locations"},
		{http.MethodGet, "/api/labels"},
	} {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != http.StatusInternalServerError {
			t.Errorf("%s %s: expected 500 on store error, got %d: %s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}
}

func TestNewServerWithErrorBranches(t *testing.T) {
	store := newEdgeTestStore(t)
	tmp := t.TempDir()
	blobs := blob.NewLocalStore(tmp)
	enrichSvc := enrich.NewService(store, filepath.Join(tmp, "covers"), "", "", blobs)
	defer enrichSvc.Stop()

	// Fallback to enricher.Blobs when no explicit blob store is passed.
	srv, err := NewServerWithError(config.Config{
		AuthMode:            "firebase",
		FirebaseProjectID:   "demo-proj",
		PublicBaseURL:       "https://shelfbox.example.com",
		SessionSecret:       "0123456789abcdef0123456789abcdef",
		KeyEncryptionSecret: "fedcba9876543210fedcba9876543210",
		AIBackend:           "vertex",
		VertexProjectID:     "demo-proj",
		VertexLocation:      "global",
	}, store, nil, enrichSvc, nil)
	if err != nil {
		t.Fatalf("NewServerWithError: %v", err)
	}
	if srv.Blobs != blobs {
		t.Fatalf("expected server to reuse enricher.Blobs")
	}
	if srv.Auth == nil || !srv.Auth.ForceSecureCookie {
		t.Fatalf("expected ForceSecureCookie for https PublicBaseURL")
	}
}

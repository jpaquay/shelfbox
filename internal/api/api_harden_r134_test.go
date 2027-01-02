package api

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/auth"
	"github.com/jpaquay/shelfbox/internal/blob"
	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/db"
)

type r134StreamBlobStore struct {
	mu       sync.Mutex
	data     map[string][]byte
	statCT   map[string]string
	statETag map[string]string
	openCT   map[string]string
	statErr  error
	openErr  error
}

func (s *r134StreamBlobStore) Put(_ context.Context, kind, name string, data []byte, ct string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data == nil {
		s.data = make(map[string][]byte)
		s.statCT = make(map[string]string)
		s.statETag = make(map[string]string)
		s.openCT = make(map[string]string)
	}
	k := kind + "/" + name
	s.data[k] = append([]byte(nil), data...)
	s.statCT[k] = ct
	s.openCT[k] = ct
	return nil
}

func (s *r134StreamBlobStore) Get(_ context.Context, kind, name string) ([]byte, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := kind + "/" + name
	b, ok := s.data[k]
	if !ok {
		return nil, "", errors.New("not found")
	}
	return append([]byte(nil), b...), s.statCT[k], nil
}

func (s *r134StreamBlobStore) Delete(_ context.Context, kind, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.data, kind+"/"+name)
	return nil
}

func (s *r134StreamBlobStore) Exists(_ context.Context, kind, name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.data[kind+"/"+name]
	return ok
}

func (s *r134StreamBlobStore) Close() error { return nil }

func (s *r134StreamBlobStore) Stat(_ context.Context, kind, name string) (blob.BlobMeta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.statErr != nil {
		return blob.BlobMeta{}, s.statErr
	}
	k := kind + "/" + name
	b, ok := s.data[k]
	if !ok {
		return blob.BlobMeta{}, errors.New("not found")
	}
	return blob.BlobMeta{
		Size:        int64(len(b)),
		ContentType: s.statCT[k],
		ETag:        s.statETag[k],
	}, nil
}

func (s *r134StreamBlobStore) OpenReader(_ context.Context, kind, name string) (io.ReadCloser, blob.BlobMeta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.openErr != nil {
		return nil, blob.BlobMeta{}, s.openErr
	}
	k := kind + "/" + name
	b, ok := s.data[k]
	if !ok {
		return nil, blob.BlobMeta{}, errors.New("not found")
	}
	return io.NopCloser(bytes.NewReader(b)), blob.BlobMeta{
		Size:        int64(len(b)),
		ContentType: s.openCT[k],
		ETag:        s.statETag[k],
	}, nil
}

func TestAPIHardenR134_CoverSanitizeResizeAndStreamFallbackRace(t *testing.T) {
	t.Parallel()

	// isCleanCoverHost edge cases.
	for _, bad := range [][2]string{
		{"example.com\\evil", ""},
		{"exa%6dple.com", ""},
		{"example.com:", ""},
		{"example.com\n", ""},
		{"exa mple.com", ""},
		{"example.com:0", "0"},
		{"example.com:65536", "65536"},
		{"example.com:080", "080"},
	} {
		if isCleanCoverHost(bad[0], bad[1]) {
			t.Errorf("isCleanCoverHost(%q, %q) = true, want false", bad[0], bad[1])
		}
	}
	for _, ok := range [][2]string{
		{"[::1]:8080", "8080"},
		{"example.com:1", "1"},
		{"example.com:65535", "65535"},
	} {
		if !isCleanCoverHost(ok[0], ok[1]) {
			t.Errorf("isCleanCoverHost(%q, %q) = false, want true", ok[0], ok[1])
		}
	}

	// sanitizeAndResizeCover & resizeImageFit edges.
	if _, _, _, err := sanitizeAndResizeCover([]byte("not-an-image"), "image/png"); err == nil {
		t.Fatal("expected invalid image bytes to fail")
	}
	encodePNG := func(w, h int) []byte {
		t.Helper()
		img := image.NewRGBA(image.Rect(0, 0, w, h))
		img.Set(0, 0, color.RGBA{R: 120, G: 60, B: 30, A: 255})
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err != nil {
			t.Fatalf("png.Encode: %v", err)
		}
		return buf.Bytes()
	}
	smallPNG := encodePNG(10, 10)
	if _, _, _, err := sanitizeAndResizeCover(smallPNG, "image/webp"); err == nil {
		t.Fatal("expected unsupported mime type to fail")
	}
	for _, mime := range []string{"image/jpeg", "image/png", "image/gif"} {
		out, ext, ct, err := sanitizeAndResizeCover(smallPNG, mime)
		if err != nil || len(out) == 0 || ext == "" || ct != mime {
			t.Fatalf("sanitizeAndResizeCover(%s) = (len=%d, %q, %q, %v)", mime, len(out), ext, ct, err)
		}
	}
	wideImg := resizeImageFit(image.NewRGBA(image.Rect(0, 0, 2000, 1)), maxCoverWidth, maxCoverHeight)
	if wideImg.Bounds().Dx() != maxCoverWidth || wideImg.Bounds().Dy() != 1 {
		t.Fatalf("wide resize = %v, want %dx1", wideImg.Bounds(), maxCoverWidth)
	}
	tallImg := resizeImageFit(image.NewRGBA(image.Rect(0, 0, 1, 2000)), maxCoverWidth, maxCoverHeight)
	if tallImg.Bounds().Dx() != 1 || tallImg.Bounds().Dy() != maxCoverHeight {
		t.Fatalf("tall resize = %v, want 1x%d", tallImg.Bounds(), maxCoverHeight)
	}
	oversized := encodePNG(maxCoverDim+1, 2)
	if _, _, _, err := sanitizeAndResizeCover(oversized, "image/png"); err == nil {
		t.Fatal("expected oversized width to fail")
	}

	// handleGetItemCover: StreamStore fallback ContentType + empty ETag + non-StreamStore SHA-256 ETag.
	store := openTestAPIStore(t)
	ctx := context.Background()
	item, err := store.CreateItem(ctx, db.ItemInput{Title: "Cover R134"})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}
	if err := store.SetItemCover(ctx, item.ID, "r134_cover.png", "https://example.com/c.png"); err != nil {
		t.Fatalf("SetItemCover: %v", err)
	}

	streamStore := &r134StreamBlobStore{}
	_ = streamStore.Put(ctx, blob.KindCovers, "r134_cover.png", smallPNG, "image/png")
	streamStore.openCT[blob.KindCovers+"/r134_cover.png"] = "" // force fallback to meta.ContentType
	streamStore.statETag[blob.KindCovers+"/r134_cover.png"] = ""

	srv := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil, streamStore)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/items/"+item.ID+"/cover", nil)
	req.SetPathValue("id", item.ID)
	srv.handleGetItemCover(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/png" || rec.Header().Get("ETag") != "" {
		t.Fatalf("stream cover status=%d ct=%q etag=%q", rec.Code, rec.Header().Get("Content-Type"), rec.Header().Get("ETag"))
	}

	// OpenReader failure -> 404.
	streamStore.openErr = errors.New("read failed")
	recErr := httptest.NewRecorder()
	srv.handleGetItemCover(recErr, req)
	if recErr.Code != http.StatusNotFound {
		t.Fatalf("openErr status=%d want 404", recErr.Code)
	}
	streamStore.openErr = nil

	// Non-StreamStore computes SHA-256 ETag and handles If-None-Match 304 concurrently.
	ns := newNonStreamBlobStore()
	_ = ns.Put(ctx, blob.KindCovers, "r134_cover.png", smallPNG, "image/png")
	sum := sha256.Sum256(smallPNG)
	wantETag := "\"" + hex.EncodeToString(sum[:]) + "\""
	srvNS := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil, ns)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			r := httptest.NewRecorder()
			q := httptest.NewRequest(http.MethodGet, "/api/items/"+item.ID+"/cover", nil)
			q.SetPathValue("id", item.ID)
			if id%2 == 0 {
				q.Header.Set("If-None-Match", wantETag)
			}
			srvNS.handleGetItemCover(r, q)
			if id%2 == 0 {
				if r.Code != http.StatusNotModified {
					t.Errorf("worker %d status=%d want 304", id, r.Code)
				}
			} else if r.Code != http.StatusOK || r.Header().Get("ETag") != wantETag {
				t.Errorf("worker %d status=%d etag=%q want %q", id, r.Code, r.Header().Get("ETag"), wantETag)
			}
		}(i)
	}
	wg.Wait()
}

func TestAPIHardenR134_ImportCSVParseBoundsAndDefaults(t *testing.T) {
	t.Parallel()

	// looksLikeISBNToken edges.
	if looksLikeISBNToken("") || looksLikeISBNToken("123456") || looksLikeISBNToken("1234567A") {
		t.Fatal("expected invalid ISBN tokens to return false")
	}
	if !looksLikeISBNToken("014044913X") || !looksLikeISBNToken("1234567") {
		t.Fatal("expected valid ISBN-like tokens to return true")
	}

	// isCSVHeaderRow edges.
	if isCSVHeaderRow([]string{"", "   "}) {
		t.Fatal("blank row must not be treated as header")
	}
	if isCSVHeaderRow([]string{"9780140449136", "title"}) {
		t.Fatal("row containing ISBN token must not be treated as header")
	}
	if !isCSVHeaderRow([]string{"Title", "ISBN13"}) {
		t.Fatal("valid header row must return true")
	}

	// applyImportDefaults and assignSingleISBN edges.
	var in db.ItemInput
	applyImportDefaults(&in, bulkImportDefaults{
		LocationID:    "loc-1",
		ReadingStatus: "owned",
		ItemType:      "book",
	})
	if in.LocationID != "loc-1" || in.ReadingStatus != "owned" || in.ItemType != "book" {
		t.Fatalf("defaults not applied: %+v", in)
	}
	assignSingleISBN(&in, "   ")
	assignSingleISBN(&in, "9780140449136")
	assignSingleISBN(&in, "9780140449137") // ISBN13 occupied -> fallback to ISBN10
	if in.ISBN13 != "9780140449136" || in.ISBN10 != "9780140449137" {
		t.Fatalf("assignSingleISBN unexpected: isbn13=%q isbn10=%q", in.ISBN13, in.ISBN10)
	}

	// parseImportCSV: UTF-8 BOM + unrecoverable quote error stops cleanly.
	quoted := parseImportCSV("\xef\xbb\xbfTitle,ISBN13\n\"unterminated quote,9780140449136\nNext,9780140449137\n", bulkImportDefaults{})
	if len(quoted.invalid) != 1 || quoted.invalid[0].Reason != "malformed CSV row" {
		t.Fatalf("quoted CSV invalid=%+v", quoted.invalid)
	}

	// parseImportCSV: too many columns on first row stops immediately.
	tooWide := strings.Repeat("c,", maxCSVColumns+1) + "end\n"
	wideBatch := parseImportCSV(tooWide, bulkImportDefaults{})
	if len(wideBatch.invalid) != 1 || wideBatch.invalid[0].Reason != "too many CSV columns" {
		t.Fatalf("wideBatch invalid=%+v", wideBatch.invalid)
	}

	// parseImportCSV: row exceeding validateItemInputBounds is flagged invalid.
	longTitle := strings.Repeat("T", maxItemTitleLen+1)
	boundsBatch := parseImportCSV("title,isbn13\n"+longTitle+",9780140449136\n", bulkImportDefaults{})
	if len(boundsBatch.invalid) != 1 || boundsBatch.invalid[0].ISBN != "9780140449136" {
		t.Fatalf("boundsBatch invalid=%+v", boundsBatch.invalid)
	}

	// parseImportCSV: excessive blank (comma-only/whitespace) lines terminate safely.
	blankBatch := parseImportCSV("title\n"+strings.Repeat(",\n", maxCSVEmptyLines+5)+"After\n", bulkImportDefaults{})
	if len(blankBatch.rows) != 0 {
		t.Fatalf("expected excessive blank lines to terminate parse, got %d rows", len(blankBatch.rows))
	}

	// parseImportEntries: exceeding db.MaxBulkImportRows short-circuits.
	entries := make([]bulkImportEntry, db.MaxBulkImportRows+1)
	overBatch := parseImportEntries(entries, bulkImportDefaults{})
	if overBatch.totalCount != db.MaxBulkImportRows+1 || len(overBatch.rows) != 0 {
		t.Fatalf("overBatch = (total=%d rows=%d)", overBatch.totalCount, len(overBatch.rows))
	}
}

func TestAPIHardenR134_QuotaKeyInvalidationAndRateLimitSaturationRace(t *testing.T) {
	t.Parallel()

	// isUserKeyAuthError matrix.
	if isUserKeyAuthError(nil) || isUserKeyAuthError(errors.New("transient network timeout")) {
		t.Fatal("non-auth errors must return false")
	}
	for _, msg := range []string{"API_KEY_INVALID", "API key not valid", "PERMISSION_DENIED", "status 401", "status 403"} {
		if !isUserKeyAuthError(errors.New(msg)) {
			t.Errorf("expected %q to be classified as auth error", msg)
		}
	}

	store := openTestAPIStore(t)
	srv := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil)
	ctx := context.Background()
	authErr := errors.New("upstream returned status 401 API_KEY_INVALID")

	// Empty key in settings: markUserKeyInvalidIfPresent must NOT set invalid status.
	_ = store.SetSetting(ctx, settingGeminiKey, "")
	_ = store.SetSetting(ctx, settingGeminiKeyStatus, "valid")
	if srv.markUserKeyInvalidIfPresent(ctx, "server", authErr) {
		t.Fatal("non-settings source must not be handled")
	}
	if !srv.markUserKeyInvalidIfPresent(ctx, "settings", authErr) {
		t.Fatal("expected settings auth error to be handled")
	}
	if st, _ := store.GetSetting(ctx, settingGeminiKeyStatus); st != "valid" {
		t.Fatalf("status=%q want valid when key absent", st)
	}

	// Rotated key sharing same prefix/suffix fingerprint must NOT be poisoned by stale usedKey.
	oldKey := "AI" + "za" + "OldMiddleR134_" + strings.Repeat("a", 12) + "9xQ2"
	newKey := "AI" + "za" + "NewMiddleR134_" + strings.Repeat("b", 12) + "9xQ2"
	_ = store.SetSetting(ctx, settingGeminiKey, newKey)
	_ = store.SetSetting(ctx, settingGeminiKeyStatus, "valid")

	if !srv.markUserKeyInvalidIfMatching(ctx, "settings", "", authErr) {
		t.Fatal("empty usedKey should short-circuit as handled")
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			srv.markUserKeyInvalidIfMatching(ctx, "settings", oldKey, authErr)
		}()
	}
	wg.Wait()
	if st, _ := store.GetSetting(ctx, settingGeminiKeyStatus); st != "valid" {
		t.Fatalf("rotated key poisoned: status=%q want valid", st)
	}

	// Matching key is marked invalid.
	srv.markUserKeyInvalidIfMatching(ctx, "settings", newKey, authErr)
	if st, _ := store.GetSetting(ctx, settingGeminiKeyStatus); st != "invalid" {
		t.Fatalf("matching key status=%q want invalid", st)
	}

	// normalizeClientIP edges.
	if got := normalizeClientIP(nil); got != "" {
		t.Fatalf("normalizeClientIP(nil) = %q", got)
	}
	if got := normalizeClientIP(net.ParseIP("::ffff:203.0.113.10")); got != "203.0.113.10" {
		t.Fatalf("IPv4-mapped IPv6 = %q", got)
	}
	if got := normalizeClientIP(net.ParseIP("2001:db8:1:2:3:4:5:6")); got != "2001:db8:1:2::/64" {
		t.Fatalf("IPv6 /64 mask = %q", got)
	}

	// Rate limiter saturation fails closed for unseen keys without evicting active windows.
	lim := newUserRateLimiter(2, time.Minute)
	future := time.Now().Add(time.Minute)
	for i := 0; i < maxRateLimiterEntries; i++ {
		lim.users[fmt.Sprintf("k-%d", i)] = rateWindow{count: 1, reset: future}
	}
	if lim.Allow("brand-new-unseen-key") {
		t.Fatal("saturated limiter must fail closed for unseen key")
	}
	if len(lim.users) != maxRateLimiterEntries {
		t.Fatalf("active entries evicted: len=%d want %d", len(lim.users), maxRateLimiterEntries)
	}
	if !lim.Allow("k-0") {
		t.Fatal("existing active key under limit should still be allowed")
	}
}

func TestAPIHardenR134_StaticRewriteGzipCSRFAndStoreError(t *testing.T) {
	t.Parallel()

	hashes := map[string]string{
		"favicon.svg": "abc12345",
		"app.js":      "def67890",
		"/app.js":     "def67890",
		"empty.js":    "",
	}
	manifest := `{"src":"./favicon.svg","other":"./missing.svg","empty":"./empty.js"}`
	rewrittenManifest := rewriteManifestAssetURLs(manifest, hashes)
	if !strings.Contains(rewrittenManifest, `"./favicon.svg?v=abc12345"`) ||
		!strings.Contains(rewrittenManifest, `"./missing.svg"`) ||
		strings.Contains(rewrittenManifest, `"./empty.js?v="`) {
		t.Fatalf("rewriteManifestAssetURLs = %s", rewrittenManifest)
	}

	html := `<script src="./app.js"></script><img src="./missing.svg">`
	rewrittenHTML := rewriteAssetURLs(html, hashes)
	if !strings.Contains(rewrittenHTML, `src="./app.js?v=def67890"`) || !strings.Contains(rewrittenHTML, `src="./missing.svg"`) {
		t.Fatalf("rewriteAssetURLs = %s", rewrittenHTML)
	}

	js := `import { x } from "./app.js"; import { y } from "./missing.js";`
	rewrittenJS := rewriteJSImports("/index.js", js, hashes)
	if !strings.Contains(rewrittenJS, `"./app.js?v=def67890"`) || !strings.Contains(rewrittenJS, `"./missing.js"`) {
		t.Fatalf("rewriteJSImports = %s", rewrittenJS)
	}

	// gzipBytes edges: too small, incompressible, compressible.
	if gzipBytes([]byte("tiny")) != nil {
		t.Fatal("expected <256 bytes to return nil")
	}
	rng := rand.New(rand.NewSource(134))
	incomp := make([]byte, 1024)
	_, _ = rng.Read(incomp)
	if gzipBytes(incomp) != nil {
		t.Fatal("expected incompressible data to return nil")
	}
	compSrc := bytes.Repeat([]byte("shelfbox-compressible-r134-"), 30)
	gzData := gzipBytes(compSrc)
	if gzData == nil || len(gzData) >= len(compSrc) {
		t.Fatalf("expected smaller gzip payload, got len=%d for src=%d", len(gzData), len(compSrc))
	}
	zr, err := gzip.NewReader(bytes.NewReader(gzData))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	roundTrip, err := io.ReadAll(zr)
	_ = zr.Close()
	if err != nil || !bytes.Equal(roundTrip, compSrc) {
		t.Fatalf("gzip roundtrip mismatch err=%v", err)
	}

	// csrfOriginGuard in Firebase mode.
	srv := NewServer(config.Config{
		AuthMode:      "firebase",
		PublicBaseURL: "https://shelfbox.example.com",
	}, openTestAPIStore(t), nil, nil, nil)
	guarded := srv.csrfOriginGuard(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	// Untrusted POST /api/items without bearer -> 403.
	r1 := httptest.NewRecorder()
	q1 := httptest.NewRequest(http.MethodPost, "/api/items", nil)
	q1.Header.Set("Origin", "https://evil.example.org")
	guarded.ServeHTTP(r1, q1)
	if r1.Code != http.StatusForbidden || !strings.Contains(r1.Body.String(), "CSRF_ORIGIN_REJECTED") {
		t.Fatalf("untrusted API POST = (%d, %s)", r1.Code, r1.Body.String())
	}

	// Bearer-authenticated POST /api/items bypasses Origin check.
	r2 := httptest.NewRecorder()
	q2 := httptest.NewRequest(http.MethodPost, "/api/items", nil)
	q2.Header.Set("Origin", "https://evil.example.org")
	q2 = q2.WithContext(auth.WithAuthFromBearer(q2.Context(), true))
	guarded.ServeHTTP(r2, q2)
	if r2.Code != http.StatusNoContent {
		t.Fatalf("bearer API POST status=%d want 204", r2.Code)
	}

	// Untrusted GET /ws/live -> 403.
	r3 := httptest.NewRecorder()
	q3 := httptest.NewRequest(http.MethodGet, "/ws/live", nil)
	q3.Header.Set("Origin", "https://evil.example.org")
	guarded.ServeHTTP(r3, q3)
	if r3.Code != http.StatusForbidden {
		t.Fatalf("untrusted WS GET status=%d want 403", r3.Code)
	}

	// writeStoreError maps all sentinel errors and sanitizes unknown errors.
	dummySecret := "AI" + "za" + "SecretLeakGuardR134_" + strings.Repeat("x", 12)
	for _, tc := range []struct {
		err  error
		want int
	}{
		{db.ErrUnauthorized, http.StatusUnauthorized},
		{db.ErrNotFound, http.StatusNotFound},
		{db.ErrConflict, http.StatusConflict},
		{db.ErrInvalid, http.StatusBadRequest},
		{db.ErrUnsupported, http.StatusNotImplemented},
		{errors.New("db failed with " + dummySecret), http.StatusInternalServerError},
	} {
		rec := httptest.NewRecorder()
		writeStoreError(rec, tc.err)
		if rec.Code != tc.want {
			t.Errorf("writeStoreError(%v) status=%d want %d", tc.err, rec.Code, tc.want)
		}
		if strings.Contains(rec.Body.String(), dummySecret) {
			t.Errorf("writeStoreError leaked secret in body: %s", rec.Body.String())
		}
	}
}

func TestAPIHardenR134_AuthConfigSessionTrailingAndBackupDirError(t *testing.T) {
	t.Parallel()

	// handleAuthConfig with empty AuthMode and Firebase inferred auth domain.
	store := openTestAPIStore(t)
	srvEmpty := NewServer(config.Config{AuthMode: "  "}, store, nil, nil, nil)
	recEmpty := httptest.NewRecorder()
	srvEmpty.handleAuthConfig(recEmpty, httptest.NewRequest(http.MethodGet, "/api/auth/config", nil))
	if recEmpty.Code != http.StatusOK {
		t.Fatalf("empty auth config status=%d", recEmpty.Code)
	}

	srvFB := NewServer(config.Config{
		AuthMode:          "firebase",
		FirebaseProjectID: "demo-shelfbox-r134",
	}, store, nil, nil, nil)
	recFB := httptest.NewRecorder()
	srvFB.handleAuthConfig(recFB, httptest.NewRequest(http.MethodGet, "/api/auth/config", nil))
	if recFB.Code != http.StatusOK || !strings.Contains(recFB.Body.String(), "demo-shelfbox-r134.firebaseapp.com") {
		t.Fatalf("firebase auth config = (%d, %s)", recFB.Code, recFB.Body.String())
	}

	// handleAuthSession rejects trailing JSON garbage.
	recTrail := httptest.NewRecorder()
	reqTrail := httptest.NewRequest(http.MethodPost, "/api/auth/session", strings.NewReader(`{"id_token":"dummy"}{"extra":1}`))
	srvFB.handleAuthSession(recTrail, reqTrail)
	if recTrail.Code != http.StatusBadRequest || !strings.Contains(recTrail.Body.String(), "trailing JSON") {
		t.Fatalf("trailing JSON session = (%d, %s)", recTrail.Code, recTrail.Body.String())
	}

	// handleBackupDB fails safely when DataDir points to a regular file.
	tmpFile := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(tmpFile, []byte("blocker"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	srvBadDir := NewServer(config.Config{AuthMode: "none", DataDir: tmpFile}, store, nil, nil, nil)
	recBad := httptest.NewRecorder()
	srvBadDir.handleBackupDB(recBad, httptest.NewRequest(http.MethodGet, "/api/backup", nil))
	if recBad.Code != http.StatusInternalServerError || strings.Contains(recBad.Body.String(), tmpFile) {
		t.Fatalf("backup bad DataDir = (%d, %s)", recBad.Code, recBad.Body.String())
	}
}

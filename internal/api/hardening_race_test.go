package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/jpaquay/shelfbox/internal/blob"
	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/db"
)

func TestMultiHeaderOriginAndXFFHardeningRace(t *testing.T) {
	srv := &Server{
		Cfg: config.Config{
			AuthMode:       "firebase",
			PublicBaseURL:  "https://books.example.com",
			AllowedOrigins: []string{"books.example.com"},
		},
	}

	// Duplicate Origin headers must be rejected.
	rOrig := httptest.NewRequest(http.MethodPost, "https://books.example.com/api/items", nil)
	rOrig.Host = "books.example.com"
	rOrig.Header.Add("Origin", "https://books.example.com")
	rOrig.Header.Add("Origin", "https://evil.example.com")
	if srv.isTrustedOrigin(rOrig) {
		t.Fatal("expected duplicate Origin headers to be rejected")
	}

	// Duplicate Sec-Fetch-Site headers must be rejected.
	rSFS := httptest.NewRequest(http.MethodPost, "https://books.example.com/api/items", nil)
	rSFS.Host = "books.example.com"
	rSFS.Header.Add("Sec-Fetch-Site", "same-origin")
	rSFS.Header.Add("Sec-Fetch-Site", "cross-site")
	if srv.isTrustedOrigin(rSFS) {
		t.Fatal("expected duplicate Sec-Fetch-Site headers to be rejected")
	}

	// Multiple X-Forwarded-For header lines must be joined in order and walked right-to-left.
	rXFF := httptest.NewRequest(http.MethodGet, "https://books.example.com/api/items", nil)
	rXFF.RemoteAddr = "10.0.0.1:443"
	rXFF.Header.Add("X-Forwarded-For", "203.0.113.99") // spoofed first header line
	rXFF.Header.Add("X-Forwarded-For", "198.51.100.7") // appended by trusted proxy
	if got := clientIPFromRequest(rXFF); got != "198.51.100.7" {
		t.Fatalf("expected rightmost public XFF IP 198.51.100.7, got %q", got)
	}

	// Concurrent origin/XFF evaluation under -race.
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = srv.isTrustedOrigin(rOrig)
			_ = srv.isTrustedOrigin(rSFS)
			_ = clientIPFromRequest(rXFF)
		}()
	}
	wg.Wait()
}

func TestBulkImportMalformedContentTypeAndStaticBackslash(t *testing.T) {
	ctx := db.WithUserID(context.Background(), db.DefaultUserID)
	dir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dir, "harden_api.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	webFS := fstest.MapFS{
		"index.html": {Data: []byte("<html>ok</html>")},
		"app.js":     {Data: []byte("console.log('ok');")},
	}
	srv := NewServer(config.Config{DataDir: dir}, store, nil, nil, webFS, blob.NewLocalStore(dir))

	// Malformed Content-Type rejected cleanly with 400.
	req := httptest.NewRequest(http.MethodPost, "/api/items/import", strings.NewReader(`{"isbns":["9780306406157"]}`))
	req.Header.Set("Content-Type", ";;;not-a-media-type")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for malformed Content-Type, got %d body=%s", rec.Code, rec.Body.String())
	}

	// Backslash-prefixed /api path must not fall back to index.html.
	bsReq := httptest.NewRequest(http.MethodGet, `/\api\secret`, nil)
	bsRec := httptest.NewRecorder()
	srv.handleStatic(bsRec, bsReq)
	if bsRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for backslash /api path, got %d", bsRec.Code)
	}

	// Concurrent static & batch cancel checks.
	sess, err := store.CreateScanSession(ctx, "scan.jpg", "image/jpeg", 100, 100, "", "model")
	if err != nil {
		t.Fatalf("CreateScanSession: %v", err)
	}
	for i := 0; i < 3; i++ {
		if _, err := store.AddScanCandidate(ctx, sess.ID, db.ScanCandidateInput{
			Title: "Book",
		}); err != nil {
			t.Fatalf("AddScanCandidate: %v", err)
		}
	}

	cCtx, cancel := context.WithCancel(ctx)
	cancel()
	skipReq := httptest.NewRequest(http.MethodPost, "/api/scans/"+sess.ID+"/skip-batch", strings.NewReader(`{}`)).WithContext(cCtx)
	skipReq.SetPathValue("id", sess.ID)
	skipRec := httptest.NewRecorder()
	srv.handleSkipBatch(skipRec, skipReq)
	if skipRec.Code != http.StatusServiceUnavailable && skipRec.Code != http.StatusInternalServerError {
		// Store may return canceled error before loop, or handler returns 503 inside loop.
		t.Fatalf("expected canceled skip-batch error status, got %d body=%s", skipRec.Code, skipRec.Body.String())
	}

	confReq := httptest.NewRequest(http.MethodPost, "/api/scans/"+sess.ID+"/confirm-batch", strings.NewReader(`{}`)).WithContext(cCtx)
	confReq.SetPathValue("id", sess.ID)
	confRec := httptest.NewRecorder()
	srv.handleConfirmBatch(confRec, confReq)
	afterSess, err := store.GetScanSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetScanSession: %v", err)
	}
	for _, c := range afterSess.Candidates {
		if c.Status != "pending" {
			t.Fatalf("expected candidate %s to remain pending after canceled batch requests, got %s", c.ID, c.Status)
		}
	}

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := httptest.NewRequest(http.MethodGet, "/app.js", nil)
			r.Header.Set("Accept-Encoding", "gzip;q=0.0")
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, r)
		}()
	}
	wg.Wait()
}

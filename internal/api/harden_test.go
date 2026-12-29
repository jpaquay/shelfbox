package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"math"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/auth"
	"github.com/jpaquay/shelfbox/internal/blob"
	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/db"
	"github.com/jpaquay/shelfbox/internal/enrich"
	"github.com/jpaquay/shelfbox/internal/vision"
)

type failingBlobStore struct {
	putErr error
}

func (f failingBlobStore) Put(context.Context, string, string, []byte, string) error {
	return f.putErr
}
func (f failingBlobStore) Get(context.Context, string, string) ([]byte, string, error) {
	return nil, "", errors.New("missing")
}
func (f failingBlobStore) Delete(context.Context, string, string) error { return nil }
func (f failingBlobStore) Exists(context.Context, string, string) bool  { return false }
func (f failingBlobStore) Close() error                                 { return nil }

type failingAnalyzer struct {
	err error
}

func (f failingAnalyzer) AnalyzeBookshelf(context.Context, []byte, string, string, string, string) ([]vision.DetectedBook, error) {
	return nil, f.err
}
func (f failingAnalyzer) IdentifySingleItem(context.Context, []byte, string, string, string) (*vision.DetectedBook, error) {
	return nil, f.err
}

func makeTinyPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(0, 0, color.RGBA{R: 255, G: 0, B: 0, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func openTestAPIStore(t *testing.T) db.Store {
	t.Helper()
	store, err := db.Open(context.Background(), filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestAPIHardeningIDAndFieldBounds(t *testing.T) {
	store := openTestAPIStore(t)
	srv := NewServer(config.Config{AuthMode: "none", MaxUploadMB: 5}, store, nil, nil, nil)

	t.Run("isValidResourceID and isSafeBlobFilename", func(t *testing.T) {
		badIDs := []string{"", ".", "..", "a/b", "a\\b", "a\x00b", "a b", strings.Repeat("x", maxResourceIDLen+1)}
		for _, id := range badIDs {
			if isValidResourceID(id) {
				t.Fatalf("expected invalid resource id for %q", id)
			}
		}
		if !isValidResourceID("non-existent-uuid-99999") {
			t.Fatal("expected normal hyphenated ID to be valid")
		}
		if isSafeBlobFilename("..") || isSafeBlobFilename(".") || isSafeBlobFilename("a/b.png") || isSafeBlobFilename("") {
			t.Fatal("expected unsafe blob filenames to be rejected")
		}
	})

	t.Run("handlers reject invalid path IDs with 400", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/items/bad", nil)
		req.SetPathValue("id", "..")
		rec := httptest.NewRecorder()
		srv.handleGetItem(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("handleGetItem(..) = %d, want 400", rec.Code)
		}

		sreq := httptest.NewRequest(http.MethodPost, "/api/scans/s/candidates/c/skip", nil)
		sreq.SetPathValue("id", "valid-scan")
		sreq.SetPathValue("cid", "../escape")
		srec := httptest.NewRecorder()
		srv.handleSkipCandidate(srec, sreq)
		if srec.Code != http.StatusBadRequest {
			t.Fatalf("handleSkipCandidate = %d, want 400", srec.Code)
		}
	})

	t.Run("item create enforces field bounds and URL scheme", func(t *testing.T) {
		payloads := []string{
			`{"title":"` + strings.Repeat("a", maxItemTitleLen+1) + `"}`,
			`{"title":"ok","cover_source_url":"file:///etc/passwd"}`,
			`{"title":"ok","location_id":"../bad"}`,
			`{"title":"ok","label_ids":["valid","bad/id"]}`,
		}
		for _, p := range payloads {
			req := httptest.NewRequest(http.MethodPost, "/api/items", strings.NewReader(p))
			rec := httptest.NewRecorder()
			srv.handleCreateItem(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("payload %q got %d, want 400 (%s)", p[:min(len(p), 40)], rec.Code, rec.Body.String())
			}
		}
	})

	t.Run("list items rejects oversized query parameters", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/items?q="+strings.Repeat("x", maxQueryParamLen+1), nil)
		rec := httptest.NewRecorder()
		srv.handleListItems(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("oversized q got %d, want 400", rec.Code)
		}
	})

	t.Run("enrich item rejects malformed JSON and invalid scheme", func(t *testing.T) {
		item, err := store.CreateItem(context.Background(), db.ItemInput{Title: "Dune"})
		if err != nil {
			t.Fatalf("CreateItem: %v", err)
		}
		srv.Enrich = &enrich.Service{}

		req := httptest.NewRequest(http.MethodPost, "/api/items/"+item.ID+"/enrich", strings.NewReader(`{bad-json`))
		req.SetPathValue("id", item.ID)
		rec := httptest.NewRecorder()
		srv.handleEnrichItem(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("malformed enrich JSON got %d, want 400", rec.Code)
		}

		req2 := httptest.NewRequest(http.MethodPost, "/api/items/"+item.ID+"/enrich", strings.NewReader(`{"cover_source_url":"ftp://example.com/a.jpg"}`))
		req2.SetPathValue("id", item.ID)
		rec2 := httptest.NewRecorder()
		srv.handleEnrichItem(rec2, req2)
		if rec2.Code != http.StatusBadRequest {
			t.Fatalf("bad cover URL scheme got %d, want 400", rec2.Code)
		}
	})

	t.Run("series wishlist and update enforce bounds", func(t *testing.T) {
		item, err := store.CreateItem(context.Background(), db.ItemInput{Title: "Vol 1", SeriesName: "TestSeries", VolumeNumber: "1"})
		if err != nil {
			t.Fatalf("CreateItem: %v", err)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/series/"+item.SeriesID+"/wishlist-missing", strings.NewReader(`{"volume":100001}`))
		req.SetPathValue("id", item.SeriesID)
		rec := httptest.NewRecorder()
		srv.handleWishlistMissing(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("oversized volume got %d, want 400", rec.Code)
		}

		ureq := httptest.NewRequest(http.MethodPut, "/api/series/"+item.SeriesID, strings.NewReader(`{"expected_total":99999}`))
		ureq.SetPathValue("id", item.SeriesID)
		urec := httptest.NewRecorder()
		srv.handleUpdateSeries(urec, ureq)
		if urec.Code != http.StatusBadRequest {
			t.Fatalf("oversized expected_total got %d, want 400", urec.Code)
		}
	})
}

func TestAPIHardeningNoRawInternalErrorsLeaked(t *testing.T) {
	store := openTestAPIStore(t)
	item, err := store.CreateItem(context.Background(), db.ItemInput{Title: "Leak Check"})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}
	pngData := makeTinyPNG(t)
	secretSentinel := "secret-bucket-path-internal-9f8e7d"

	t.Run("cover upload blob put failure does not leak raw error", func(t *testing.T) {
		srv := NewServer(config.Config{AuthMode: "none", MaxUploadMB: 5}, store, nil, nil, nil, failingBlobStore{
			putErr: errors.New("gcs write failed: " + secretSentinel),
		})
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		fw, err := mw.CreateFormFile("cover", "c.png")
		if err != nil {
			t.Fatalf("CreateFormFile: %v", err)
		}
		_, _ = fw.Write(pngData)
		_ = mw.Close()

		req := httptest.NewRequest(http.MethodPost, "/api/items/"+item.ID+"/cover", &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.SetPathValue("id", item.ID)
		rec := httptest.NewRecorder()
		srv.handleUploadItemCover(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}
		if strings.Contains(rec.Body.String(), secretSentinel) {
			t.Fatalf("response leaked internal error: %s", rec.Body.String())
		}
	})

	t.Run("scan blob put and vision failures do not leak raw errors", func(t *testing.T) {
		makeScanReq := func() *http.Request {
			var buf bytes.Buffer
			mw := multipart.NewWriter(&buf)
			fw, err := mw.CreateFormFile("image", "shelf.png")
			if err != nil {
				t.Fatalf("CreateFormFile: %v", err)
			}
			_, _ = fw.Write(pngData)
			_ = mw.Close()
			req := httptest.NewRequest(http.MethodPost, "/api/scans", &buf)
			req.Header.Set("Content-Type", mw.FormDataContentType())
			return req
		}

		srvBlobFail := NewServer(
			config.Config{AuthMode: "none", MaxUploadMB: 5, AllowServerGeminiKey: true, GeminiAPIKey: "fake-key"},
			store,
			failingAnalyzer{err: errors.New("unused")},
			nil,
			nil,
			failingBlobStore{putErr: errors.New("disk error: " + secretSentinel)},
		)
		rec1 := httptest.NewRecorder()
		srvBlobFail.handleCreateScan(rec1, makeScanReq())
		if rec1.Code != http.StatusInternalServerError {
			t.Fatalf("scan blob fail status = %d, want 500 (%s)", rec1.Code, rec1.Body.String())
		}
		if strings.Contains(rec1.Body.String(), secretSentinel) {
			t.Fatalf("scan blob fail leaked raw error: %s", rec1.Body.String())
		}

		srvVisionFail := NewServer(
			config.Config{AuthMode: "none", MaxUploadMB: 5, AllowServerGeminiKey: true, GeminiAPIKey: "fake-key"},
			store,
			failingAnalyzer{err: errors.New("upstream 502: " + secretSentinel)},
			nil,
			nil,
			blob.NewLocalStore(t.TempDir()),
		)
		rec2 := httptest.NewRecorder()
		srvVisionFail.handleCreateScan(rec2, makeScanReq())
		if rec2.Code != http.StatusBadGateway {
			t.Fatalf("scan vision fail status = %d, want 502 (%s)", rec2.Code, rec2.Body.String())
		}
		if strings.Contains(rec2.Body.String(), secretSentinel) {
			t.Fatalf("scan vision fail leaked raw error: %s", rec2.Body.String())
		}
	})
}

func TestAPIHardeningScansBatchAndRecentCap(t *testing.T) {
	store := openTestAPIStore(t)
	srv := NewServer(config.Config{AuthMode: "none", MaxUploadMB: 5}, store, nil, nil, nil)
	sess, err := store.CreateScanSession(context.Background(), "", "image/png", 10, 10, "", "test-model")
	if err != nil {
		t.Fatalf("CreateScanSession: %v", err)
	}

	// Oversized candidate_ids batch rejected with 400
	ids := make([]string, maxBatchCandidateIDs+1)
	for i := range ids {
		ids[i] = "c" + strconv.Itoa(i)
	}
	raw, _ := json.Marshal(map[string]any{"candidate_ids": ids})
	req := httptest.NewRequest(http.MethodPost, "/api/scans/"+sess.ID+"/confirm-batch", bytes.NewReader(raw))
	req.SetPathValue("id", sess.ID)
	rec := httptest.NewRecorder()
	srv.handleConfirmBatch(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("oversized confirm-batch got %d, want 400", rec.Code)
	}

	// Invalid min_confidence rejected with 400
	req2 := httptest.NewRequest(http.MethodPost, "/api/scans/"+sess.ID+"/confirm-batch", strings.NewReader(`{"min_confidence":"bogus"}`))
	req2.SetPathValue("id", sess.ID)
	rec2 := httptest.NewRecorder()
	srv.handleConfirmBatch(rec2, req2)
	if rec2.Code != http.StatusBadRequest {
		t.Fatalf("invalid min_confidence got %d, want 400", rec2.Code)
	}

	// recentScans map stays strictly capped at maxRecentScans even when none are expired.
	for i := 0; i < maxRecentScans+100; i++ {
		srv.recordRecentScan("key-"+strconv.Itoa(i), "sess-"+strconv.Itoa(i))
	}
	srv.recentScanMu.Lock()
	gotLen := len(srv.recentScans)
	srv.recentScanMu.Unlock()
	if gotLen > maxRecentScans {
		t.Fatalf("recentScans grew to %d, want <= %d", gotLen, maxRecentScans)
	}
}

func TestAPIHardeningAuthSessionBounds(t *testing.T) {
	store := openTestAPIStore(t)
	srv := NewServer(config.Config{AuthMode: "firebase", FirebaseProjectID: "test-project", SessionSecret: "test-secret-01234567890123456789abcdef"}, store, nil, nil, nil)

	// Oversized token rejected with 400
	bigTok := `{"id_token":"` + strings.Repeat("a", maxFirebaseIDTokenLen+1) + `"}`
	req := httptest.NewRequest(http.MethodPost, "/api/auth/session", strings.NewReader(bigTok))
	rec := httptest.NewRecorder()
	srv.handleAuthSession(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("oversized id_token got %d, want 400", rec.Code)
	}

	// Malformed JWT returns generic 401 without leaking internal verifier details
	req2 := httptest.NewRequest(http.MethodPost, "/api/auth/session", strings.NewReader(`{"id_token":"  not-a-jwt  "}`))
	rec2 := httptest.NewRecorder()
	srv.handleAuthSession(rec2, req2)
	if rec2.Code != http.StatusUnauthorized {
		t.Fatalf("malformed token got %d, want 401", rec2.Code)
	}
	if strings.Contains(rec2.Body.String(), "malformed JWT") {
		t.Fatalf("leaked raw verifier error: %s", rec2.Body.String())
	}

	// Nil request body returns 400 without panicking
	req3 := httptest.NewRequest(http.MethodPost, "/api/auth/session", nil)
	req3.Body = nil
	rec3 := httptest.NewRecorder()
	srv.handleAuthSession(rec3, req3)
	if rec3.Code != http.StatusBadRequest {
		t.Fatalf("nil body got %d, want 400", rec3.Code)
	}
}

func TestAPIHardeningRateLimiterAndQuotaEdgeCases(t *testing.T) {
	t.Run("zero window defaults safely and nil map Allow works", func(t *testing.T) {
		lim := newUserRateLimiter(1, 0)
		if !lim.Allow("k1") {
			t.Fatal("first Allow should succeed")
		}
		if lim.Allow("k1") {
			t.Fatal("second Allow within defaulted window should fail")
		}

		zeroLim := &userRateLimiter{limit: 1, window: time.Minute}
		if !zeroLim.Allow("k2") || zeroLim.Allow("k2") {
			t.Fatal("zero-value userRateLimiter should initialize map and enforce limit")
		}
	})

	t.Run("clientIPFromRequest handles nil, huge XFF, and huge RemoteAddr", func(t *testing.T) {
		if got := clientIPFromRequest(nil); got != "" {
			t.Fatalf("nil req got %q, want empty", got)
		}
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		xff := strings.Repeat("10.0.0.1,", 200) + "203.0.113.7"
		req.Header.Set("X-Forwarded-For", xff)
		if got := clientIPFromRequest(req); got != "203.0.113.7" {
			t.Fatalf("XFF got %q, want 203.0.113.7", got)
		}
		req2 := httptest.NewRequest(http.MethodGet, "/", nil)
		req2.Header.Del("X-Forwarded-For")
		req2.RemoteAddr = strings.Repeat("z", 300)
		if got := clientIPFromRequest(req2); len(got) > maxFallbackIPLen {
			t.Fatalf("fallback RemoteAddr len=%d exceeds %d", len(got), maxFallbackIPLen)
		}
	})

	t.Run("quota lock map is bounded, overflow fails closed, unknown kind rejected, commit survives cancel", func(t *testing.T) {
		store := openTestAPIStore(t)
		srv := NewServer(config.Config{
			AuthMode:             "firebase",
			AllowServerGeminiKey: true,
			GeminiAPIKey:         "server-key",
			StarterScanLimit:     2,
			ServerDailyScanCap:   10,
		}, store, nil, nil, nil)

		// Striped lock array stays fixed-size (zero unbounded map growth per UID).
		seenLocks := make(map[*sync.Mutex]bool)
		var seenMu sync.Mutex
		var wg sync.WaitGroup
		for i := 0; i < len(srv.userQuotaStripes)*4; i++ {
			wg.Add(1)
			go func(n int) {
				defer wg.Done()
				mu := srv.userQuotaLock("user-" + strconv.Itoa(n))
				mu.Lock()
				mu.Unlock()
				seenMu.Lock()
				seenLocks[mu] = true
				seenMu.Unlock()
			}(i)
		}
		wg.Wait()
		if len(seenLocks) > len(srv.userQuotaStripes) {
			t.Fatalf("userQuotaLock distinct mutexes = %d, want <= %d", len(seenLocks), len(srv.userQuotaStripes))
		}

		// Overflowed integer setting returns math.MaxInt (fails closed rather than resetting to 0).
		ctx := db.WithUserID(context.Background(), "u-overflow")
		ctx = auth.WithUser(ctx, &auth.User{UID: "u-overflow", Email: "a@example.com", EmailVerified: true})
		if err := store.SetSetting(ctx, settingStarterScansUsed, "99999999999999999999999999999"); err != nil {
			t.Fatalf("SetSetting: %v", err)
		}
		if got := srv.getIntSetting(ctx, settingStarterScansUsed); got != math.MaxInt {
			t.Fatalf("overflowed getIntSetting = %d, want %d", got, math.MaxInt)
		}
		if _, _, _, _, block := srv.checkAndReserveAICall(ctx, nil, "scan"); block == nil || block.Code != "STARTER_QUOTA_EXCEEDED" {
			t.Fatalf("expected STARTER_QUOTA_EXCEEDED on overflowed counter, got %+v", block)
		}

		// Unknown quota kind and context-cancel commit use a fresh SQLite store (SQLite settings are single-tenant).
		store2 := openTestAPIStore(t)
		srv2 := NewServer(config.Config{
			AuthMode:             "firebase",
			AllowServerGeminiKey: true,
			GeminiAPIKey:         "server-key",
			StarterScanLimit:     2,
			ServerDailyScanCap:   10,
		}, store2, nil, nil, nil)
		ctx2 := db.WithUserID(context.Background(), "u-kind")
		ctx2 = auth.WithUser(ctx2, &auth.User{UID: "u-kind", Email: "b@example.com", EmailVerified: true})
		if _, _, _, _, block := srv2.checkAndReserveAICall(ctx2, nil, "unknown_kind"); block == nil || block.Code != "INVALID_QUOTA_KIND" {
			t.Fatalf("expected INVALID_QUOTA_KIND, got %+v", block)
		}

		// Commit persists usage even if request context is already cancelled.
		cancelCtx, cancel := context.WithCancel(ctx2)
		_, _, commit, _, block := srv2.checkAndReserveAICall(cancelCtx, nil, "scan")
		if block != nil {
			t.Fatalf("unexpected block: %+v", block)
		}
		cancel()
		commit()
		if got := srv2.getIntSetting(ctx2, settingStarterScansUsed); got != 1 {
			t.Fatalf("expected committed count 1 after context cancel, got %d", got)
		}
	})
}

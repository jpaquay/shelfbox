package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/jpeg"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/db"
	"github.com/jpaquay/shelfbox/internal/vision"
)

type blockingProgressVision struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blockingProgressVision) AnalyzeBookshelf(ctx context.Context, _ []byte, _, _, _, _ string) ([]vision.DetectedBook, error) {
	b.once.Do(func() { close(b.started) })
	select {
	case <-b.release:
		return []vision.DetectedBook{{Title: "Book A", Box2D: [4]int{10, 10, 200, 100}, Confidence: "high"}}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (b *blockingProgressVision) IdentifySingleItem(_ context.Context, _ []byte, _, _, _ string) (*vision.DetectedBook, error) {
	return nil, errors.New("not implemented")
}

func (b *blockingProgressVision) AnalyzeBookshelfDetailed(ctx context.Context, img []byte, mime, key, model, mode string) (*vision.ScanResult, error) {
	books, err := b.AnalyzeBookshelf(ctx, img, mime, key, model, mode)
	return &vision.ScanResult{Books: books}, err
}

func (b *blockingProgressVision) AnalyzeBookshelfWithProgress(ctx context.Context, img []byte, mime, key, model, mode string, onProgress vision.ProgressFunc) (*vision.ScanResult, error) {
	if onProgress != nil {
		onProgress(vision.ScanProgress{Stage: "reading", TotalTiles: 1, CompletedTiles: 0})
	}
	return b.AnalyzeBookshelfDetailed(ctx, img, mime, key, model, mode)
}

func makeMultipartScanRequest(t *testing.T, urlPath string, jpegBytes []byte) *http.Request {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("image", "shelf.jpg")
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err := fw.Write(jpegBytes); err != nil {
		t.Fatalf("fw.Write: %v", err)
	}
	_ = mw.Close()
	req := httptest.NewRequest(http.MethodPost, urlPath, &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return req
}

func makeTinyJPEG(t *testing.T, w, h int, seed byte) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	if w > 0 && h > 0 {
		img.Pix[0] = seed
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}

func TestScanConcurrencyLimitsAndRateLimiter(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "scans_sec.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	vis := &blockingProgressVision{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	cfg := config.Config{
		DataDir:              t.TempDir(),
		AuthMode:             "none",
		AllowServerGeminiKey: true,
		GeminiAPIKey:         "AI" + "zaSyTestKey12345678901234567890123456",
		MaxUploadMB:          5,
	}
	srv := NewServer(cfg, store, vis, nil, nil)
	h := srv.Handler()

	// Launch 1 scan from default user (filling per-user cap=1) and 1 from another user
	// via direct tracker slot (filling global cap=2).
	relOther, otherStatus, _, _ := acquireScanSlot(srv, "other-user")
	if otherStatus != 0 {
		t.Fatalf("expected other-user slot acquired, got status=%d", otherStatus)
	}
	defer relOther()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		req := makeMultipartScanRequest(t, "/api/scans", makeTinyJPEG(t, 40, 40, 1))
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusCreated {
			t.Errorf("concurrent scan expected 201, got %d (%s)", rr.Code, rr.Body.String())
		}
	}()
	<-vis.started
	// Wait briefly until both slots are acquired in the tracker.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		tr := getScanTracker(srv)
		tr.mu.Lock()
		n := tr.total
		tr.mu.Unlock()
		if n == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 2nd concurrent scan from same user must be rejected with 429 TOO_MANY_CONCURRENT_SCANS
	// (single user cannot saturate global cap=2).
	req2 := makeMultipartScanRequest(t, "/api/scans", makeTinyJPEG(t, 60, 60, 9))
	rr2 := httptest.NewRecorder()
	h.ServeHTTP(rr2, req2)
	if rr2.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 TOO_MANY_CONCURRENT_SCANS, got %d (%s)", rr2.Code, rr2.Body.String())
	}

	// A 3rd distinct user hits 503 SERVER_BUSY when global cap=2 is occupied.
	if _, status3, code3, _ := acquireScanSlot(srv, "third-user"); status3 != http.StatusServiceUnavailable || code3 != "SERVER_BUSY" {
		t.Fatalf("expected 503 SERVER_BUSY for third user, got status=%d code=%s", status3, code3)
	}

	close(vis.release)
	wg.Wait()

	// Verify ScanLimiter blocks when exhausted.
	srv.ScanLimiter = newUserRateLimiter(1, time.Hour)
	reqA := makeMultipartScanRequest(t, "/api/scans", makeTinyJPEG(t, 70, 70, 11))
	rrA := httptest.NewRecorder()
	h.ServeHTTP(rrA, reqA)
	if rrA.Code != http.StatusCreated {
		t.Fatalf("expected 201 on first limited scan, got %d", rrA.Code)
	}
	reqB := makeMultipartScanRequest(t, "/api/scans", makeTinyJPEG(t, 71, 71, 12))
	rrB := httptest.NewRecorder()
	h.ServeHTTP(rrB, reqB)
	if rrB.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 from ScanLimiter, got %d (%s)", rrB.Code, rrB.Body.String())
	}
}

func TestScanSSEDisconnectMarksSessionFailedNotAnalyzing(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "scans_cancel.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	vis := &blockingProgressVision{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	cfg := config.Config{
		DataDir:              t.TempDir(),
		AuthMode:             "none",
		AllowServerGeminiKey: true,
		GeminiAPIKey:         "AI" + "zaSyTestKey12345678901234567890123456",
		MaxUploadMB:          5,
	}
	srv := NewServer(cfg, store, vis, nil, nil)
	h := srv.Handler()

	reqCtx, cancelReq := context.WithCancel(context.Background())
	req := makeMultipartScanRequest(t, "/api/scans?stream=1", makeTinyJPEG(t, 50, 50, 5)).WithContext(reqCtx)
	req.Header.Set("Accept", "text/event-stream")
	rr := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(rr, req)
	}()

	<-vis.started
	cancelReq()
	<-done

	scans, err := store.ListScanSessions(context.Background(), 10)
	if err != nil || len(scans) != 1 {
		t.Fatalf("expected 1 scan session, got len=%d err=%v", len(scans), err)
	}
	if scans[0].Status != "failed" {
		t.Fatalf("expected canceled SSE scan to persist status=failed (not stuck analyzing), got %q", scans[0].Status)
	}
}

func TestConfirmBatchAndRecentScansHardCap(t *testing.T) {
	ctx := db.WithUserID(context.Background(), db.DefaultUserID)
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "scans_batch.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	cfg := config.Config{DataDir: t.TempDir(), AuthMode: "none", MaxUploadMB: 5}
	srv := NewServer(cfg, store, nil, nil, nil)

	// 1. Verify recordRecentScan never exceeds maxRecentScans.
	for i := 0; i < maxRecentScans+25; i++ {
		srv.recordRecentScan("k-"+string(rune('a'+(i%26)))+"-"+jsonNumber(i), "sess")
	}
	srv.recentScanMu.Lock()
	count := len(srv.recentScans)
	srv.recentScanMu.Unlock()
	if count > maxRecentScans {
		t.Fatalf("expected recentScans capped at %d, got %d", maxRecentScans, count)
	}

	// 2. Verify handleConfirmBatch uses BatchScanStore cleanly.
	sess, err := store.CreateScanSession(ctx, "scan.jpg", "image/jpeg", 800, 600, "", "gemini-4-helium")
	if err != nil {
		t.Fatalf("CreateScanSession: %v", err)
	}
	_, err = store.SaveScanResults(ctx, sess.ID, "reviewing", "", []db.ScanCandidateInput{
		{Position: 1, Title: "Album 1", SeriesName: "S", VolumeNumber: "1", ItemType: "comic", Confidence: "high"},
		{Position: 2, Title: "Album 2", SeriesName: "S", VolumeNumber: "2", ItemType: "comic", Confidence: "high"},
	})
	if err != nil {
		t.Fatalf("SaveScanResults: %v", err)
	}
	payload := `{"min_confidence":"all","skip_duplicates":true}`
	req := httptest.NewRequest(http.MethodPost, "/api/scans/"+sess.ID+"/confirm-batch", bytes.NewBufferString(payload))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("handleConfirmBatch expected 200, got %d (%s)", rr.Code, rr.Body.String())
	}
	var out struct {
		ConfirmedCount int            `json:"confirmed_count"`
		Session        db.ScanSession `json:"session"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if out.ConfirmedCount != 2 || out.Session.Status != "completed" {
		t.Fatalf("unexpected confirm-batch result: %+v", out)
	}
}

func jsonNumber(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

type saveReviewFailOnceStore struct {
	db.Store
	mu     sync.Mutex
	failed bool
	err    error
}

func (s *saveReviewFailOnceStore) SaveScanResults(ctx context.Context, sessionID, status, errMsg string, candidates []db.ScanCandidateInput) (*db.ScanSession, error) {
	if status == "reviewing" {
		s.mu.Lock()
		shouldFail := !s.failed
		s.failed = true
		err := s.err
		s.mu.Unlock()
		if shouldFail {
			return nil, err
		}
	}
	return s.Store.SaveScanResults(ctx, sessionID, status, errMsg, candidates)
}

func TestScanSaveFailureMarksFailedAndDoesNotPoisonDedupCache(t *testing.T) {
	ctx := context.Background()
	base, err := db.Open(ctx, filepath.Join(t.TempDir(), "scans_save_fail.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer base.Close()

	sentinel := "internal-sqlite-detail-987654"
	store := &saveReviewFailOnceStore{Store: base, err: errors.New(sentinel)}
	vis := &blockingProgressVision{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	close(vis.release)

	cfg := config.Config{
		DataDir:              t.TempDir(),
		AuthMode:             "none",
		AllowServerGeminiKey: true,
		GeminiAPIKey:         "AI" + "zaSyTestKey12345678901234567890123456",
		MaxUploadMB:          5,
	}
	srv := NewServer(cfg, store, vis, nil, nil)
	h := srv.Handler()
	img := makeTinyJPEG(t, 48, 48, 7)

	// 1. SSE scan fails during SaveScanResults("reviewing"): marks session failed and does not leak sentinel.
	req1 := makeMultipartScanRequest(t, "/api/scans?stream=1", img)
	req1.Header.Set("Accept", "text/event-stream")
	rr1 := httptest.NewRecorder()
	h.ServeHTTP(rr1, req1)
	if !strings.Contains(rr1.Body.String(), "event: error") || strings.Contains(rr1.Body.String(), sentinel) {
		t.Fatalf("unexpected SSE error response: %s", rr1.Body.String())
	}

	scans, err := base.ListScanSessions(ctx, 10)
	if err != nil || len(scans) != 1 || scans[0].Status != "failed" {
		t.Fatalf("expected 1 failed session after save failure, got err=%v scans=%+v", err, scans)
	}

	// 2. Retrying the exact same image must NOT reuse the failed session from recentScans; it succeeds cleanly.
	req2 := makeMultipartScanRequest(t, "/api/scans", img)
	rr2 := httptest.NewRecorder()
	h.ServeHTTP(rr2, req2)
	if rr2.Code != http.StatusCreated {
		t.Fatalf("retry scan expected 201, got %d (%s)", rr2.Code, rr2.Body.String())
	}
	var created db.ScanSession
	if err := json.Unmarshal(rr2.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode retry scan: %v", err)
	}
	if created.ID == scans[0].ID || created.Status != "reviewing" {
		t.Fatalf("expected fresh reviewing session on retry, got %+v (old=%s)", created, scans[0].ID)
	}
}

func TestRecentScansBoundaryAndConcurrentRace(t *testing.T) {
	srv := &Server{}

	// Exact boundary (ExpiresAt <= now) expires and deletes the entry.
	srv.recentScanMu.Lock()
	srv.recentScans = map[string]recentScanEntry{
		"expired": {SessionID: "old", ExpiresAt: time.Now()},
	}
	srv.recentScanMu.Unlock()
	if got := srv.lookupRecentScan("expired"); got != "" {
		t.Fatalf("expected expired boundary entry to return empty, got %q", got)
	}
	srv.recentScanMu.Lock()
	_, stillPresent := srv.recentScans["expired"]
	srv.recentScanMu.Unlock()
	if stillPresent {
		t.Fatal("expected expired entry to be deleted on lookup")
	}

	// Concurrent record/lookup stays race-free and strictly capped at maxRecentScans.
	start := make(chan struct{})
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-start
			for i := 0; i < 400; i++ {
				k := "g" + jsonNumber(id) + "-k" + jsonNumber(i)
				srv.recordRecentScan(k, "s"+jsonNumber(i))
				_ = srv.lookupRecentScan(k)
			}
		}(g)
	}
	close(start)
	wg.Wait()

	srv.recentScanMu.Lock()
	n := len(srv.recentScans)
	srv.recentScanMu.Unlock()
	if n > maxRecentScans {
		t.Fatalf("recentScans len=%d exceeds maxRecentScans=%d", n, maxRecentScans)
	}
}

func TestScanTrackerServerScopedConcurrency(t *testing.T) {
	srv := &Server{}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			rel, status, _, _ := acquireScanSlot(srv, "u"+jsonNumber(idx%4))
			if status == 0 {
				rel()
				rel() // idempotent second release must not underflow
			}
		}(i)
	}
	close(start)
	wg.Wait()

	tr := getScanTracker(srv)
	tr.mu.Lock()
	total := tr.total
	users := len(tr.byUser)
	tr.mu.Unlock()
	if total != 0 || users != 0 {
		t.Fatalf("expected clean tracker state (total=0, users=0), got total=%d users=%d", total, users)
	}
}

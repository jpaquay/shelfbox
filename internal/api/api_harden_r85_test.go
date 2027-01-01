package api

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/auth"
	"github.com/jpaquay/shelfbox/internal/blob"
	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/db"
	"github.com/jpaquay/shelfbox/internal/enrich"
	"github.com/jpaquay/shelfbox/internal/vision"
)

func makeDummyKeyR85(suffix string) string {
	const prefix = "AI" + "za"
	base := strings.Repeat("9", 35)
	if len(suffix) >= len(base) {
		return prefix + suffix[:len(base)]
	}
	return prefix + base[:len(base)-len(suffix)] + suffix
}

func makeValidPNGR85(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	img.Set(0, 0, color.RGBA{R: 120, G: 140, B: 160, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func makeScanMultipartR85(t *testing.T, imgBytes []byte) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("image", "shelf.png")
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err := fw.Write(imgBytes); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return &buf, mw.FormDataContentType()
}

type countingVisionR85 struct {
	calls atomic.Int32
}

func (c *countingVisionR85) AnalyzeBookshelf(context.Context, []byte, string, string, string, string) ([]vision.DetectedBook, error) {
	c.calls.Add(1)
	return []vision.DetectedBook{{Title: "Sample Book"}}, nil
}

func (c *countingVisionR85) IdentifySingleItem(context.Context, []byte, string, string, string) (*vision.DetectedBook, error) {
	c.calls.Add(1)
	return &vision.DetectedBook{Title: "Sample Book"}, nil
}

// failingWriteResponseWriter triggers a write error on the initial SSE event flush so
// cancelScan() runs before commitUsage() executes.
type failingWriteResponseWriterR85 struct {
	header http.Header
	code   int
	writes atomic.Int32
}

func (w *failingWriteResponseWriterR85) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *failingWriteResponseWriterR85) Write(p []byte) (int, error) {
	w.writes.Add(1)
	return 0, errors.New("client disconnected")
}

func (w *failingWriteResponseWriterR85) WriteHeader(statusCode int) {
	w.code = statusCode
}

func (w *failingWriteResponseWriterR85) Flush() {}

func TestEnrichResolversPreserveUserAndGlobalLimitersR85(t *testing.T) {
	base := openTestAPIStore(t)
	store := &atomicErrorQuotaStore{Store: base}
	enricher := &enrich.Service{Store: store}
	cfg := config.Config{
		AuthMode:                "firebase",
		SessionSecret:           strings.Repeat("s", 32),
		StorageBackend:          "firestore",
		KeyEncryptionSecret:     strings.Repeat("k", 32),
		AllowServerGeminiKey:    true,
		GeminiAPIKey:            makeDummyKeyR85("srv01"),
		SummaryModel:            "gemini-3.5-flash-lite",
		ServerDailyEnrichCap:    2,
		ServerDailyGroundingCap: 1,
	}
	srv := NewServer(cfg, store, nil, enricher, nil)
	srv.SummaryLimiter = newUserRateLimiter(2, time.Hour)
	srv.DailySummaryLimiter = newUserRateLimiter(2, 24*time.Hour)

	userCtx := auth.WithUser(db.WithUserID(context.Background(), "user-r85-a"), &auth.User{
		UID:           "user-r85-a",
		Email:         "user-a@example.test",
		EmailVerified: true,
	})

	// 1. Atomic store failure must NOT burn the user's SummaryLimiter tokens.
	store.reserveErr.Store(true)
	store.allowDaily.Store(false)
	if key, _ := srv.Enrich.ResolveGemini(userCtx); key != "" {
		t.Fatalf("expected ResolveGemini to reject on atomic error, got non-empty key")
	}
	if target, _ := srv.Enrich.ResolveGeminiTarget(userCtx); target.IsConfigured() {
		t.Fatalf("expected ResolveGeminiTarget to reject on atomic error")
	}
	if rem := srv.SummaryLimiter.Remaining("summary:user-r85-a"); rem != 2 {
		t.Fatalf("SummaryLimiter remaining after atomic errors = %d, want 2", rem)
	}

	// 2. Global daily denial must NOT burn the user's SummaryLimiter tokens.
	store.reserveErr.Store(false)
	store.allowDaily.Store(false)
	if key, _ := srv.Enrich.ResolveGemini(userCtx); key != "" {
		t.Fatalf("expected ResolveGemini to reject when daily cap denied, got non-empty key")
	}
	if target, _ := srv.Enrich.ResolveGeminiTarget(userCtx); target.IsConfigured() {
		t.Fatalf("expected ResolveGeminiTarget to reject when daily cap denied")
	}
	if rem := srv.SummaryLimiter.Remaining("summary:user-r85-a"); rem != 2 {
		t.Fatalf("SummaryLimiter remaining after daily cap denial = %d, want 2", rem)
	}

	// 3. Exhausting SummaryLimiter for user-a must NOT call ReserveGlobalDailyCap or drain global cap.
	store.allowDaily.Store(true)
	callsBefore := store.calls.Load()
	srv.SummaryLimiter = newUserRateLimiter(0, time.Hour)
	if key, _ := srv.Enrich.ResolveGemini(userCtx); key != "" {
		t.Fatalf("expected ResolveGemini to reject when SummaryLimiter=0, got non-empty key")
	}
	if target, _ := srv.Enrich.ResolveGeminiTarget(userCtx); target.IsConfigured() {
		t.Fatalf("expected ResolveGeminiTarget to reject when SummaryLimiter=0")
	}
	if got := store.calls.Load(); got != callsBefore {
		t.Fatalf("ReserveGlobalDailyCap called %d extra times when SummaryLimiter exhausted, want 0", got-callsBefore)
	}
	if rem := srv.DailySummaryLimiter.Remaining("global:summary"); rem != 2 {
		t.Fatalf("DailySummaryLimiter remaining = %d, want 2", rem)
	}

	// 4. Exhausted DailySummaryLimiter must NOT burn a healthy user's SummaryLimiter tokens.
	srv.SummaryLimiter = newUserRateLimiter(3, time.Hour)
	srv.DailySummaryLimiter = newUserRateLimiter(0, 24*time.Hour)
	if key, _ := srv.Enrich.ResolveGemini(userCtx); key != "" {
		t.Fatalf("expected ResolveGemini to reject when DailySummaryLimiter=0, got non-empty key")
	}
	if target, _ := srv.Enrich.ResolveGeminiTarget(userCtx); target.IsConfigured() {
		t.Fatalf("expected ResolveGeminiTarget to reject when DailySummaryLimiter=0")
	}
	if rem := srv.SummaryLimiter.Remaining("summary:user-r85-a"); rem != 3 {
		t.Fatalf("SummaryLimiter remaining when DailySummaryLimiter=0 = %d, want 3", rem)
	}

	// 5. Concurrent -race check with limited capacity never exceeds DailySummaryLimiter.
	srv.SummaryLimiter = newUserRateLimiter(10, time.Hour)
	srv.DailySummaryLimiter = newUserRateLimiter(2, 24*time.Hour)
	var allowed atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			uid := "user-r85-race-" + string(rune('a'+idx))
			ctx := auth.WithUser(db.WithUserID(context.Background(), uid), &auth.User{
				UID:           uid,
				Email:         uid + "@example.test",
				EmailVerified: true,
			})
			if idx%2 == 0 {
				if key, _ := srv.Enrich.ResolveGemini(ctx); key != "" {
					allowed.Add(1)
				}
			} else {
				if target, _ := srv.Enrich.ResolveGeminiTarget(ctx); target.IsConfigured() {
					allowed.Add(1)
				}
			}
		}(i)
	}
	wg.Wait()
	if got := allowed.Load(); got != 2 {
		t.Fatalf("concurrent allowed enrich resolutions = %d, want 2", got)
	}
}

func TestHandleCreateScanPreDispatchCancelSkipsQuotaCommitR85(t *testing.T) {
	store := openTestAPIStore(t)
	blobs := blob.NewLocalStore(t.TempDir())
	vis := &countingVisionR85{}
	cfg := config.Config{
		AuthMode:             "firebase",
		SessionSecret:        strings.Repeat("t", 32),
		StorageBackend:       "firestore",
		KeyEncryptionSecret:  strings.Repeat("m", 32),
		AllowServerGeminiKey: true,
		GeminiAPIKey:         makeDummyKeyR85("scan1"),
		MaxUploadMB:          10,
		StarterScanLimit:     1,
		ServerDailyScanCap:   1,
	}
	srv := NewServer(cfg, store, vis, nil, nil, blobs)
	srv.IPBurstLimiter = newUserRateLimiter(10, time.Hour)
	srv.ScanLimiter = newUserRateLimiter(10, time.Hour)

	uid := "user-r85-cancel"
	userCtx := auth.WithUser(db.WithUserID(context.Background(), uid), &auth.User{
		UID:           uid,
		Email:         "cancel-user@example.test",
		EmailVerified: true,
	})

	img := makeValidPNGR85(t)
	body, ct := makeScanMultipartR85(t, img)
	req := httptest.NewRequest(http.MethodPost, "/api/scans", body).WithContext(userCtx)
	req.Header.Set("Content-Type", ct)
	req.Header.Set("Accept", "text/event-stream")
	req.RemoteAddr = "127.0.0.1:1234"

	rw := &failingWriteResponseWriterR85{}
	srv.handleCreateScan(rw, req)

	if vis.calls.Load() != 0 {
		t.Fatalf("expected vision analyzer not to be called after pre-dispatch cancel, got %d calls", vis.calls.Load())
	}
	if used, err := store.GetSetting(userCtx, settingStarterScansUsed); err != nil {
		t.Fatalf("GetSetting starter_scans_used: %v", err)
	} else if used != "" && used != "0" {
		t.Fatalf("expected starter_scans_used to remain uncommitted, got %q", used)
	}
	if rem := srv.DailyScanLimiter.Remaining("global:scan"); rem != 1 {
		t.Fatalf("expected DailyScanLimiter remaining = 1, got %d", rem)
	}
	srv.quotaMu.Lock()
	inFlight := srv.inFlightStarter[uid+":scan"]
	inFlightDaily := srv.inFlightDaily["global:scan"]
	srv.quotaMu.Unlock()
	if inFlight != 0 || inFlightDaily != 0 {
		t.Fatalf("expected in-flight slots released, got starter=%d daily=%d", inFlight, inFlightDaily)
	}

	sessions, err := store.ListScanSessions(userCtx, 10)
	if err != nil {
		t.Fatalf("ListScanSessions: %v", err)
	}
	if len(sessions) != 1 || sessions[0].Status != "failed" {
		t.Fatalf("expected 1 failed scan session, got %+v", sessions)
	}
}

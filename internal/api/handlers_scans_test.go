package api

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"hash/crc32"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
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

type scanTestAnalyzer struct {
	books []vision.DetectedBook
	err   error
	calls int
	mu    sync.Mutex
}

func (a *scanTestAnalyzer) AnalyzeBookshelf(context.Context, []byte, string, string, string, string) ([]vision.DetectedBook, error) {
	a.mu.Lock()
	a.calls++
	a.mu.Unlock()
	return a.books, a.err
}

func (a *scanTestAnalyzer) IdentifySingleItem(context.Context, []byte, string, string, string) (*vision.DetectedBook, error) {
	return nil, errors.New("not implemented")
}

func (a *scanTestAnalyzer) callCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls
}

type scanTestDetailedAnalyzer struct {
	res *vision.ScanResult
	err error
}

func (a *scanTestDetailedAnalyzer) AnalyzeBookshelf(context.Context, []byte, string, string, string, string) ([]vision.DetectedBook, error) {
	if a.res == nil {
		return nil, a.err
	}
	return a.res.Books, a.err
}

func (a *scanTestDetailedAnalyzer) IdentifySingleItem(context.Context, []byte, string, string, string) (*vision.DetectedBook, error) {
	return nil, errors.New("not implemented")
}

func (a *scanTestDetailedAnalyzer) AnalyzeBookshelfDetailed(context.Context, []byte, string, string, string, string) (*vision.ScanResult, error) {
	return a.res, a.err
}

type scanTestProgressAnalyzer struct {
	res    *vision.ScanResult
	err    error
	events []vision.ScanProgress
}

func (a *scanTestProgressAnalyzer) AnalyzeBookshelf(context.Context, []byte, string, string, string, string) ([]vision.DetectedBook, error) {
	if a.res == nil {
		return nil, a.err
	}
	return a.res.Books, a.err
}

func (a *scanTestProgressAnalyzer) IdentifySingleItem(context.Context, []byte, string, string, string) (*vision.DetectedBook, error) {
	return nil, errors.New("not implemented")
}

func (a *scanTestProgressAnalyzer) AnalyzeBookshelfDetailed(context.Context, []byte, string, string, string, string) (*vision.ScanResult, error) {
	return a.res, a.err
}

func (a *scanTestProgressAnalyzer) AnalyzeBookshelfWithProgress(_ context.Context, _ []byte, _, _, _, _ string, onProgress vision.ProgressFunc) (*vision.ScanResult, error) {
	if onProgress != nil {
		for _, ev := range a.events {
			onProgress(ev)
		}
	}
	return a.res, a.err
}

// scanFailingStore wraps db.Store to inject failures on selected scan operations.
type scanFailingStore struct {
	db.Store
	listErr       error
	createErr     error
	setImageErr   error
	saveResultErr error
	deleteErr     error
	confirmErr    error
	setStatusErr  error
}

func (f *scanFailingStore) ListScanSessions(ctx context.Context, limit int) ([]db.ScanSession, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.Store.ListScanSessions(ctx, limit)
}

func (f *scanFailingStore) CreateScanSession(ctx context.Context, imagePath, imageMime string, width, height int, defaultLocationID, modelUsed string) (*db.ScanSession, error) {
	if f.createErr != nil {
		return nil, f.createErr
	}
	return f.Store.CreateScanSession(ctx, imagePath, imageMime, width, height, defaultLocationID, modelUsed)
}

func (f *scanFailingStore) SetScanImagePath(ctx context.Context, sessionID, imagePath string) error {
	if f.setImageErr != nil {
		return f.setImageErr
	}
	return f.Store.SetScanImagePath(ctx, sessionID, imagePath)
}

func (f *scanFailingStore) SaveScanResults(ctx context.Context, sessionID, status, errMsg string, candidates []db.ScanCandidateInput) (*db.ScanSession, error) {
	if f.saveResultErr != nil {
		return nil, f.saveResultErr
	}
	return f.Store.SaveScanResults(ctx, sessionID, status, errMsg, candidates)
}

func (f *scanFailingStore) DeleteScanSession(ctx context.Context, sessionID string) (string, error) {
	if f.deleteErr != nil {
		return "", f.deleteErr
	}
	return f.Store.DeleteScanSession(ctx, sessionID)
}

func (f *scanFailingStore) ConfirmScanCandidate(ctx context.Context, sessionID, candidateID, itemID string, edited db.ItemInput) error {
	if f.confirmErr != nil {
		return f.confirmErr
	}
	return f.Store.ConfirmScanCandidate(ctx, sessionID, candidateID, itemID, edited)
}

func (f *scanFailingStore) SetScanCandidateStatus(ctx context.Context, sessionID, candidateID, status string) error {
	if f.setStatusErr != nil {
		return f.setStatusErr
	}
	return f.Store.SetScanCandidateStatus(ctx, sessionID, candidateID, status)
}

// nonBatchScanStore intentionally hides db.BatchScanStore to test the per-candidate fallback path.
type nonBatchScanStore struct {
	db.Store
	confirmErrOnce string
}

func (n *nonBatchScanStore) ConfirmScanCandidate(ctx context.Context, sessionID, candidateID, itemID string, edited db.ItemInput) error {
	if n.confirmErrOnce != "" && candidateID == n.confirmErrOnce {
		return errors.New("simulated confirm failure")
	}
	return n.Store.ConfirmScanCandidate(ctx, sessionID, candidateID, itemID, edited)
}

// scanStreamBlobStore implements blob.StreamStore for testing ETag, 304, Stat/OpenReader errors, and content-type fallback.
type scanStreamBlobStore struct {
	data        []byte
	statMeta    blob.BlobMeta
	openMeta    blob.BlobMeta
	statErr     error
	openErr     error
	putErr      error
	deletedKeys []string
}

func (s *scanStreamBlobStore) Put(context.Context, string, string, []byte, string) error {
	return s.putErr
}
func (s *scanStreamBlobStore) Get(context.Context, string, string) ([]byte, string, error) {
	if s.openErr != nil {
		return nil, "", s.openErr
	}
	return s.data, s.statMeta.ContentType, nil
}
func (s *scanStreamBlobStore) Delete(_ context.Context, kind, name string) error {
	s.deletedKeys = append(s.deletedKeys, kind+"/"+name)
	return nil
}
func (s *scanStreamBlobStore) Exists(context.Context, string, string) bool { return len(s.data) > 0 }
func (s *scanStreamBlobStore) Close() error                                 { return nil }
func (s *scanStreamBlobStore) Stat(context.Context, string, string) (blob.BlobMeta, error) {
	if s.statErr != nil {
		return blob.BlobMeta{}, s.statErr
	}
	return s.statMeta, nil
}
func (s *scanStreamBlobStore) OpenReader(context.Context, string, string) (io.ReadCloser, blob.BlobMeta, error) {
	if s.openErr != nil {
		return nil, blob.BlobMeta{}, s.openErr
	}
	return io.NopCloser(bytes.NewReader(s.data)), s.openMeta, nil
}

func newMultipartScanReq(t *testing.T, target, fieldName, filename string, fileData []byte, fields map[string]string) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if fieldName != "" {
		fw, err := mw.CreateFormFile(fieldName, filename)
		if err != nil {
			t.Fatalf("CreateFormFile: %v", err)
		}
		if len(fileData) > 0 {
			if _, err := fw.Write(fileData); err != nil {
				t.Fatalf("fw.Write: %v", err)
			}
		}
	}
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			t.Fatalf("WriteField(%s): %v", k, err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("mw.Close: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, target, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return req
}

// makeOversizedPNGHeader constructs a minimal PNG whose IHDR declares huge dimensions without allocating pixels.
func makeOversizedPNGHeader(width, height uint32) []byte {
	var buf bytes.Buffer
	buf.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:4], width)
	binary.BigEndian.PutUint32(ihdr[4:8], height)
	ihdr[8] = 8 // bit depth
	ihdr[9] = 2 // RGB
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(ihdr)))
	buf.Write(lenBuf[:])
	buf.WriteString("IHDR")
	buf.Write(ihdr)
	crc := crc32.ChecksumIEEE(append([]byte("IHDR"), ihdr...))
	binary.BigEndian.PutUint32(lenBuf[:], crc)
	buf.Write(lenBuf[:])
	return buf.Bytes()
}

func seedScanWithCandidates(t *testing.T, store db.Store, defaultLoc string, cands []db.ScanCandidateInput) *db.ScanSession {
	t.Helper()
	ctx := context.Background()
	sess, err := store.CreateScanSession(ctx, "scan.jpg", "image/jpeg", 800, 600, defaultLoc, "test-vision")
	if err != nil {
		t.Fatalf("CreateScanSession: %v", err)
	}
	if len(cands) == 0 {
		return sess
	}
	updated, err := store.SaveScanResults(ctx, sess.ID, "reviewing", "", cands)
	if err != nil {
		t.Fatalf("SaveScanResults: %v", err)
	}
	return updated
}

func TestAcquireScanSlotPerUserGlobalAndIdempotentRelease(t *testing.T) {
	srv := &Server{}

	rel1, status, _, _ := acquireScanSlot(srv, "user-a")
	if status != 0 || rel1 == nil {
		t.Fatalf("slot 1 failed: status=%d", status)
	}
	rel2, status, _, _ := acquireScanSlot(srv, "user-b")
	if status != 0 || rel2 == nil {
		t.Fatalf("slot 2 failed: status=%d", status)
	}

	// Global cap (2) hit by a different user -> 503 SERVER_BUSY.
	_, status, code, _ := acquireScanSlot(srv, "user-c")
	if status != http.StatusServiceUnavailable || code != "SERVER_BUSY" {
		t.Fatalf("expected 503 SERVER_BUSY, got status=%d code=%q", status, code)
	}

	// Calling release twice must not underflow counters.
	rel1()
	rel1()

	rel3, status, _, _ := acquireScanSlot(srv, "user-b")
	if status != 0 || rel3 == nil {
		t.Fatalf("expected user-b to acquire freed slot, got status=%d", status)
	}

	// Same user hitting per-user cap (2) -> 429 TOO_MANY_CONCURRENT_SCANS.
	_, status, code, _ = acquireScanSlot(srv, "user-b")
	if status != http.StatusTooManyRequests || code != "TOO_MANY_CONCURRENT_SCANS" {
		t.Fatalf("expected 429 TOO_MANY_CONCURRENT_SCANS, got status=%d code=%q", status, code)
	}

	rel2()
	rel3()
	tr := getScanTracker(srv)
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.total != 0 || len(tr.byUser) != 0 {
		t.Fatalf("expected empty tracker after releases, got total=%d byUser=%v", tr.total, tr.byUser)
	}
}

func TestHandleListScans(t *testing.T) {
	t.Run("happy path returns sessions", func(t *testing.T) {
		store := openTestAPIStore(t)
		sess := seedScanWithCandidates(t, store, "", nil)
		srv := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil)

		req := httptest.NewRequest(http.MethodGet, "/api/scans", nil)
		rec := httptest.NewRecorder()
		srv.handleListScans(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (%s)", rec.Code, rec.Body.String())
		}
		var out struct {
			Scans []db.ScanSession `json:"scans"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if len(out.Scans) != 1 || out.Scans[0].ID != sess.ID {
			t.Fatalf("unexpected scans: %+v", out.Scans)
		}
	})

	t.Run("store error propagates mapped status", func(t *testing.T) {
		store := &scanFailingStore{Store: openTestAPIStore(t), listErr: db.ErrUnauthorized}
		srv := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil)

		req := httptest.NewRequest(http.MethodGet, "/api/scans", nil)
		rec := httptest.NewRecorder()
		srv.handleListScans(rec, req)

		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rec.Code)
		}
	})
}

func TestHandleCreateScanValidation(t *testing.T) {
	store := openTestAPIStore(t)
	vis := &scanTestAnalyzer{books: []vision.DetectedBook{{Title: "Book"}}}
	blobs := blob.NewLocalStore(t.TempDir())
	srv := NewServer(config.Config{
		AuthMode:             "none",
		MaxUploadMB:          1,
		AllowServerGeminiKey: true,
		GeminiAPIKey:         "placeholder-server-key",
	}, store, vis, nil, nil, blobs)

	pngBytes := makeTinyPNG(t)
	oversizedBytes := bytes.Repeat([]byte("a"), 1*1024*1024+16)

	cases := []struct {
		name     string
		req      func(t *testing.T) *http.Request
		wantCode int
		wantTag  string
	}{
		{
			name: "invalid multipart content type",
			req: func(t *testing.T) *http.Request {
				req := httptest.NewRequest(http.MethodPost, "/api/scans", strings.NewReader("not-multipart"))
				req.Header.Set("Content-Type", "text/plain")
				return req
			},
			wantCode: http.StatusBadRequest,
			wantTag:  "invalid upload",
		},
		{
			name: "missing image field",
			req: func(t *testing.T) *http.Request {
				return newMultipartScanReq(t, "/api/scans", "", "", nil, map[string]string{"scan_mode": vision.ScanModeFullShelf})
			},
			wantCode: http.StatusBadRequest,
			wantTag:  "missing image",
		},
		{
			name: "empty image file",
			req: func(t *testing.T) *http.Request {
				return newMultipartScanReq(t, "/api/scans", "image", "empty.png", nil, nil)
			},
			wantCode: http.StatusBadRequest,
			wantTag:  "empty",
		},
		{
			name: "image exceeds max upload bytes",
			req: func(t *testing.T) *http.Request {
				return newMultipartScanReq(t, "/api/scans", "image", "big.png", oversizedBytes, nil)
			},
			wantCode: http.StatusBadRequest,
			wantTag:  "exceeds size limit",
		},
		{
			name: "unsupported mime type",
			req: func(t *testing.T) *http.Request {
				return newMultipartScanReq(t, "/api/scans", "image", "notes.txt", []byte("hello plain text file"), nil)
			},
			wantCode: http.StatusBadRequest,
			wantTag:  "unsupported image format",
		},
		{
			name: "invalid location_id",
			req: func(t *testing.T) *http.Request {
				return newMultipartScanReq(t, "/api/scans", "image", "shelf.png", pngBytes, map[string]string{"location_id": "../escape"})
			},
			wantCode: http.StatusBadRequest,
			wantTag:  "invalid location_id",
		},
		{
			name: "invalid scan_mode",
			req: func(t *testing.T) *http.Request {
				return newMultipartScanReq(t, "/api/scans", "image", "shelf.png", pngBytes, map[string]string{"scan_mode": "panoramic"})
			},
			wantCode: http.StatusBadRequest,
			wantTag:  "invalid scan_mode",
		},
		{
			name: "corrupt png header fails image validation",
			req: func(t *testing.T) *http.Request {
				badPNG := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 0}
				return newMultipartScanReq(t, "/api/scans", "image", "corrupt.png", badPNG, nil)
			},
			wantCode: http.StatusBadRequest,
			wantTag:  "INVALID_IMAGE",
		},
		{
			name: "decompression bomb dimensions rejected",
			req: func(t *testing.T) *http.Request {
				return newMultipartScanReq(t, "/api/scans", "image", "bomb.png", makeOversizedPNGHeader(20000, 20000), nil)
			},
			wantCode: http.StatusBadRequest,
			wantTag:  "IMAGE_TOO_LARGE",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			srv.handleCreateScan(rec, tc.req(t))
			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d (%s)", rec.Code, tc.wantCode, rec.Body.String())
			}
			if tc.wantTag != "" && !strings.Contains(rec.Body.String(), tc.wantTag) {
				t.Fatalf("body %q does not contain %q", rec.Body.String(), tc.wantTag)
			}
		})
	}
}

func TestHandleCreateScanAvailabilityAndLimits(t *testing.T) {
	pngBytes := makeTinyPNG(t)

	t.Run("nil vision returns 503", func(t *testing.T) {
		srv := NewServer(config.Config{AuthMode: "none", MaxUploadMB: 5}, openTestAPIStore(t), nil, nil, nil, blob.NewLocalStore(t.TempDir()))
		rec := httptest.NewRecorder()
		srv.handleCreateScan(rec, newMultipartScanReq(t, "/api/scans", "image", "shelf.png", pngBytes, nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", rec.Code)
		}
	})

	t.Run("nil blobs returns 503", func(t *testing.T) {
		srv := NewServer(config.Config{AuthMode: "none", MaxUploadMB: 5}, openTestAPIStore(t), &scanTestAnalyzer{}, nil, nil)
		srv.Blobs = nil
		rec := httptest.NewRecorder()
		srv.handleCreateScan(rec, newMultipartScanReq(t, "/api/scans", "image", "shelf.png", pngBytes, nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", rec.Code)
		}
	})

	t.Run("scan rate limiter returns 429 RATE_LIMITED", func(t *testing.T) {
		srv := NewServer(config.Config{
			AuthMode:             "none",
			MaxUploadMB:          5,
			AllowServerGeminiKey: true,
			GeminiAPIKey:         "placeholder-server-key",
		}, openTestAPIStore(t), &scanTestAnalyzer{books: []vision.DetectedBook{{Title: "A"}}}, nil, nil, blob.NewLocalStore(t.TempDir()))
		srv.ScanLimiter = newUserRateLimiter(1, time.Hour)

		rec1 := httptest.NewRecorder()
		srv.handleCreateScan(rec1, newMultipartScanReq(t, "/api/scans", "image", "s1.jpg", makeTinyJPEG(t, 10, 10, 1), nil))
		if rec1.Code != http.StatusCreated {
			t.Fatalf("first scan = %d, want 201 (%s)", rec1.Code, rec1.Body.String())
		}
		rec2 := httptest.NewRecorder()
		srv.handleCreateScan(rec2, newMultipartScanReq(t, "/api/scans", "image", "s2.jpg", makeTinyJPEG(t, 11, 11, 2), nil))
		if rec2.Code != http.StatusTooManyRequests || !strings.Contains(rec2.Body.String(), "RATE_LIMITED") {
			t.Fatalf("second scan = %d (%s), want 429 RATE_LIMITED", rec2.Code, rec2.Body.String())
		}
	})

	t.Run("global busy slot sets Retry-After 5 and returns 503 SERVER_BUSY", func(t *testing.T) {
		srv := NewServer(config.Config{
			AuthMode:             "none",
			MaxUploadMB:          5,
			AllowServerGeminiKey: true,
			GeminiAPIKey:         "placeholder-server-key",
		}, openTestAPIStore(t), &scanTestAnalyzer{books: []vision.DetectedBook{{Title: "A"}}}, nil, nil, blob.NewLocalStore(t.TempDir()))
		rel1, _, _, _ := acquireScanSlot(srv, "other-user-1")
		rel2, _, _, _ := acquireScanSlot(srv, "other-user-2")
		defer rel1()
		defer rel2()

		req := newMultipartScanReq(t, "/api/scans", "image", "shelf.png", pngBytes, nil)
		req = req.WithContext(db.WithUserID(req.Context(), "waiting-user"))
		rec := httptest.NewRecorder()
		srv.handleCreateScan(rec, req)

		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "SERVER_BUSY") {
			t.Fatalf("status = %d (%s), want 503 SERVER_BUSY", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Retry-After"); got != "5" {
			t.Fatalf("Retry-After = %q, want 5", got)
		}
	})

	t.Run("starter quota exhausted returns 402 STARTER_QUOTA_EXCEEDED", func(t *testing.T) {
		store := openTestAPIStore(t)
		srv := NewServer(config.Config{
			AuthMode:             "firebase",
			MaxUploadMB:          5,
			AllowServerGeminiKey: true,
			GeminiAPIKey:         "placeholder-server-key",
			StarterScanLimit:     1,
			ServerDailyScanCap:   10,
		}, store, &scanTestAnalyzer{books: []vision.DetectedBook{{Title: "A"}}}, nil, nil, blob.NewLocalStore(t.TempDir()))
		uid := "quota-user"
		ctx := auth.WithUser(db.WithUserID(context.Background(), uid), &auth.User{UID: uid, Email: "reader@example.com", EmailVerified: true})
		if err := store.SetSetting(ctx, settingStarterScansUsed, "1"); err != nil {
			t.Fatalf("SetSetting: %v", err)
		}

		req := newMultipartScanReq(t, "/api/scans", "image", "shelf.png", pngBytes, nil).WithContext(ctx)
		rec := httptest.NewRecorder()
		srv.handleCreateScan(rec, req)

		if rec.Code != http.StatusPaymentRequired || !strings.Contains(rec.Body.String(), "STARTER_QUOTA_EXCEEDED") {
			t.Fatalf("status = %d (%s), want 402 STARTER_QUOTA_EXCEEDED", rec.Code, rec.Body.String())
		}
	})

	t.Run("global daily cap exhausted returns 503 SERVER_DAILY_CAP_REACHED", func(t *testing.T) {
		store := openTestAPIStore(t)
		srv := NewServer(config.Config{
			AuthMode:             "firebase",
			MaxUploadMB:          5,
			AllowServerGeminiKey: true,
			GeminiAPIKey:         "placeholder-server-key",
			StarterScanLimit:     5,
			ServerDailyScanCap:   1,
		}, store, &scanTestAnalyzer{books: []vision.DetectedBook{{Title: "A"}}}, nil, nil, blob.NewLocalStore(t.TempDir()))
		srv.DailyScanLimiter = newUserRateLimiter(1, 24*time.Hour)
		_ = srv.DailyScanLimiter.Allow("global:scan")

		uid := "daily-user"
		ctx := auth.WithUser(db.WithUserID(context.Background(), uid), &auth.User{UID: uid, Email: "daily@example.com", EmailVerified: true})
		req := newMultipartScanReq(t, "/api/scans", "image", "shelf.png", pngBytes, nil).WithContext(ctx)
		rec := httptest.NewRecorder()
		srv.handleCreateScan(rec, req)

		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "SERVER_DAILY_CAP_REACHED") {
			t.Fatalf("status = %d (%s), want 503 SERVER_DAILY_CAP_REACHED", rec.Code, rec.Body.String())
		}
	})
}

func TestHandleCreateScanVisionPathsDedupAndErrorRedaction(t *testing.T) {
	t.Run("plain analyzer happy path clamps box_2d, overrides valid dims, and dedups repeat upload", func(t *testing.T) {
		store := openTestAPIStore(t)
		vis := &scanTestAnalyzer{
			books: []vision.DetectedBook{{
				Title:        "Dune",
				Authors:      "Frank Herbert",
				Box2D:        [4]int{900, 1200, -10, 50},
				Confidence:   "high",
				RawSpineText: "DUNE",
			}},
		}
		srv := NewServer(config.Config{
			AuthMode:             "none",
			MaxUploadMB:          5,
			AllowServerGeminiKey: true,
			GeminiAPIKey:         "placeholder-server-key",
		}, store, vis, nil, nil, blob.NewLocalStore(t.TempDir()))

		imgBytes := makeTinyJPEG(t, 20, 15, 7)
		req := newMultipartScanReq(t, "/api/scans", "image", "shelf.jpg", imgBytes, map[string]string{
			"scan_mode": vision.ScanModeSingleShelf,
			"width":     "640",
			"height":    "480",
		})
		rec := httptest.NewRecorder()
		srv.handleCreateScan(rec, req)

		if rec.Code != http.StatusCreated {
			t.Fatalf("first scan status = %d, want 201 (%s)", rec.Code, rec.Body.String())
		}
		var created db.ScanSession
		if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if created.Status != "reviewing" || created.ImageWidth != 640 || created.ImageHeight != 480 {
			t.Fatalf("unexpected session: %+v", created)
		}
		if len(created.Candidates) != 1 {
			t.Fatalf("expected 1 candidate, got %d", len(created.Candidates))
		}
		c := created.Candidates[0]
		if c.BoxYMin != 0 || c.BoxYMax != 900 || c.BoxXMin != 50 || c.BoxXMax != 1000 {
			t.Fatalf("expected clamped+swapped box [0,50,900,1000], got [%d,%d,%d,%d]", c.BoxYMin, c.BoxXMin, c.BoxYMax, c.BoxXMax)
		}

		// Repeat upload with same image + mode returns 200 with cached session without calling Vision again.
		rec2 := httptest.NewRecorder()
		srv.handleCreateScan(rec2, newMultipartScanReq(t, "/api/scans", "image", "shelf.jpg", imgBytes, map[string]string{
			"scan_mode": vision.ScanModeSingleShelf,
		}))
		if rec2.Code != http.StatusOK {
			t.Fatalf("dedup status = %d, want 200 (%s)", rec2.Code, rec2.Body.String())
		}
		var deduped db.ScanSession
		if err := json.Unmarshal(rec2.Body.Bytes(), &deduped); err != nil {
			t.Fatalf("unmarshal dedup: %v", err)
		}
		if deduped.ID != created.ID || vis.callCount() != 1 {
			t.Fatalf("expected deduped id=%s calls=1, got id=%s calls=%d", created.ID, deduped.ID, vis.callCount())
		}
	})

	t.Run("detailed analyzer persists triage and invalid dims fall back to decoded dimensions", func(t *testing.T) {
		store := openTestAPIStore(t)
		vis := &scanTestDetailedAnalyzer{
			res: &vision.ScanResult{
				Books:  []vision.DetectedBook{{Title: "Foundation", Box2D: [4]int{10, 20, 300, 120}, Confidence: "medium"}},
				Triage: &vision.ScanTriage{ContainsBooksProb: 0.99},
			},
		}
		srv := NewServer(config.Config{
			AuthMode:             "none",
			MaxUploadMB:          5,
			AllowServerGeminiKey: true,
			GeminiAPIKey:         "placeholder-server-key",
		}, store, vis, nil, nil, blob.NewLocalStore(t.TempDir()))

		imgBytes := makeTinyJPEG(t, 24, 18, 3)
		req := newMultipartScanReq(t, "/api/scans", "image", "shelf.jpg", imgBytes, map[string]string{
			"width":  "999999",
			"height": "-5",
		})
		rec := httptest.NewRecorder()
		srv.handleCreateScan(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201 (%s)", rec.Code, rec.Body.String())
		}
		var sess db.ScanSession
		if err := json.Unmarshal(rec.Body.Bytes(), &sess); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if sess.ImageWidth != 24 || sess.ImageHeight != 18 {
			t.Fatalf("expected fallback dims 24x18, got %dx%d", sess.ImageWidth, sess.ImageHeight)
		}
		if !strings.Contains(string(sess.Triage), "0.99") {
			t.Fatalf("expected persisted triage JSON, got %q", string(sess.Triage))
		}
	})

	t.Run("progress analyzer SSE stream emits progress and complete events", func(t *testing.T) {
		store := openTestAPIStore(t)
		vis := &scanTestProgressAnalyzer{
			events: []vision.ScanProgress{{Stage: "reading", TotalTiles: 2, CompletedTiles: 1}},
			res: &vision.ScanResult{
				Books: []vision.DetectedBook{{Title: "Blacksad", Box2D: [4]int{5, 5, 100, 50}, Confidence: "high"}},
			},
		}
		srv := NewServer(config.Config{
			AuthMode:             "none",
			MaxUploadMB:          5,
			AllowServerGeminiKey: true,
			GeminiAPIKey:         "placeholder-server-key",
		}, store, vis, nil, nil, blob.NewLocalStore(t.TempDir()))

		req := newMultipartScanReq(t, "/api/scans?stream=1", "image", "shelf.jpg", makeTinyJPEG(t, 20, 20, 4), map[string]string{"stream": "1"})
		rec := httptest.NewRecorder()
		srv.handleCreateScan(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("SSE status = %d, want 200", rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
			t.Fatalf("Content-Type = %q, want text/event-stream", ct)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-cache, no-store" {
			t.Fatalf("Cache-Control = %q, want no-cache, no-store", cc)
		}
		body := rec.Body.String()
		for _, want := range []string{"event: progress", "event: complete", "Blacksad"} {
			if !strings.Contains(body, want) {
				t.Fatalf("SSE body missing %q: %s", want, body)
			}
		}
	})

	t.Run("store failures on create and set image path clean up properly", func(t *testing.T) {
		base := openTestAPIStore(t)
		blobs := &scanStreamBlobStore{}

		srvCreateFail := NewServer(config.Config{
			AuthMode:             "none",
			MaxUploadMB:          5,
			AllowServerGeminiKey: true,
			GeminiAPIKey:         "placeholder-server-key",
		}, &scanFailingStore{Store: base, createErr: db.ErrConflict}, &scanTestAnalyzer{}, nil, nil, blobs)
		rec1 := httptest.NewRecorder()
		srvCreateFail.handleCreateScan(rec1, newMultipartScanReq(t, "/api/scans", "image", "s.png", makeTinyPNG(t), nil))
		if rec1.Code != http.StatusConflict {
			t.Fatalf("CreateScanSession error status = %d, want 409", rec1.Code)
		}

		srvSetImgFail := NewServer(config.Config{
			AuthMode:             "none",
			MaxUploadMB:          5,
			AllowServerGeminiKey: true,
			GeminiAPIKey:         "placeholder-server-key",
		}, &scanFailingStore{Store: base, setImageErr: db.ErrInvalid}, &scanTestAnalyzer{}, nil, nil, blobs)
		rec2 := httptest.NewRecorder()
		srvSetImgFail.handleCreateScan(rec2, newMultipartScanReq(t, "/api/scans", "image", "s.png", makeTinyPNG(t), nil))
		if rec2.Code != http.StatusBadRequest {
			t.Fatalf("SetScanImagePath error status = %d, want 400", rec2.Code)
		}
		if len(blobs.deletedKeys) != 1 {
			t.Fatalf("expected blob cleanup after SetScanImagePath error, got deleted=%v", blobs.deletedKeys)
		}
	})

	t.Run("vision errors map status codes and redact secrets in JSON, SSE, and DB", func(t *testing.T) {
		fakeGeminiSecret := "AI" + "zaSyFakeTestSecretValue1234567890abcd"

		cases := []struct {
			name       string
			err        error
			stream     bool
			wantStatus int
			wantCode   string
			wantSecret bool
		}{
			{"missing api key json", vision.ErrMissingAPIKey, false, http.StatusPreconditionRequired, "GEMINI_KEY_REQUIRED", false},
			{"missing api key sse", vision.ErrMissingAPIKey, true, http.StatusOK, "GEMINI_KEY_REQUIRED", false},
			{"no books json", vision.ErrNoBooksDetected, false, http.StatusUnprocessableEntity, "NO_BOOKS_DETECTED", false},
			{"no books sse", vision.ErrNoBooksDetected, true, http.StatusOK, "NO_BOOKS_DETECTED", false},
			{"upstream secret redacted json", errors.New("upstream failed key=" + fakeGeminiSecret), false, http.StatusBadGateway, "", false},
			{"upstream secret redacted sse", errors.New("upstream failed key=" + fakeGeminiSecret), true, http.StatusOK, "", false},
		}

		for idx, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				store := openTestAPIStore(t)
				srv := NewServer(config.Config{
					AuthMode:             "none",
					MaxUploadMB:          5,
					AllowServerGeminiKey: true,
					GeminiAPIKey:         "placeholder-server-key",
				}, store, &scanTestAnalyzer{err: tc.err}, nil, nil, blob.NewLocalStore(t.TempDir()))

				fields := map[string]string{}
				if tc.stream {
					fields["stream"] = "1"
				}
				rec := httptest.NewRecorder()
				srv.handleCreateScan(rec, newMultipartScanReq(t, "/api/scans", "image", "s.jpg", makeTinyJPEG(t, 12+idx, 12+idx, byte(idx+1)), fields))

				if rec.Code != tc.wantStatus {
					t.Fatalf("status = %d, want %d (%s)", rec.Code, tc.wantStatus, rec.Body.String())
				}
				body := rec.Body.String()
				if strings.Contains(body, fakeGeminiSecret) {
					t.Fatalf("response leaked secret: %s", body)
				}
				if tc.wantCode != "" && !strings.Contains(body, tc.wantCode) {
					t.Fatalf("body %q missing code %q", body, tc.wantCode)
				}
				if tc.stream && !strings.Contains(body, "event: error") {
					t.Fatalf("expected SSE error event, got %s", body)
				}
				sessions, err := store.ListScanSessions(context.Background(), 5)
				if err != nil || len(sessions) != 1 {
					t.Fatalf("ListScanSessions: len=%d err=%v", len(sessions), err)
				}
				if sessions[0].Status != "failed" {
					t.Fatalf("persisted status = %q, want failed", sessions[0].Status)
				}
				if strings.Contains(sessions[0].ErrorMessage, fakeGeminiSecret) {
					t.Fatalf("persisted error leaked secret: %q", sessions[0].ErrorMessage)
				}
			})
		}
	})

	t.Run("user BYOK auth error marks saved key invalid and returns 428 USER_KEY_INVALID", func(t *testing.T) {
		store := openTestAPIStore(t)
		fakeUserKey := "AI" + "zaSyUserRejectedKey1234567890abcdefgh"
		if err := store.SetSetting(context.Background(), settingGeminiKey, fakeUserKey); err != nil {
			t.Fatalf("SetSetting key: %v", err)
		}
		if err := store.SetSetting(context.Background(), settingGeminiKeyStatus, "valid"); err != nil {
			t.Fatalf("SetSetting status: %v", err)
		}
		srv := NewServer(config.Config{
			AuthMode:             "none",
			MaxUploadMB:          5,
			AllowServerGeminiKey: false,
		}, store, &scanTestAnalyzer{err: errors.New("API_KEY_INVALID: status 401")}, nil, nil, blob.NewLocalStore(t.TempDir()))

		rec := httptest.NewRecorder()
		srv.handleCreateScan(rec, newMultipartScanReq(t, "/api/scans", "image", "s.png", makeTinyPNG(t), nil))

		if rec.Code != http.StatusPreconditionRequired || !strings.Contains(rec.Body.String(), "USER_KEY_INVALID") {
			t.Fatalf("status = %d (%s), want 428 USER_KEY_INVALID", rec.Code, rec.Body.String())
		}
		st, err := store.GetSetting(context.Background(), settingGeminiKeyStatus)
		if err != nil || st != "invalid" {
			t.Fatalf("expected gemini_key_status=invalid, got %q (err=%v)", st, err)
		}
	})

	t.Run("save scan results error returns JSON 500 or redacted SSE error", func(t *testing.T) {
		fakeSecret := "AI" + "zaSySaveErrSecret1234567890abcdefghij"
		base := openTestAPIStore(t)
		fs := &scanFailingStore{Store: base, saveResultErr: errors.New("db write failed " + fakeSecret)}
		srv := NewServer(config.Config{
			AuthMode:             "none",
			MaxUploadMB:          5,
			AllowServerGeminiKey: true,
			GeminiAPIKey:         "placeholder-server-key",
		}, fs, &scanTestAnalyzer{books: []vision.DetectedBook{{Title: "X"}}}, nil, nil, blob.NewLocalStore(t.TempDir()))

		recJSON := httptest.NewRecorder()
		srv.handleCreateScan(recJSON, newMultipartScanReq(t, "/api/scans", "image", "j.jpg", makeTinyJPEG(t, 14, 14, 21), nil))
		if recJSON.Code != http.StatusInternalServerError || strings.Contains(recJSON.Body.String(), fakeSecret) {
			t.Fatalf("JSON save error = %d (%s)", recJSON.Code, recJSON.Body.String())
		}

		recSSE := httptest.NewRecorder()
		srv.handleCreateScan(recSSE, newMultipartScanReq(t, "/api/scans", "image", "s.jpg", makeTinyJPEG(t, 15, 15, 22), map[string]string{"stream": "1"}))
		if recSSE.Code != http.StatusOK || !strings.Contains(recSSE.Body.String(), "event: error") || strings.Contains(recSSE.Body.String(), fakeSecret) {
			t.Fatalf("SSE save error = %d (%s)", recSSE.Code, recSSE.Body.String())
		}
	})
}

func TestHandleGetDeleteAndImageScan(t *testing.T) {
	t.Run("get and delete scan validation and happy path", func(t *testing.T) {
		store := openTestAPIStore(t)
		blobs := &scanStreamBlobStore{}
		srv := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil, blobs)

		// Invalid ID -> 400
		for _, fn := range []func(http.ResponseWriter, *http.Request){srv.handleGetScan, srv.handleDeleteScan, srv.handleGetScanImage} {
			req := httptest.NewRequest(http.MethodGet, "/api/scans/bad", nil)
			req.SetPathValue("id", "../bad")
			rec := httptest.NewRecorder()
			fn(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("expected 400 for invalid id, got %d", rec.Code)
			}
		}

		// Nonexistent ID -> 404
		reqNF := httptest.NewRequest(http.MethodGet, "/api/scans/missing-id", nil)
		reqNF.SetPathValue("id", "missing-id")
		recNF := httptest.NewRecorder()
		srv.handleGetScan(recNF, reqNF)
		if recNF.Code != http.StatusNotFound {
			t.Fatalf("get missing = %d, want 404", recNF.Code)
		}

		// Happy path GET + DELETE
		sess := seedScanWithCandidates(t, store, "", nil)
		reqGet := httptest.NewRequest(http.MethodGet, "/api/scans/"+sess.ID, nil)
		reqGet.SetPathValue("id", sess.ID)
		recGet := httptest.NewRecorder()
		srv.handleGetScan(recGet, reqGet)
		if recGet.Code != http.StatusOK || !strings.Contains(recGet.Body.String(), sess.ID) {
			t.Fatalf("get scan = %d (%s), want 200", recGet.Code, recGet.Body.String())
		}

		reqDel := httptest.NewRequest(http.MethodDelete, "/api/scans/"+sess.ID, nil)
		reqDel.SetPathValue("id", sess.ID)
		recDel := httptest.NewRecorder()
		srv.handleDeleteScan(recDel, reqDel)
		if recDel.Code != http.StatusOK || !strings.Contains(recDel.Body.String(), sess.ID) {
			t.Fatalf("delete scan = %d (%s), want 200", recDel.Code, recDel.Body.String())
		}
		if len(blobs.deletedKeys) != 1 || blobs.deletedKeys[0] != blob.KindScans+"/scan.jpg" {
			t.Fatalf("expected blob delete scans/scan.jpg, got %v", blobs.deletedKeys)
		}

		// Second delete -> 404
		recDel2 := httptest.NewRecorder()
		srv.handleDeleteScan(recDel2, reqDel)
		if recDel2.Code != http.StatusNotFound {
			t.Fatalf("second delete = %d, want 404", recDel2.Code)
		}
	})

	t.Run("get scan image handles missing blob, StreamStore ETag/304, errors, and non-StreamStore fallback", func(t *testing.T) {
		store := openTestAPIStore(t)
		noImgSess, err := store.CreateScanSession(context.Background(), "", "image/png", 10, 10, "", "m")
		if err != nil {
			t.Fatalf("CreateScanSession: %v", err)
		}
		dotSess, err := store.CreateScanSession(context.Background(), "..", "image/png", 10, 10, "", "m")
		if err != nil {
			t.Fatalf("CreateScanSession: %v", err)
		}
		imgSess := seedScanWithCandidates(t, store, "", nil)
		pngData := makeTinyPNG(t)

		// Empty image path -> 404
		srvNil := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil)
		req := httptest.NewRequest(http.MethodGet, "/api/scans/"+noImgSess.ID+"/image", nil)
		req.SetPathValue("id", noImgSess.ID)
		rec := httptest.NewRecorder()
		srvNil.handleGetScanImage(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("empty image path = %d, want 404", rec.Code)
		}

		// Unsafe image path ".." -> 404
		ss := &scanStreamBlobStore{
			data:     pngData,
			statMeta: blob.BlobMeta{ContentType: "image/png", ETag: "abc123"},
			openMeta: blob.BlobMeta{}, // empty forces fallback to statMeta.ContentType
		}
		srvStream := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil, ss)
		reqDot := httptest.NewRequest(http.MethodGet, "/api/scans/"+dotSess.ID+"/image", nil)
		reqDot.SetPathValue("id", dotSess.ID)
		recDot := httptest.NewRecorder()
		srvStream.handleGetScanImage(recDot, reqDot)
		if recDot.Code != http.StatusNotFound {
			t.Fatalf("unsafe image path = %d, want 404", recDot.Code)
		}

		// StreamStore 200 OK with ETag + Cache-Control + Content-Type fallback
		reqImg := httptest.NewRequest(http.MethodGet, "/api/scans/"+imgSess.ID+"/image", nil)
		reqImg.SetPathValue("id", imgSess.ID)
		recImg := httptest.NewRecorder()
		srvStream.handleGetScanImage(recImg, reqImg)
		if recImg.Code != http.StatusOK {
			t.Fatalf("stream image = %d, want 200", recImg.Code)
		}
		if recImg.Header().Get("ETag") != `"abc123"` || recImg.Header().Get("Content-Type") != "image/png" {
			t.Fatalf("unexpected headers: %+v", recImg.Header())
		}
		if recImg.Header().Get("Cache-Control") != "private, max-age=86400" {
			t.Fatalf("unexpected Cache-Control: %q", recImg.Header().Get("Cache-Control"))
		}

		// StreamStore 304 Not Modified on matching If-None-Match
		req304 := httptest.NewRequest(http.MethodGet, "/api/scans/"+imgSess.ID+"/image", nil)
		req304.SetPathValue("id", imgSess.ID)
		req304.Header.Set("If-None-Match", `"abc123"`)
		rec304 := httptest.NewRecorder()
		srvStream.handleGetScanImage(rec304, req304)
		if rec304.Code != http.StatusNotModified {
			t.Fatalf("If-None-Match = %d, want 304", rec304.Code)
		}

		// StreamStore Stat error -> 404
		ss.statErr = errors.New("not found")
		recStatErr := httptest.NewRecorder()
		srvStream.handleGetScanImage(recStatErr, reqImg)
		if recStatErr.Code != http.StatusNotFound {
			t.Fatalf("stat error = %d, want 404", recStatErr.Code)
		}

		// StreamStore OpenReader error -> 404
		ss.statErr = nil
		ss.openErr = errors.New("open failed")
		recOpenErr := httptest.NewRecorder()
		srvStream.handleGetScanImage(recOpenErr, reqImg)
		if recOpenErr.Code != http.StatusNotFound {
			t.Fatalf("open error = %d, want 404", recOpenErr.Code)
		}

		// Non-StreamStore fallback -> 404 when missing, 200 when present
		ns := newNonStreamBlobStore()
		srvNS := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil, ns)
		recNSMiss := httptest.NewRecorder()
		srvNS.handleGetScanImage(recNSMiss, reqImg)
		if recNSMiss.Code != http.StatusNotFound {
			t.Fatalf("non-stream missing = %d, want 404", recNSMiss.Code)
		}
		if err := ns.Put(context.Background(), blob.KindScans, "scan.jpg", pngData, "image/png"); err != nil {
			t.Fatalf("ns.Put: %v", err)
		}
		recNSOK := httptest.NewRecorder()
		srvNS.handleGetScanImage(recNSOK, reqImg)
		if recNSOK.Code != http.StatusOK || recNSOK.Header().Get("Content-Type") != "image/png" {
			t.Fatalf("non-stream ok = %d ct=%q", recNSOK.Code, recNSOK.Header().Get("Content-Type"))
		}
	})
}

func TestHandleCandidateLifecycle(t *testing.T) {
	store := openTestAPIStore(t)
	loc, err := store.CreateLocation(context.Background(), "Living Room", "top", "")
	if err != nil {
		t.Fatalf("CreateLocation: %v", err)
	}
	sess := seedScanWithCandidates(t, store, loc.ID, []db.ScanCandidateInput{
		{Position: 1, Title: "Persepolis", Authors: "Marjane Satrapi", ItemType: "comic", Confidence: "high"},
	})
	candID := sess.Candidates[0].ID

	// Lookup with nil Enrich returns empty matches slice.
	srv := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil)

	// Invalid IDs on lookup / confirm / skip / reopen.
	for _, tc := range []struct {
		name string
		fn   func(http.ResponseWriter, *http.Request)
	}{
		{"lookup", srv.handleLookupCandidate},
		{"confirm", srv.handleConfirmCandidate},
		{"skip", srv.handleSkipCandidate},
		{"reopen", srv.handleReopenCandidate},
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/scans/x/candidates/y", nil)
		req.SetPathValue("id", sess.ID)
		req.SetPathValue("cid", "../bad")
		rec := httptest.NewRecorder()
		tc.fn(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s invalid cid = %d, want 400", tc.name, rec.Code)
		}
	}

	reqLookup := httptest.NewRequest(http.MethodGet, "/api/scans/"+sess.ID+"/candidates/"+candID+"/lookup", nil)
	reqLookup.SetPathValue("id", sess.ID)
	reqLookup.SetPathValue("cid", candID)
	recLookup := httptest.NewRecorder()
	srv.handleLookupCandidate(recLookup, reqLookup)
	if recLookup.Code != http.StatusOK || !strings.Contains(recLookup.Body.String(), `"matches":[]`) {
		t.Fatalf("lookup nil enrich = %d (%s)", recLookup.Code, recLookup.Body.String())
	}

	// Non-nil Enrich service backed by a local mock catalog server returns candidate matches offline.
	mockCatalog := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "volumes") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{{
					"volumeInfo": map[string]any{
						"title":   "Persepolis",
						"authors": []string{"Marjane Satrapi"},
					},
				}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"docs": []any{}})
	}))
	defer mockCatalog.Close()
	enr := enrich.NewService(store, t.TempDir(), "", "")
	enr.GoogleBooks.BaseURL = mockCatalog.URL
	enr.GoogleBooks.HTTPClient = mockCatalog.Client()
	enr.OpenLibrary.BaseURL = mockCatalog.URL
	enr.OpenLibrary.HTTPClient = mockCatalog.Client()
	enr.Wikipedia = &enrich.WikipediaClient{BaseURLTemplate: mockCatalog.URL + "/%s", HTTPClient: mockCatalog.Client()}
	enr.AppleBooks = nil
	enr.CoverClient = mockCatalog.Client()
	srv.Enrich = enr
	recLookup2 := httptest.NewRecorder()
	srv.handleLookupCandidate(recLookup2, reqLookup)
	if recLookup2.Code != http.StatusOK || !strings.Contains(recLookup2.Body.String(), "Persepolis") {
		t.Fatalf("lookup with enrich = %d (%s)", recLookup2.Code, recLookup2.Body.String())
	}
	srv.Enrich = nil

	// Lookup missing candidate -> 404
	reqLookupNF := httptest.NewRequest(http.MethodGet, "/api/scans/"+sess.ID+"/candidates/missing/lookup", nil)
	reqLookupNF.SetPathValue("id", sess.ID)
	reqLookupNF.SetPathValue("cid", "missing")
	recLookupNF := httptest.NewRecorder()
	srv.handleLookupCandidate(recLookupNF, reqLookupNF)
	if recLookupNF.Code != http.StatusNotFound {
		t.Fatalf("lookup missing = %d, want 404", recLookupNF.Code)
	}

	// Confirm validation failures: malformed JSON, bounds violation, missing scan/candidate.
	reqBadJSON := httptest.NewRequest(http.MethodPost, "/api/scans/"+sess.ID+"/candidates/"+candID+"/confirm", strings.NewReader(`{bad`))
	reqBadJSON.SetPathValue("id", sess.ID)
	reqBadJSON.SetPathValue("cid", candID)
	recBadJSON := httptest.NewRecorder()
	srv.handleConfirmCandidate(recBadJSON, reqBadJSON)
	if recBadJSON.Code != http.StatusBadRequest {
		t.Fatalf("confirm bad json = %d, want 400", recBadJSON.Code)
	}

	reqBadBounds := httptest.NewRequest(http.MethodPost, "/api/scans/"+sess.ID+"/candidates/"+candID+"/confirm", strings.NewReader(`{"title":"ok","cover_source_url":"ftp://example.com/a.jpg"}`))
	reqBadBounds.SetPathValue("id", sess.ID)
	reqBadBounds.SetPathValue("cid", candID)
	recBadBounds := httptest.NewRecorder()
	srv.handleConfirmCandidate(recBadBounds, reqBadBounds)
	if recBadBounds.Code != http.StatusBadRequest {
		t.Fatalf("confirm bad bounds = %d, want 400", recBadBounds.Code)
	}

	// Confirm happy path creates item with session default location and enrich_status=pending.
	reqConfirm := httptest.NewRequest(http.MethodPost, "/api/scans/"+sess.ID+"/candidates/"+candID+"/confirm", strings.NewReader(`{"title":"Persepolis"}`))
	reqConfirm.SetPathValue("id", sess.ID)
	reqConfirm.SetPathValue("cid", candID)
	recConfirm := httptest.NewRecorder()
	srv.handleConfirmCandidate(recConfirm, reqConfirm)
	if recConfirm.Code != http.StatusOK {
		t.Fatalf("confirm = %d, want 200 (%s)", recConfirm.Code, recConfirm.Body.String())
	}
	var confirmOut struct {
		Item    db.Item        `json:"item"`
		Session db.ScanSession `json:"session"`
	}
	if err := json.Unmarshal(recConfirm.Body.Bytes(), &confirmOut); err != nil {
		t.Fatalf("unmarshal confirm: %v", err)
	}
	if confirmOut.Item.LocationID != loc.ID || confirmOut.Item.EnrichStatus != "pending" {
		t.Fatalf("unexpected confirmed item: %+v", confirmOut.Item)
	}

	// Re-confirming updates the same item and sets enrich_status=manual when both summary and cover_source_url are supplied.
	reqReconfirm := httptest.NewRequest(http.MethodPost, "/api/scans/"+sess.ID+"/candidates/"+candID+"/confirm", strings.NewReader(`{"title":"Persepolis Complete","summary":"Memoir","cover_source_url":"https://example.com/cover.jpg"}`))
	reqReconfirm.SetPathValue("id", sess.ID)
	reqReconfirm.SetPathValue("cid", candID)
	recReconfirm := httptest.NewRecorder()
	srv.handleConfirmCandidate(recReconfirm, reqReconfirm)
	if recReconfirm.Code != http.StatusOK {
		t.Fatalf("reconfirm = %d, want 200 (%s)", recReconfirm.Code, recReconfirm.Body.String())
	}
	var reconfirmOut struct {
		Item db.Item `json:"item"`
	}
	if err := json.Unmarshal(recReconfirm.Body.Bytes(), &reconfirmOut); err != nil {
		t.Fatalf("unmarshal reconfirm: %v", err)
	}
	if reconfirmOut.Item.ID != confirmOut.Item.ID || reconfirmOut.Item.Title != "Persepolis Complete" || reconfirmOut.Item.EnrichStatus != "manual" {
		t.Fatalf("unexpected reconfirmed item: %+v", reconfirmOut.Item)
	}

	// Skip and reopen candidate transitions.
	reqSkip := httptest.NewRequest(http.MethodPost, "/api/scans/"+sess.ID+"/candidates/"+candID+"/skip", nil)
	reqSkip.SetPathValue("id", sess.ID)
	reqSkip.SetPathValue("cid", candID)
	recSkip := httptest.NewRecorder()
	srv.handleSkipCandidate(recSkip, reqSkip)
	if recSkip.Code != http.StatusOK || !strings.Contains(recSkip.Body.String(), `"status":"skipped"`) {
		t.Fatalf("skip = %d (%s)", recSkip.Code, recSkip.Body.String())
	}

	reqReopen := httptest.NewRequest(http.MethodPost, "/api/scans/"+sess.ID+"/candidates/"+candID+"/reopen", nil)
	reqReopen.SetPathValue("id", sess.ID)
	reqReopen.SetPathValue("cid", candID)
	recReopen := httptest.NewRecorder()
	srv.handleReopenCandidate(recReopen, reqReopen)
	if recReopen.Code != http.StatusOK || !strings.Contains(recReopen.Body.String(), `"status":"pending"`) {
		t.Fatalf("reopen = %d (%s)", recReopen.Code, recReopen.Body.String())
	}
}

func TestHandleConfirmBatchAndSkipBatch(t *testing.T) {
	t.Run("confirm batch validates inputs and uses non-BatchScanStore fallback cleanly", func(t *testing.T) {
		base := openTestAPIStore(t)
		sess := seedScanWithCandidates(t, base, "", []db.ScanCandidateInput{
			{Position: 1, Title: "High Book", ISBN: "0123456789", Confidence: "high"},
			{Position: 2, Title: "Med Book", ISBN: "9780123456789", Confidence: "medium"},
			{Position: 3, Title: "Low Book", Confidence: "low"},
			{Position: 4, Title: "   ", Confidence: "high"},
		})

		tooManyLabels := make([]string, maxItemLabels+1)
		for i := range tooManyLabels {
			tooManyLabels[i] = "lbl"
		}
		badPayloads := []string{
			`{bad`,
			`{"label_ids":["../bad"]}`,
			`{"location_id":"../bad"}`,
			`{"candidate_ids":["../bad"]}`,
			`{"min_confidence":"invalid"}`,
		}
		rawTooManyLabels, _ := json.Marshal(map[string]any{"label_ids": tooManyLabels})
		badPayloads = append(badPayloads, string(rawTooManyLabels))

		srv := NewServer(config.Config{AuthMode: "none"}, &nonBatchScanStore{Store: base, confirmErrOnce: sess.Candidates[1].ID}, nil, nil, nil)
		for _, p := range badPayloads {
			req := httptest.NewRequest(http.MethodPost, "/api/scans/"+sess.ID+"/confirm-batch", strings.NewReader(p))
			req.SetPathValue("id", sess.ID)
			rec := httptest.NewRecorder()
			srv.handleConfirmBatch(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("payload %q got %d, want 400", p, rec.Code)
			}
		}

		// Invalid scan id -> 400
		reqBadID := httptest.NewRequest(http.MethodPost, "/api/scans/bad/confirm-batch", strings.NewReader(`{}`))
		reqBadID.SetPathValue("id", "../bad")
		recBadID := httptest.NewRecorder()
		srv.handleConfirmBatch(recBadID, reqBadID)
		if recBadID.Code != http.StatusBadRequest {
			t.Fatalf("bad scan id = %d, want 400", recBadID.Code)
		}

		// min_confidence=medium confirms High Book, skips Low Book and blank title, rolls back failed Med Book.
		req := httptest.NewRequest(http.MethodPost, "/api/scans/"+sess.ID+"/confirm-batch", strings.NewReader(`{"min_confidence":"medium","skip_duplicates":false}`))
		req.SetPathValue("id", sess.ID)
		rec := httptest.NewRecorder()
		srv.handleConfirmBatch(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("confirm batch fallback = %d, want 200 (%s)", rec.Code, rec.Body.String())
		}
		var out struct {
			ConfirmedCount int       `json:"confirmed_count"`
			Items          []db.Item `json:"items"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if out.ConfirmedCount != 1 || out.Items[0].ISBN10 != "0123456789" {
			t.Fatalf("unexpected fallback result: %+v", out)
		}
		// Ensure rolled-back Med Book item was deleted.
		items, _, err := base.ListItems(context.Background(), db.ItemFilter{Limit: 20})
		if err != nil || len(items) != 1 {
			t.Fatalf("expected only 1 persisted item after rollback, got %d (err=%v)", len(items), err)
		}
	})

	t.Run("skip batch validates inputs and skips targeted or all pending candidates", func(t *testing.T) {
		store := openTestAPIStore(t)
		sess := seedScanWithCandidates(t, store, "", []db.ScanCandidateInput{
			{Position: 1, Title: "C1", Confidence: "high"},
			{Position: 2, Title: "C2", Confidence: "high"},
		})
		srv := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil)

		tooMany := make([]string, maxBatchCandidateIDs+1)
		for i := range tooMany {
			tooMany[i] = "c" + strconv.Itoa(i)
		}
		rawTooMany, _ := json.Marshal(map[string]any{"candidate_ids": tooMany})
		for _, p := range []string{`{bad`, `{"candidate_ids":["../bad"]}`, string(rawTooMany)} {
			req := httptest.NewRequest(http.MethodPost, "/api/scans/"+sess.ID+"/skip-batch", strings.NewReader(p))
			req.SetPathValue("id", sess.ID)
			rec := httptest.NewRecorder()
			srv.handleSkipBatch(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("skip-batch payload got %d, want 400", rec.Code)
			}
		}

		// Target only first candidate (ignoring empty whitespace entry).
		body1, _ := json.Marshal(map[string]any{"candidate_ids": []string{"  ", sess.Candidates[0].ID}})
		req1 := httptest.NewRequest(http.MethodPost, "/api/scans/"+sess.ID+"/skip-batch", bytes.NewReader(body1))
		req1.SetPathValue("id", sess.ID)
		rec1 := httptest.NewRecorder()
		srv.handleSkipBatch(rec1, req1)
		if rec1.Code != http.StatusOK {
			t.Fatalf("skip-batch targeted = %d, want 200", rec1.Code)
		}
		after1, err := store.GetScanSession(context.Background(), sess.ID)
		if err != nil {
			t.Fatalf("GetScanSession: %v", err)
		}
		if after1.Candidates[0].Status != "skipped" || after1.Candidates[1].Status != "pending" {
			t.Fatalf("unexpected statuses after targeted skip: %s, %s", after1.Candidates[0].Status, after1.Candidates[1].Status)
		}

		// Empty candidate_ids skips remaining pending candidates.
		req2 := httptest.NewRequest(http.MethodPost, "/api/scans/"+sess.ID+"/skip-batch", strings.NewReader(`{}`))
		req2.SetPathValue("id", sess.ID)
		rec2 := httptest.NewRecorder()
		srv.handleSkipBatch(rec2, req2)
		if rec2.Code != http.StatusOK {
			t.Fatalf("skip-batch all = %d, want 200", rec2.Code)
		}
		after2, err := store.GetScanSession(context.Background(), sess.ID)
		if err != nil {
			t.Fatalf("GetScanSession: %v", err)
		}
		if after2.Candidates[1].Status != "skipped" {
			t.Fatalf("expected second candidate skipped, got %s", after2.Candidates[1].Status)
		}
	})
}

func TestHandleAddScanCandidate(t *testing.T) {
	store := openTestAPIStore(t)
	sess := seedScanWithCandidates(t, store, "", nil)
	srv := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil)

	// Invalid scan ID -> 400
	reqBadID := httptest.NewRequest(http.MethodPost, "/api/scans/bad/candidates", strings.NewReader(`{"title":"ok"}`))
	reqBadID.SetPathValue("id", "../bad")
	recBadID := httptest.NewRecorder()
	srv.handleAddScanCandidate(recBadID, reqBadID)
	if recBadID.Code != http.StatusBadRequest {
		t.Fatalf("bad id = %d, want 400", recBadID.Code)
	}

	// Nonexistent scan -> 404
	reqNF := httptest.NewRequest(http.MethodPost, "/api/scans/missing/candidates", strings.NewReader(`{"title":"ok"}`))
	reqNF.SetPathValue("id", "missing")
	recNF := httptest.NewRecorder()
	srv.handleAddScanCandidate(recNF, reqNF)
	if recNF.Code != http.StatusNotFound {
		t.Fatalf("missing scan = %d, want 404", recNF.Code)
	}

	badPayloads := []string{
		`{bad`,
		`{"title":"   "}`,
		`{"title":"` + strings.Repeat("a", maxItemTitleLen+1) + `"}`,
		`{"title":"ok","series_name":"` + strings.Repeat("s", 301) + `"}`,
		`{"title":"ok","volume_number":"` + strings.Repeat("1", maxItemShortFieldLen+1) + `"}`,
		`{"title":"ok","authors":"` + strings.Repeat("a", maxItemTextLen+1) + `"}`,
		`{"title":"ok","publisher":"` + strings.Repeat("p", 301) + `"}`,
		`{"title":"ok","item_type":"` + strings.Repeat("t", maxItemShortFieldLen+1) + `"}`,
		`{"title":"ok","language":"` + strings.Repeat("e", maxItemCodeLen+1) + `"}`,
		`{"title":"ok","isbn":"` + strings.Repeat("9", maxItemCodeLen+1) + `"}`,
		`{"title":"ok","box_2d":[-1,0,10,10]}`,
		`{"title":"ok","box_2d":[0,0,1001,10]}`,
		`{"title":"ok","box_2d":[200,0,100,10]}`,
		`{"title":"ok","box_2d":[0,200,10,100]}`,
	}
	for _, p := range badPayloads {
		req := httptest.NewRequest(http.MethodPost, "/api/scans/"+sess.ID+"/candidates", strings.NewReader(p))
		req.SetPathValue("id", sess.ID)
		rec := httptest.NewRecorder()
		srv.handleAddScanCandidate(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("payload %q got %d, want 400", p[:min(len(p), 40)], rec.Code)
		}
	}

	// Happy path -> 201
	reqOK := httptest.NewRequest(http.MethodPost, "/api/scans/"+sess.ID+"/candidates", strings.NewReader(`{"title":"Maus","authors":"Art Spiegelman","box_2d":[10,20,300,150]}`))
	reqOK.SetPathValue("id", sess.ID)
	recOK := httptest.NewRecorder()
	srv.handleAddScanCandidate(recOK, reqOK)
	if recOK.Code != http.StatusCreated {
		t.Fatalf("add candidate = %d, want 201 (%s)", recOK.Code, recOK.Body.String())
	}
	var out struct {
		Candidate db.ScanCandidate `json:"candidate"`
		Session   db.ScanSession   `json:"session"`
	}
	if err := json.Unmarshal(recOK.Body.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out.Candidate.Title != "Maus" || out.Candidate.BoxYMax != 300 || len(out.Session.Candidates) != 1 {
		t.Fatalf("unexpected add candidate response: %+v", out)
	}
}

func TestScansUnauthAndCSRFForbiddenPaths(t *testing.T) {
	store := openTestAPIStore(t)
	srv := NewServer(config.Config{
		DataDir:           t.TempDir(),
		AuthMode:          "firebase",
		FirebaseProjectID: "test-proj-scans",
		PublicBaseURL:     "https://shelfbox.example.com",
		SessionSecret:     "test-secret-01234567890123456789abcdef",
		MaxUploadMB:       5,
	}, store, &scanTestAnalyzer{}, nil, nil, blob.NewLocalStore(t.TempDir()))
	h := srv.Handler()

	// Unauthenticated GET endpoints -> 401
	for _, target := range []string{"/api/scans", "/api/scans/some-id", "/api/scans/some-id/image"} {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("GET %s without auth = %d, want 401", target, rec.Code)
		}
	}

	// Unauthenticated POST with trusted Origin -> 401
	reqUnauthPost := newMultipartScanReq(t, "/api/scans", "image", "s.png", makeTinyPNG(t), nil)
	reqUnauthPost.Header.Set("Origin", "https://shelfbox.example.com")
	recUnauthPost := httptest.NewRecorder()
	h.ServeHTTP(recUnauthPost, reqUnauthPost)
	if recUnauthPost.Code != http.StatusUnauthorized {
		t.Fatalf("POST /api/scans without auth = %d, want 401", recUnauthPost.Code)
	}

	// Mint a valid session cookie so CSRF checks run after authentication middleware.
	cookieRec := httptest.NewRecorder()
	cookieReq := httptest.NewRequest(http.MethodPost, "https://shelfbox.example.com/api/auth/session", nil)
	if err := srv.Auth.SetSessionCookie(cookieRec, cookieReq, auth.User{
		UID:           "csrf-test-uid",
		Email:         "reader@example.com",
		EmailVerified: true,
		AuthTime:      time.Now().Unix(),
	}); err != nil {
		t.Fatalf("SetSessionCookie: %v", err)
	}
	cookies := cookieRec.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("expected session cookie")
	}

	// Authenticated cookie mutating scan requests with untrusted Origin -> 403 CSRF_ORIGIN_REJECTED
	for _, tc := range []struct {
		method string
		target string
	}{
		{http.MethodPost, "/api/scans"},
		{http.MethodDelete, "/api/scans/some-id"},
		{http.MethodPost, "/api/scans/some-id/confirm-batch"},
	} {
		req := httptest.NewRequest(tc.method, tc.target, nil)
		req.Header.Set("Origin", "https://evil.example.net")
		req.AddCookie(cookies[0])
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "CSRF_ORIGIN_REJECTED") {
			t.Fatalf("%s %s untrusted origin = %d (%s), want 403 CSRF_ORIGIN_REJECTED", tc.method, tc.target, rec.Code, rec.Body.String())
		}
	}

	// Same authenticated cookie with trusted Origin passes auth + CSRF and reaches the handler (404 missing scan).
	reqTrusted := httptest.NewRequest(http.MethodDelete, "/api/scans/missing-scan", nil)
	reqTrusted.Header.Set("Origin", "https://shelfbox.example.com")
	reqTrusted.AddCookie(cookies[0])
	recTrusted := httptest.NewRecorder()
	h.ServeHTTP(recTrusted, reqTrusted)
	if recTrusted.Code != http.StatusNotFound {
		t.Fatalf("trusted origin DELETE missing scan = %d (%s), want 404", recTrusted.Code, recTrusted.Body.String())
	}
}

func TestScanPureHelpers(t *testing.T) {
	t.Run("meetsConfidence", func(t *testing.T) {
		if !meetsConfidence("high", "high") || meetsConfidence("medium", "high") {
			t.Fatal("high threshold mismatch")
		}
		if !meetsConfidence("high", "medium") || !meetsConfidence("medium", "medium") || meetsConfidence("low", "medium") {
			t.Fatal("medium threshold mismatch")
		}
		if !meetsConfidence("", "all") || !meetsConfidence("low", "all") {
			t.Fatal("all threshold mismatch")
		}
	})

	t.Run("isValidBox2D and clampBox2D", func(t *testing.T) {
		if !isValidBox2D([4]int{0, 0, 1000, 1000}) {
			t.Fatal("expected full bounds valid")
		}
		for _, bad := range [][4]int{{-1, 0, 10, 10}, {0, -1, 10, 10}, {0, 0, 1001, 10}, {0, 0, 10, 1001}, {20, 0, 10, 10}, {0, 20, 10, 10}} {
			if isValidBox2D(bad) {
				t.Fatalf("expected invalid box %v", bad)
			}
		}
		if got := clampBox2D([4]int{1200, -50, -10, 500}); got != [4]int{0, 0, 1000, 500} {
			t.Fatalf("clampBox2D = %v, want [0 0 1000 500]", got)
		}
	})

	t.Run("imageExtForMime", func(t *testing.T) {
		cases := map[string]string{
			"image/jpeg": ".jpg",
			"image/png":  ".png",
			"image/webp": ".webp",
			"image/gif":  ".gif",
			" IMAGE/PNG": ".png",
			"text/plain": "",
			"":           "",
		}
		for mime, want := range cases {
			if got := imageExtForMime(mime); got != want {
				t.Fatalf("imageExtForMime(%q) = %q, want %q", mime, got, want)
			}
		}
	})

	t.Run("lookupRecentScan expires stale entry", func(t *testing.T) {
		srv := &Server{
			recentScans: map[string]recentScanEntry{
				"expired": {SessionID: "s-old", ExpiresAt: time.Now().Add(-time.Minute)},
				"fresh":   {SessionID: "s-new", ExpiresAt: time.Now().Add(time.Minute)},
			},
		}
		if got := srv.lookupRecentScan("expired"); got != "" {
			t.Fatalf("expected expired entry evicted, got %q", got)
		}
		if got := srv.lookupRecentScan("fresh"); got != "s-new" {
			t.Fatalf("expected fresh entry s-new, got %q", got)
		}
		if got := srv.lookupRecentScan("missing"); got != "" {
			t.Fatalf("expected empty for missing key, got %q", got)
		}
	})
}

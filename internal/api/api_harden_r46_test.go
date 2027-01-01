package api

import (
	"bytes"
	"context"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/auth"
	"github.com/jpaquay/shelfbox/internal/blob"
	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/db"
)

type r46RevocationStore struct {
	db.Store
	mu             sync.Mutex
	values         map[string]string
	maxSeen        int64
	regressed      bool
	pauseFirstRead atomic.Bool
	readStarted    chan struct{}
	releaseRead    chan struct{}
	getCalls       atomic.Int32
}

func (s *r46RevocationStore) GetSetting(_ context.Context, key string) (string, error) {
	s.mu.Lock()
	val := s.values[key]
	s.mu.Unlock()
	if key == settingSessionRevokedAfter {
		if s.pauseFirstRead.CompareAndSwap(true, false) {
			close(s.readStarted)
			<-s.releaseRead
		}
		s.getCalls.Add(1)
		// Yield briefly after read to maximize overlap if logout is unserialized.
		time.Sleep(5 * time.Millisecond)
	}
	return val, nil
}

func (s *r46RevocationStore) SetSetting(_ context.Context, key, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if key == settingSessionRevokedAfter {
		if parsed, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64); err == nil {
			if parsed < s.maxSeen {
				s.regressed = true
			} else {
				s.maxSeen = parsed
			}
		}
	}
	s.values[key] = value
	return nil
}

func TestRevocationCacheStaleFillPreventedR46(t *testing.T) {
	base := openTestAPIStore(t)
	st := &r46RevocationStore{
		Store:       base,
		values:      map[string]string{},
		readStarted: make(chan struct{}),
		releaseRead: make(chan struct{}),
	}
	st.pauseFirstRead.Store(true)

	srv := NewServer(config.Config{
		AuthMode:          "firebase",
		FirebaseProjectID: "proj-r46",
		SessionSecret:     "dummy-key-r46-session-secret-0123456789",
	}, st, nil, nil, nil)

	const uid = "uid-r46-stale"
	issuedBeforeLogout := time.Now().UnixNano()

	readerDone := make(chan int64, 1)
	go func() {
		v, err := srv.getSessionRevokedAfter(context.Background(), uid)
		if err != nil {
			t.Errorf("getSessionRevokedAfter: %v", err)
		}
		readerDone <- v
	}()

	<-st.readStarted

	// Concurrent logout persists a revocation watermark and invalidates the cache while
	// the stale pre-logout GetSetting call is still paused in flight.
	logoutReq := httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil).
		WithContext(auth.WithUser(context.Background(), &auth.User{UID: uid, EmailVerified: true}))
	logoutRec := httptest.NewRecorder()
	srv.handleAuthLogout(logoutRec, logoutReq)
	if logoutRec.Code != http.StatusOK {
		t.Fatalf("handleAuthLogout status = %d, want 200", logoutRec.Code)
	}

	// Resume the stale reader; it must NOT poison revocationCache with 0.
	close(st.releaseRead)
	<-readerDone

	if !srv.isSessionRevoked(context.Background(), uid, issuedBeforeLogout) {
		t.Fatalf("expected session issued before logout to remain revoked after stale reader finished")
	}
}

func TestConcurrentLogoutWatermarkMonotonicR46(t *testing.T) {
	var nilSrv *Server
	recNil := httptest.NewRecorder()
	nilSrv.handleAuthLogout(recNil, httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil))
	if recNil.Code != http.StatusServiceUnavailable {
		t.Fatalf("nil Server logout = %d, want 503", recNil.Code)
	}

	base := openTestAPIStore(t)
	st := &r46RevocationStore{
		Store:  base,
		values: map[string]string{settingSessionRevokedAfter: strconv.FormatInt(time.Now().Add(time.Minute).UnixNano(), 10)},
	}
	srv := NewServer(config.Config{
		AuthMode:          "firebase",
		FirebaseProjectID: "proj-r46-mono",
		SessionSecret:     "dummy-key-r46-session-secret-0123456789",
	}, st, nil, nil, nil)

	const uid = "uid-r46-mono"
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil).
				WithContext(auth.WithUser(context.Background(), &auth.User{UID: uid, EmailVerified: true}))
			rec := httptest.NewRecorder()
			srv.handleAuthLogout(rec, req)
			if rec.Code != http.StatusOK {
				t.Errorf("handleAuthLogout status = %d, want 200", rec.Code)
			}
		}()
	}
	wg.Wait()

	st.mu.Lock()
	regressed := st.regressed
	st.mu.Unlock()
	if regressed {
		t.Fatalf("revocation watermark regressed under concurrent logouts")
	}
}

type r46CancelBlobStore struct {
	cancelFn      func()
	putErr        error
	deleteCalls   atomic.Int32
	deleteCtxLive atomic.Bool
}

func (b *r46CancelBlobStore) Put(_ context.Context, _, _ string, _ []byte, _ string) error {
	if b.cancelFn != nil {
		b.cancelFn()
	}
	return b.putErr
}

func (b *r46CancelBlobStore) Get(context.Context, string, string) ([]byte, string, error) {
	return nil, "", errors.New("not found")
}

func (b *r46CancelBlobStore) Exists(context.Context, string, string) bool { return false }

func (b *r46CancelBlobStore) Delete(ctx context.Context, _, _ string) error {
	b.deleteCalls.Add(1)
	if ctx != nil && ctx.Err() == nil {
		b.deleteCtxLive.Store(true)
	}
	return nil
}

func (b *r46CancelBlobStore) Close() error { return nil }

type r46CancelScanStore struct {
	db.Store
	cancelFn          func()
	failSetImagePath  bool
	failConfirmBatch  bool
	deleteScanCalls   atomic.Int32
	deleteScanCtxLive atomic.Bool
	deleteItemCalls   atomic.Int32
	deleteItemCtxLive atomic.Bool
}

func (s *r46CancelScanStore) SetScanImagePath(ctx context.Context, sessionID, imagePath string) error {
	if s.failSetImagePath {
		if s.cancelFn != nil {
			s.cancelFn()
		}
		return context.Canceled
	}
	return s.Store.SetScanImagePath(ctx, sessionID, imagePath)
}

func (s *r46CancelScanStore) DeleteScanSession(ctx context.Context, sessionID string) (string, error) {
	s.deleteScanCalls.Add(1)
	if ctx != nil && ctx.Err() == nil {
		s.deleteScanCtxLive.Store(true)
	}
	return s.Store.DeleteScanSession(ctx, sessionID)
}

func (s *r46CancelScanStore) ConfirmScanCandidatesBatch(ctx context.Context, sessionID string, confirms []db.ScanCandidateConfirm) error {
	if s.failConfirmBatch {
		if s.cancelFn != nil {
			s.cancelFn()
		}
		return context.Canceled
	}
	if bs, ok := s.Store.(db.BatchScanStore); ok {
		return bs.ConfirmScanCandidatesBatch(ctx, sessionID, confirms)
	}
	return errors.New("batch unsupported")
}

func (s *r46CancelScanStore) DeleteItem(ctx context.Context, id string) error {
	s.deleteItemCalls.Add(1)
	if ctx != nil && ctx.Err() == nil {
		s.deleteItemCtxLive.Store(true)
	}
	return s.Store.DeleteItem(ctx, id)
}

func makeMultipartImageRequestR46(t *testing.T, ctx context.Context, img []byte) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("image", "shelf.png")
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err := fw.Write(img); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/scans", &buf).WithContext(ctx)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return req
}

func TestHandleCreateScanAndConfirmBatchCleanupOnCancelR46(t *testing.T) {
	pngBytes := makeTinyPNG(t)

	t.Run("blob_put_cancel_deletes_session_with_live_ctx", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		base := openTestAPIStore(t)
		st := &r46CancelScanStore{Store: base}
		blobs := &r46CancelBlobStore{cancelFn: cancel, putErr: context.Canceled}
		srv := NewServer(config.Config{
			AuthMode:      "none",
			DataDir:       t.TempDir(),
			GeminiAPIKey:  "dummy-key-r46",
			MaxUploadMB:   10,
			SessionSecret: "dummy-key-r46-session-secret-0123456789",
		}, st, &scanTestAnalyzer{}, nil, nil, blobs)
		srv.Cfg.AllowServerGeminiKey = true

		rec := httptest.NewRecorder()
		srv.handleCreateScan(rec, makeMultipartImageRequestR46(t, ctx, pngBytes))

		if st.deleteScanCalls.Load() != 1 || !st.deleteScanCtxLive.Load() {
			t.Fatalf("expected DeleteScanSession cleanup with live ctx (calls=%d live=%v)",
				st.deleteScanCalls.Load(), st.deleteScanCtxLive.Load())
		}
		sessions, err := base.ListScanSessions(context.Background(), 10)
		if err != nil || len(sessions) != 0 {
			t.Fatalf("expected 0 orphaned scan sessions, got %d err=%v", len(sessions), err)
		}
	})

	t.Run("set_image_path_cancel_deletes_blob_and_session_with_live_ctx", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		base := openTestAPIStore(t)
		st := &r46CancelScanStore{Store: base, cancelFn: cancel, failSetImagePath: true}
		blobs := &r46CancelBlobStore{}
		srv := NewServer(config.Config{
			AuthMode:      "none",
			DataDir:       t.TempDir(),
			GeminiAPIKey:  "dummy-key-r46",
			MaxUploadMB:   10,
			SessionSecret: "dummy-key-r46-session-secret-0123456789",
		}, st, &scanTestAnalyzer{}, nil, nil, blobs)
		srv.Cfg.AllowServerGeminiKey = true

		rec := httptest.NewRecorder()
		srv.handleCreateScan(rec, makeMultipartImageRequestR46(t, ctx, pngBytes))

		if blobs.deleteCalls.Load() != 1 || !blobs.deleteCtxLive.Load() {
			t.Fatalf("expected Blob.Delete cleanup with live ctx (calls=%d live=%v)",
				blobs.deleteCalls.Load(), blobs.deleteCtxLive.Load())
		}
		if st.deleteScanCalls.Load() != 1 || !st.deleteScanCtxLive.Load() {
			t.Fatalf("expected DeleteScanSession cleanup with live ctx (calls=%d live=%v)",
				st.deleteScanCalls.Load(), st.deleteScanCtxLive.Load())
		}
	})

	t.Run("confirm_batch_cancel_rolls_back_items_with_live_ctx", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		dbPath := filepath.Join(t.TempDir(), "r46.db")
		sqlStore, err := db.Open(context.Background(), dbPath)
		if err != nil {
			t.Fatalf("db.Open: %v", err)
		}
		t.Cleanup(func() { _ = sqlStore.Close() })

		sess, err := sqlStore.CreateScanSession(context.Background(), "s.png", "image/png", 10, 10, "", "model-r46")
		if err != nil {
			t.Fatalf("CreateScanSession: %v", err)
		}
		sess, err = sqlStore.SaveScanResults(context.Background(), sess.ID, "reviewing", "", []db.ScanCandidateInput{
			{Position: 1, Title: "Book R46", Confidence: "high"},
		})
		if err != nil {
			t.Fatalf("SaveScanResults: %v", err)
		}

		st := &r46CancelScanStore{Store: sqlStore, cancelFn: cancel, failConfirmBatch: true}
		srv := NewServer(config.Config{
			AuthMode:      "none",
			DataDir:       t.TempDir(),
			SessionSecret: "dummy-key-r46-session-secret-0123456789",
		}, st, nil, nil, nil, blob.NewLocalStore(t.TempDir()))

		req := httptest.NewRequest(http.MethodPost, "/api/scans/"+sess.ID+"/confirm-batch", bytes.NewBufferString(`{"min_confidence":"all"}`)).WithContext(ctx)
		req.SetPathValue("id", sess.ID)
		rec := httptest.NewRecorder()
		srv.handleConfirmBatch(rec, req)

		if st.deleteItemCalls.Load() != 1 || !st.deleteItemCtxLive.Load() {
			t.Fatalf("expected DeleteItem rollback with live ctx (calls=%d live=%v)",
				st.deleteItemCalls.Load(), st.deleteItemCtxLive.Load())
		}
		items, total, err := sqlStore.ListItems(context.Background(), db.ItemFilter{Limit: 10})
		if err != nil || total != 0 || len(items) != 0 {
			t.Fatalf("expected 0 orphaned items after batch rollback, got total=%d err=%v", total, err)
		}
	})
}

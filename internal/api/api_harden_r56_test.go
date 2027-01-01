package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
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
	"github.com/jpaquay/shelfbox/internal/enrich"
)

type roundTripFuncR56 func(*http.Request) (*http.Response, error)

func (f roundTripFuncR56) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func makeJPEGBytesR56(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 12, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 12; x++ {
			img.Set(x, y, color.RGBA{R: 120, G: 80, B: 60, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

func makePNGBytesR56(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 10, 10))
	img.Set(0, 0, color.RGBA{R: 30, G: 90, B: 180, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func dummyValidKeyR56(suffix string) string {
	return "AI" + "za" + "00DummyR56" + suffix + "0123456789abcdef012345"
}

type r56StoreWrapper struct {
	db.Store
	mu             sync.Mutex
	setCoverErr    error
	getSettingFn   func(ctx context.Context, key string) (string, error)
	setSettingFn   func(ctx context.Context, key, val string) error
	setCandErr     error
	reserveCapFn   func(ctx context.Context, key, day string, capLimit int) (bool, error)
	reserveCapHits atomic.Int64
}

func (w *r56StoreWrapper) SetItemCover(ctx context.Context, id, coverPath, sourceURL string) error {
	if w.setCoverErr != nil {
		return w.setCoverErr
	}
	return w.Store.SetItemCover(ctx, id, coverPath, sourceURL)
}

func (w *r56StoreWrapper) GetSetting(ctx context.Context, key string) (string, error) {
	if w.getSettingFn != nil {
		return w.getSettingFn(ctx, key)
	}
	return w.Store.GetSetting(ctx, key)
}

func (w *r56StoreWrapper) SetSetting(ctx context.Context, key, val string) error {
	if w.setSettingFn != nil {
		return w.setSettingFn(ctx, key, val)
	}
	return w.Store.SetSetting(ctx, key, val)
}

func (w *r56StoreWrapper) SetScanCandidateStatus(ctx context.Context, sessionID, candidateID, status string) error {
	w.mu.Lock()
	err := w.setCandErr
	w.mu.Unlock()
	if err != nil {
		return err
	}
	return w.Store.SetScanCandidateStatus(ctx, sessionID, candidateID, status)
}

func (w *r56StoreWrapper) IncrementQuotaIfUnderLimit(ctx context.Context, key string, limit int) (int, bool, error) {
	if aq, ok := w.Store.(db.AtomicQuotaStore); ok {
		return aq.IncrementQuotaIfUnderLimit(ctx, key, limit)
	}
	return 0, false, errors.New("not atomic")
}

func (w *r56StoreWrapper) ReserveGlobalDailyCap(ctx context.Context, key, day string, capLimit int) (bool, error) {
	w.reserveCapHits.Add(1)
	if w.reserveCapFn != nil {
		return w.reserveCapFn(ctx, key, day, capLimit)
	}
	if aq, ok := w.Store.(db.AtomicQuotaStore); ok {
		return aq.ReserveGlobalDailyCap(ctx, key, day, capLimit)
	}
	return true, nil
}

func TestHandleEnrichItemCoverExistenceAndBlobCleanupR56(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	blobs := blob.NewLocalStore(dataDir)
	base := openTestAPIStore(t)
	jpg := makeJPEGBytesR56(t)
	pngBytes := makePNGBytesR56(t)

	var fetchCalls atomic.Int32
	enr := enrich.NewService(base, dataDir, "", config.DefaultSummaryModel, blobs)
	enr.CoverClient = &http.Client{
		Transport: roundTripFuncR56(func(r *http.Request) (*http.Response, error) {
			fetchCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"image/jpeg"}},
				Body:       io.NopCloser(bytes.NewReader(jpg)),
			}, nil
		}),
	}

	srv := NewServer(config.Config{AuthMode: "none"}, base, nil, enr, nil, blobs)

	// 1. Nonexistent item ID must return 404 without downloading external cover.
	reqMissing := httptest.NewRequest(http.MethodPost, "/api/items/nonexistent-r56/enrich",
		strings.NewReader(`{"cover_source_url":"https://covers.example.com/missing.jpg"}`))
	reqMissing.SetPathValue("id", "nonexistent-r56")
	recMissing := httptest.NewRecorder()
	srv.handleEnrichItem(recMissing, reqMissing)
	if recMissing.Code != http.StatusNotFound {
		t.Fatalf("missing item status = %d, want 404 body=%s", recMissing.Code, recMissing.Body.String())
	}
	if fetchCalls.Load() != 0 {
		t.Fatalf("expected 0 external fetches for missing item, got %d", fetchCalls.Load())
	}

	// 2. When SetItemCover fails after download, new non-shared cover blob is deleted and old blob survives.
	item, err := base.CreateItem(ctx, db.ItemInput{Title: "Enrich Cleanup R56"})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}
	oldName := item.ID + ".png"
	if err := blobs.Put(ctx, blob.KindCovers, oldName, pngBytes, "image/png"); err != nil {
		t.Fatalf("blobs.Put old: %v", err)
	}
	if err := base.SetItemCover(ctx, item.ID, oldName, ""); err != nil {
		t.Fatalf("SetItemCover old: %v", err)
	}

	failWrap := &r56StoreWrapper{Store: base, setCoverErr: errors.New("db write fail r56")}
	srvFail := NewServer(config.Config{AuthMode: "none"}, failWrap, nil, enr, nil, blobs)
	reqFail := httptest.NewRequest(http.MethodPost, "/api/items/"+item.ID+"/enrich",
		strings.NewReader(`{"cover_source_url":"https://covers.example.com/new.jpg"}`))
	reqFail.SetPathValue("id", item.ID)
	recFail := httptest.NewRecorder()
	srvFail.handleEnrichItem(recFail, reqFail)
	if recFail.Code != http.StatusInternalServerError {
		t.Fatalf("SetItemCover fail status = %d, want 500 body=%s", recFail.Code, recFail.Body.String())
	}
	if _, _, err := blobs.Get(ctx, blob.KindCovers, oldName); err != nil {
		t.Fatalf("expected old blob %s to survive SetItemCover failure: %v", oldName, err)
	}

	// 3. When SetItemCover succeeds with a shared cover, old non-shared blob is removed
	// and the new shared cover exists in KindSharedCovers.
	reqOK := httptest.NewRequest(http.MethodPost, "/api/items/"+item.ID+"/enrich",
		strings.NewReader(`{"cover_source_url":"https://covers.example.com/new.jpg"}`))
	reqOK.SetPathValue("id", item.ID)
	recOK := httptest.NewRecorder()
	srv.handleEnrichItem(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("enrich ok status = %d, want 200 body=%s", recOK.Code, recOK.Body.String())
	}
	if _, _, err := blobs.Get(ctx, blob.KindCovers, oldName); err == nil {
		t.Fatalf("expected replaced old blob %s to be deleted", oldName)
	}
	var updated db.Item
	if err := json.Unmarshal(recOK.Body.Bytes(), &updated); err != nil {
		t.Fatalf("unmarshal updated item: %v", err)
	}
	if !strings.HasPrefix(updated.CoverPath, "shared:") {
		t.Fatalf("expected shared cover_path, got %q", updated.CoverPath)
	}
	sharedName := strings.TrimPrefix(updated.CoverPath, "shared:")
	if _, _, err := blobs.Get(ctx, blob.KindSharedCovers, sharedName); err != nil {
		t.Fatalf("expected new shared blob %s to exist: %v", sharedName, err)
	}
}

func TestHandlePutSettingsClearsStaleTierOnUnverifiedRotationR56(t *testing.T) {
	ctx := context.Background()
	store := openTestAPIStore(t)
	srv := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil)

	if err := store.SetSetting(ctx, settingGeminiKey, dummyValidKeyR56("Old")); err != nil {
		t.Fatalf("SetSetting key: %v", err)
	}
	if err := store.SetSetting(ctx, settingGeminiTier, "paid"); err != nil {
		t.Fatalf("SetSetting tier: %v", err)
	}

	payload, _ := json.Marshal(map[string]any{
		"gemini_api_key": dummyValidKeyR56("New"),
		"verify_key":     false,
	})
	req := httptest.NewRequest(http.MethodPut, "/api/settings", bytes.NewReader(payload))
	rec := httptest.NewRecorder()
	srv.handlePutSettings(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("handlePutSettings status = %d, want 200 body=%s", rec.Code, rec.Body.String())
	}

	tier, err := store.GetSetting(ctx, settingGeminiTier)
	if err != nil {
		t.Fatalf("GetSetting tier: %v", err)
	}
	if tier != "" {
		t.Fatalf("expected stale gemini_key_tier to be cleared on unverified key rotation, got %q", tier)
	}
}

func TestHandleAuthLogoutFailsClosedOnReadErrorR56(t *testing.T) {
	ctx := context.Background()
	base := openTestAPIStore(t)
	uid := "uid-logout-r56"
	uCtx := db.WithUserID(ctx, uid)
	future := time.Now().Add(24 * time.Hour).UnixNano()
	if err := base.SetSetting(uCtx, settingSessionRevokedAfter, strconv.FormatInt(future, 10)); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}

	sentinel := "internal-read-sentinel-r56"
	var setCalled atomic.Bool
	wrap := &r56StoreWrapper{
		Store: base,
		getSettingFn: func(_ context.Context, key string) (string, error) {
			if key == settingSessionRevokedAfter {
				return "", errors.New("read boom: " + sentinel)
			}
			return "", nil
		},
		setSettingFn: func(ctx context.Context, key, val string) error {
			setCalled.Store(true)
			return base.SetSetting(ctx, key, val)
		},
	}
	srv := NewServer(config.Config{
		AuthMode:          "firebase",
		FirebaseProjectID: "proj-r56",
		SessionSecret:     "dummy-session-secret-r56-0123456789abcdef",
	}, wrap, nil, nil, nil)

	req := httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil).
		WithContext(auth.WithUser(ctx, &auth.User{UID: uid, EmailVerified: true}))
	rec := httptest.NewRecorder()
	srv.handleAuthLogout(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 body=%s", rec.Code, rec.Body.String())
	}
	if setCalled.Load() {
		t.Fatal("SetSetting must not be called when reading prior revocation watermark fails")
	}
	if strings.Contains(rec.Body.String(), sentinel) {
		t.Fatalf("response leaked sentinel: %s", rec.Body.String())
	}
	got, err := base.GetSetting(uCtx, settingSessionRevokedAfter)
	if err != nil || got != strconv.FormatInt(future, 10) {
		t.Fatalf("existing watermark altered: got=%q err=%v want=%d", got, err, future)
	}
}

func TestCheckAndReserveAICallUserKeyStatusReadErrorR56(t *testing.T) {
	ctx := context.Background()
	base := openTestAPIStore(t)
	if err := base.SetSetting(ctx, settingGeminiKey, "dummy-key-r56"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	wrap := &r56StoreWrapper{
		Store: base,
		getSettingFn: func(ctx context.Context, key string) (string, error) {
			if key == settingGeminiKeyStatus {
				return "", errors.New("status read error r56")
			}
			return base.GetSetting(ctx, key)
		},
	}
	srv := NewServer(config.Config{AuthMode: "none"}, wrap, nil, nil, nil)
	_, _, _, _, block := srv.checkAndReserveAICall(ctx, nil, "scan")
	if block == nil || block.HTTPStatus != http.StatusServiceUnavailable || block.Code != "QUOTA_UNAVAILABLE" {
		t.Fatalf("expected 503 QUOTA_UNAVAILABLE on key status read error, got %+v", block)
	}
}

func TestServerResolveGeminiAndOnSearchQueriesR56(t *testing.T) {
	// Nil server & nil store guards must not panic.
	var nilSrv *Server
	if k, _, _, _, _, _ := nilSrv.resolveGeminiConfigStatus(context.Background()); k != "" {
		t.Fatalf("expected empty key from nil server, got %q", k)
	}
	noStoreSrv := &Server{Cfg: config.Config{VisionModel: "m1", SummaryModel: "m2"}}
	if _, _, vm, sm, _, _ := noStoreSrv.resolveGeminiConfigStatus(context.Background()); vm != "m1" || sm != "m2" {
		t.Fatalf("unexpected models from nil-store server: vm=%q sm=%q", vm, sm)
	}

	// OnSearchQueries must clamp huge counts to DailyGroundingLimiter.limit.
	ctx := context.Background()
	base := openTestAPIStore(t)
	wrap := &r56StoreWrapper{
		Store: base,
		getSettingFn: func(ctx context.Context, key string) (string, error) {
			if key == settingGeminiKeyStatus {
				return "", errors.New("status fail r56")
			}
			return base.GetSetting(ctx, key)
		},
	}
	enr := enrich.NewService(wrap, t.TempDir(), "", config.DefaultSummaryModel, nil)
	srv := NewServer(config.Config{
		AuthMode:                "none",
		AllowServerGeminiKey:    true,
		GeminiAPIKey:            "dummy-key-r56",
		ServerDailyGroundingCap: 3,
	}, wrap, nil, enr, nil)

	srv.Enrich.GeminiSummary.OnSearchQueries(ctx, 100000)
	if hits := wrap.reserveCapHits.Load(); hits != 3 {
		t.Fatalf("ReserveGlobalDailyCap hits = %d, want clamped 3", hits)
	}

	// ResolveGemini & ResolveGeminiTarget fail closed on settingGeminiKeyStatus read error.
	if err := base.SetSetting(ctx, settingGeminiKey, "dummy-key-r56"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	if key, _ := srv.Enrich.ResolveGemini(ctx); key != "" {
		t.Fatalf("ResolveGemini should fail closed on status read error, got %q", key)
	}
	if target, _ := srv.Enrich.ResolveGeminiTarget(ctx); target.IsConfigured() {
		t.Fatalf("ResolveGeminiTarget should fail closed on status read error, got %+v", target)
	}
}

func TestHandleConfirmAndSkipBatchErrorHandlingR56(t *testing.T) {
	ctx := context.Background()
	base := openTestAPIStore(t)
	if _, err := base.CreateItem(ctx, db.ItemInput{Title: "Existing Book", Authors: "Author A"}); err != nil {
		t.Fatalf("CreateItem: %v", err)
	}
	sess, err := base.CreateScanSession(ctx, "s.jpg", "image/jpeg", 400, 300, "", "gemini-4-helium")
	if err != nil {
		t.Fatalf("CreateScanSession: %v", err)
	}
	saved, err := base.SaveScanResults(ctx, sess.ID, "reviewing", "", []db.ScanCandidateInput{
		{Title: "Existing Book", Authors: "Author A", Confidence: "high", Position: 1},
	})
	if err != nil {
		t.Fatalf("SaveScanResults: %v", err)
	}

	// 1. Duplicate skip failure must not inflate skipped_duplicates count.
	failSkip := &r56StoreWrapper{Store: base, setCandErr: errors.New("skip write failed r56")}
	srvFail := NewServer(config.Config{AuthMode: "none"}, failSkip, nil, nil, nil)
	req := httptest.NewRequest(http.MethodPost, "/api/scans/"+sess.ID+"/confirm-batch",
		strings.NewReader(`{"min_confidence":"all","skip_duplicates":true}`))
	req.SetPathValue("id", sess.ID)
	rec := httptest.NewRecorder()
	srvFail.handleConfirmBatch(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("confirm-batch status = %d, want 200 body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		SkippedDuplicates int `json:"skipped_duplicates"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.SkippedDuplicates != 0 {
		t.Fatalf("skipped_duplicates = %d, want 0 when SetScanCandidateStatus fails", resp.SkippedDuplicates)
	}

	// 2. handleSkipBatch ignores ErrNotFound for concurrently deleted candidate.
	notFoundSkip := &r56StoreWrapper{Store: base, setCandErr: db.ErrNotFound}
	srvNF := NewServer(config.Config{AuthMode: "none"}, notFoundSkip, nil, nil, nil)
	sreqNF := httptest.NewRequest(http.MethodPost, "/api/scans/"+sess.ID+"/skip-batch",
		strings.NewReader(`{"candidate_ids":["`+saved.Candidates[0].ID+`"]}`))
	sreqNF.SetPathValue("id", sess.ID)
	srecNF := httptest.NewRecorder()
	srvNF.handleSkipBatch(srecNF, sreqNF)
	if srecNF.Code != http.StatusOK {
		t.Fatalf("skip-batch ErrNotFound status = %d, want 200 body=%s", srecNF.Code, srecNF.Body.String())
	}

	// 3. handleSkipBatch returns 500 without leaking sentinel on real store error.
	sentinel := "internal-skip-sentinel-r56"
	errSkip := &r56StoreWrapper{Store: base, setCandErr: errors.New("boom: " + sentinel)}
	srvErr := NewServer(config.Config{AuthMode: "none"}, errSkip, nil, nil, nil)
	sreqErr := httptest.NewRequest(http.MethodPost, "/api/scans/"+sess.ID+"/skip-batch",
		strings.NewReader(`{"candidate_ids":["`+saved.Candidates[0].ID+`"]}`))
	sreqErr.SetPathValue("id", sess.ID)
	srecErr := httptest.NewRecorder()
	srvErr.handleSkipBatch(srecErr, sreqErr)
	if srecErr.Code != http.StatusInternalServerError {
		t.Fatalf("skip-batch err status = %d, want 500 body=%s", srecErr.Code, srecErr.Body.String())
	}
	if strings.Contains(srecErr.Body.String(), sentinel) {
		t.Fatalf("skip-batch leaked sentinel: %s", srecErr.Body.String())
	}
}

func TestConcurrentQuotaAndLogoutRaceR56(t *testing.T) {
	ctx := context.Background()
	store := openTestAPIStore(t)
	srv := NewServer(config.Config{
		AuthMode:             "firebase",
		FirebaseProjectID:    "proj-race-r56",
		SessionSecret:        "dummy-session-secret-r56-0123456789abcdef",
		AllowServerGeminiKey: true,
		GeminiAPIKey:         "dummy-key-r56",
		StarterScanLimit:     3,
		ServerDailyScanCap:   3,
	}, store, nil, nil, nil)

	const uid = "uid-race-r56"
	uCtx := auth.WithUser(db.WithUserID(ctx, uid), &auth.User{UID: uid, EmailVerified: true})
	var allowed atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			if idx%3 == 0 {
				req := httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil).WithContext(uCtx)
				rec := httptest.NewRecorder()
				srv.handleAuthLogout(rec, req)
				if rec.Code != http.StatusOK {
					t.Errorf("logout %d status = %d", idx, rec.Code)
				}
				return
			}
			_, _, commit, release, block := srv.checkAndReserveAICall(uCtx, nil, "scan")
			if block != nil {
				return
			}
			allowed.Add(1)
			if idx%2 == 0 {
				commit()
			} else {
				release()
			}
		}(i)
	}
	close(start)
	wg.Wait()
	if got := allowed.Load(); got == 0 {
		t.Fatal("expected at least one quota reservation to succeed")
	}
}

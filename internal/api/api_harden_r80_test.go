package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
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
	"github.com/jpaquay/shelfbox/internal/crypto"
	"github.com/jpaquay/shelfbox/internal/db"
)

func makeDummyGeminiKeyR80(suffix string) string {
	const prefix = "AI" + "za"
	base := strings.Repeat("0", 35)
	if len(suffix) >= len(base) {
		return prefix + suffix[:len(base)]
	}
	return prefix + base[:len(base)-len(suffix)] + suffix
}

func TestBatchCandidateIDsRejectBlankOnlyR80(t *testing.T) {
	store := openTestAPIStore(t)
	srv := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil)
	ctx := context.Background()

	sess, err := store.CreateScanSession(ctx, "scan-r80.jpg", "image/jpeg", 100, 100, "", "gemini-4-helium")
	if err != nil {
		t.Fatalf("CreateScanSession: %v", err)
	}
	saved, err := store.SaveScanResults(ctx, sess.ID, "reviewing", "", []db.ScanCandidateInput{
		{Position: 1, Title: "Sample Book One", Confidence: "high"},
		{Position: 2, Title: "Sample Book Two", Confidence: "high"},
	})
	if err != nil {
		t.Fatalf("SaveScanResults: %v", err)
	}

	for _, body := range []string{`{"candidate_ids":[""]}`, `{"candidate_ids":["   ","\t\n"]}`} {
		req := httptest.NewRequest(http.MethodPost, "/api/scans/"+saved.ID+"/confirm-batch", strings.NewReader(body))
		req.SetPathValue("id", saved.ID)
		rec := httptest.NewRecorder()
		srv.handleConfirmBatch(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("confirm-batch %s = %d body=%s, want 400", body, rec.Code, rec.Body.String())
		}

		req = httptest.NewRequest(http.MethodPost, "/api/scans/"+saved.ID+"/skip-batch", strings.NewReader(body))
		req.SetPathValue("id", saved.ID)
		rec = httptest.NewRecorder()
		srv.handleSkipBatch(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("skip-batch %s = %d body=%s, want 400", body, rec.Code, rec.Body.String())
		}
	}

	after, err := store.GetScanSession(ctx, saved.ID)
	if err != nil {
		t.Fatalf("GetScanSession: %v", err)
	}
	for _, c := range after.Candidates {
		if c.Status != "pending" {
			t.Fatalf("candidate %s status = %q, want pending", c.ID, c.Status)
		}
	}

	// Mixed blank + valid candidate ID still operates strictly on the valid ID.
	mixedBody, _ := json.Marshal(map[string]any{"candidate_ids": []string{"  ", saved.Candidates[0].ID}})
	req := httptest.NewRequest(http.MethodPost, "/api/scans/"+saved.ID+"/skip-batch", bytes.NewReader(mixedBody))
	req.SetPathValue("id", saved.ID)
	rec := httptest.NewRecorder()
	srv.handleSkipBatch(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("mixed skip-batch = %d body=%s, want 200", rec.Code, rec.Body.String())
	}
	after, err = store.GetScanSession(ctx, saved.ID)
	if err != nil {
		t.Fatalf("GetScanSession after mixed: %v", err)
	}
	if after.Candidates[0].Status != "skipped" || after.Candidates[1].Status != "pending" {
		t.Fatalf("unexpected statuses after mixed skip-batch: %q, %q", after.Candidates[0].Status, after.Candidates[1].Status)
	}
}

type fakeStreamBlobStoreR80 struct {
	mu   sync.RWMutex
	data map[string][]byte
	ct   map[string]string
}

func (f *fakeStreamBlobStoreR80) key(kind string, name string) string {
	return kind + "/" + name
}

func (f *fakeStreamBlobStoreR80) Put(_ context.Context, kind string, name string, data []byte, contentType string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.data == nil {
		f.data = make(map[string][]byte)
		f.ct = make(map[string]string)
	}
	f.data[f.key(kind, name)] = append([]byte(nil), data...)
	f.ct[f.key(kind, name)] = contentType
	return nil
}

func (f *fakeStreamBlobStoreR80) Get(_ context.Context, kind string, name string) ([]byte, string, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	b, ok := f.data[f.key(kind, name)]
	if !ok {
		return nil, "", errors.New("not found")
	}
	return append([]byte(nil), b...), f.ct[f.key(kind, name)], nil
}

func (f *fakeStreamBlobStoreR80) Delete(_ context.Context, kind string, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.data, f.key(kind, name))
	delete(f.ct, f.key(kind, name))
	return nil
}

func (f *fakeStreamBlobStoreR80) Exists(_ context.Context, kind string, name string) bool {
	f.mu.RLock()
	defer f.mu.RUnlock()
	_, ok := f.data[f.key(kind, name)]
	return ok
}

func (f *fakeStreamBlobStoreR80) Stat(_ context.Context, kind string, name string) (blob.BlobMeta, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	b, ok := f.data[f.key(kind, name)]
	if !ok {
		return blob.BlobMeta{}, errors.New("not found")
	}
	return blob.BlobMeta{Size: int64(len(b)), ContentType: f.ct[f.key(kind, name)], ETag: "etag-r80"}, nil
}

func (f *fakeStreamBlobStoreR80) OpenReader(_ context.Context, kind string, name string) (io.ReadCloser, blob.BlobMeta, error) {
	b, ct, err := f.Get(context.Background(), kind, name)
	if err != nil {
		return nil, blob.BlobMeta{}, err
	}
	return io.NopCloser(bytes.NewReader(b)), blob.BlobMeta{Size: int64(len(b)), ContentType: ct, ETag: "etag-r80"}, nil
}

func (f *fakeStreamBlobStoreR80) Close() error { return nil }

func TestCoverAndScanImageContentTypeAllowlistR80(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"image/jpeg", "image/jpeg"},
		{"IMAGE/PNG; charset=binary", "image/png"},
		{"image/webp", "image/webp"},
		{"image/gif", "image/gif"},
		{"image/svg+xml", "application/octet-stream"},
		{"text/html; charset=utf-8", "application/octet-stream"},
		{"application/javascript", "application/octet-stream"},
		{"invalid/type/value", "application/octet-stream"},
		{"", "application/octet-stream"},
	}
	for _, tc := range cases {
		if got := safeServeImageContentType(tc.raw); got != tc.want {
			t.Fatalf("safeServeImageContentType(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	store := openTestAPIStore(t)
	ctx := context.Background()
	streamBlobs := &fakeStreamBlobStoreR80{}
	srvStream := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil, streamBlobs)
	nonStreamBlobs := newNonStreamBlobStore()
	srvNonStream := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil, nonStreamBlobs)

	itemRegular, err := store.CreateItem(ctx, db.ItemInput{Title: "Cover Regular"})
	if err != nil {
		t.Fatalf("CreateItem regular: %v", err)
	}
	if err := store.SetItemCover(ctx, itemRegular.ID, "bad.png", ""); err != nil {
		t.Fatalf("SetItemCover regular: %v", err)
	}
	itemShared, err := store.CreateItem(ctx, db.ItemInput{Title: "Cover Shared"})
	if err != nil {
		t.Fatalf("CreateItem shared: %v", err)
	}
	if err := store.SetItemCover(ctx, itemShared.ID, "shared:abcdef123456.png", ""); err != nil {
		t.Fatalf("SetItemCover shared: %v", err)
	}
	sess, err := store.CreateScanSession(ctx, "bad-scan.png", "image/png", 10, 10, "", "gemini-4-helium")
	if err != nil {
		t.Fatalf("CreateScanSession: %v", err)
	}

	for _, bs := range []blob.Store{streamBlobs, nonStreamBlobs} {
		_ = bs.Put(ctx, blob.KindCovers, "bad.png", []byte("<svg onload=alert(1)>"), "image/svg+xml")
		_ = bs.Put(ctx, blob.KindSharedCovers, "abcdef123456.png", []byte("<script>alert(1)</script>"), "text/html")
		_ = bs.Put(ctx, blob.KindScans, "bad-scan.png", []byte("alert(1)"), "text/javascript")
	}

	for name, srv := range map[string]*Server{"stream": srvStream, "nonstream": srvNonStream} {
		for _, pathAndID := range []struct {
			path string
			id   string
			kind string
		}{
			{"/api/items/" + itemRegular.ID + "/cover", itemRegular.ID, "cover"},
			{"/api/items/" + itemShared.ID + "/cover", itemShared.ID, "cover"},
			{"/api/scans/" + sess.ID + "/image", sess.ID, "scan"},
		} {
			req := httptest.NewRequest(http.MethodGet, pathAndID.path, nil)
			req.SetPathValue("id", pathAndID.id)
			rec := httptest.NewRecorder()
			if pathAndID.kind == "cover" {
				srv.handleGetItemCover(rec, req)
			} else {
				srv.handleGetScanImage(rec, req)
			}
			if rec.Code != http.StatusOK {
				t.Fatalf("%s %s status = %d, want 200", name, pathAndID.path, rec.Code)
			}
			if ct := rec.Header().Get("Content-Type"); ct != "application/octet-stream" {
				t.Fatalf("%s %s Content-Type = %q, want application/octet-stream", name, pathAndID.path, ct)
			}
		}
	}
}

type countingImportStoreR80 struct {
	db.Store
	importCalls atomic.Int32
}

func (s *countingImportStoreR80) BulkImportItems(ctx context.Context, rows []db.ImportItemRow) (db.BulkImportResult, error) {
	s.importCalls.Add(1)
	return s.Store.BulkImportItems(ctx, rows)
}

func TestBulkImportAllInvalidSkipsStoreAndConcurrencySlotR80(t *testing.T) {
	base := openTestAPIStore(t)
	store := &countingImportStoreR80{Store: base}
	srv := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil)
	srv.ImportLimiter = newUserRateLimiter(100, time.Hour)

	payload := "title,published_year\nRow A,notayear\nRow B,99999\n"
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/api/items/import", strings.NewReader(payload))
			req.Header.Set("Content-Type", "text/csv")
			rec := httptest.NewRecorder()
			srv.handleBulkImportItems(rec, req)
			if rec.Code != http.StatusOK {
				t.Errorf("status = %d body=%s, want 200", rec.Code, rec.Body.String())
				return
			}
			var res db.BulkImportResult
			if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
				t.Errorf("unmarshal: %v", err)
				return
			}
			if res.Summary.Total != 2 || res.Summary.Invalid != 2 || res.Summary.Created != 0 {
				t.Errorf("unexpected summary: %+v", res.Summary)
			}
		}()
	}
	wg.Wait()

	if got := store.importCalls.Load(); got != 0 {
		t.Fatalf("BulkImportItems called %d times on all-invalid batches, want 0", got)
	}
}

type failingKeyMetaStoreR80 struct {
	db.Store
	failKey atomic.Int32 // 1=fingerprint, 2=status, 3=tier
}

func (s *failingKeyMetaStoreR80) SetSetting(ctx context.Context, key, val string) error {
	switch s.failKey.Load() {
	case 1:
		if key == settingGeminiFingerprint {
			return errors.New("simulated fingerprint write failure")
		}
	case 2:
		if key == settingGeminiKeyStatus {
			return errors.New("simulated status write failure")
		}
	case 3:
		if key == settingGeminiTier {
			return errors.New("simulated tier write failure")
		}
	}
	return s.Store.SetSetting(ctx, key, val)
}

func TestHandlePutSettingsKeyRotationRollbackOnPartialFailureR80(t *testing.T) {
	base := openTestAPIStore(t)
	store := &failingKeyMetaStoreR80{Store: base}
	srv, err := NewServerWithError(config.Config{
		AuthMode:            "none",
		KeyEncryptionSecret: strings.Repeat("k", 32),
	}, store, nil, nil, nil)
	if err != nil {
		t.Fatalf("NewServerWithError: %v", err)
	}

	ctx := context.Background()
	oldKey := makeDummyGeminiKeyR80("OLD1")
	oldEnc, err := srv.encryptUserAPIKey(ctx, oldKey)
	if err != nil {
		t.Fatalf("encryptUserAPIKey: %v", err)
	}
	oldFP := crypto.Fingerprint(oldKey)
	for k, v := range map[string]string{
		settingGeminiKey:         oldEnc,
		settingGeminiFingerprint: oldFP,
		settingGeminiKeyStatus:   "invalid",
		settingGeminiTier:        "paid",
	} {
		if err := base.SetSetting(ctx, k, v); err != nil {
			t.Fatalf("seed %s: %v", k, err)
		}
	}

	newKey := makeDummyGeminiKeyR80("NEW2")
	for _, failStep := range []int32{1, 2, 3} {
		store.failKey.Store(failStep)
		body, _ := json.Marshal(map[string]any{
			"gemini_api_key": newKey,
			"verify_key":     false,
		})
		req := httptest.NewRequest(http.MethodPut, "/api/settings", bytes.NewReader(body))
		rec := httptest.NewRecorder()
		srv.handlePutSettings(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("step %d status = %d body=%s, want 500", failStep, rec.Code, rec.Body.String())
		}
		store.failKey.Store(0)

		gotKey, _ := base.GetSetting(ctx, settingGeminiKey)
		gotFP, _ := base.GetSetting(ctx, settingGeminiFingerprint)
		gotStatus, _ := base.GetSetting(ctx, settingGeminiKeyStatus)
		gotTier, _ := base.GetSetting(ctx, settingGeminiTier)
		if gotKey != oldEnc || gotFP != oldFP || gotStatus != "invalid" || gotTier != "paid" {
			t.Fatalf("step %d partial state leaked: keyMatch=%v fp=%q status=%q tier=%q",
				failStep, gotKey == oldEnc, gotFP, gotStatus, gotTier)
		}
	}
}

type failingStatusVoiceStoreR80 struct {
	db.Store
	failStatus atomic.Bool
}

func (s *failingStatusVoiceStoreR80) GetSetting(ctx context.Context, key string) (string, error) {
	if key == settingGeminiKeyStatus && s.failStatus.Load() {
		return "", errors.New("simulated status read error")
	}
	return s.Store.GetSetting(ctx, key)
}

func TestVoiceReserveTargetChecksKeyAndAuthBeforeVoiceLimiterR80(t *testing.T) {
	base := openTestAPIStore(t)
	store := &failingStatusVoiceStoreR80{Store: base}
	srv, err := NewServerWithError(config.Config{
		AuthMode:             "firebase",
		FirebaseProjectID:    "proj-r80",
		StorageBackend:       "firestore",
		AllowServerGeminiKey: true,
		GeminiAPIKey:         "dummy-server-val-r80",
		SessionSecret:        strings.Repeat("s", 32),
		KeyEncryptionSecret:  strings.Repeat("k", 32),
	}, store, nil, nil, nil)
	if err != nil {
		t.Fatalf("NewServerWithError: %v", err)
	}
	srv.VoiceLimiter = newUserRateLimiter(1, time.Hour)

	unverifiedCtx := auth.WithUser(db.WithUserID(context.Background(), "uid-unv-r80"), &auth.User{
		UID:           "uid-unv-r80",
		Email:         "user-unv@example.test",
		EmailVerified: false,
	})
	verifiedCtx := auth.WithUser(db.WithUserID(context.Background(), "uid-ver-r80"), &auth.User{
		UID:           "uid-ver-r80",
		Email:         "user-ver@example.test",
		EmailVerified: true,
	})

	callWS := func(ctx context.Context) (int, string) {
		req := httptest.NewRequest(http.MethodGet, "https://shelfbox.example.test/ws/voice", nil).WithContext(ctx)
		rec := httptest.NewRecorder()
		srv.Voice.HandleWS(rec, req)
		return rec.Code, rec.Body.String()
	}

	// 1. Unverified email returns 403 without consuming VoiceLimiter.
	st, body := callWS(unverifiedCtx)
	if st != http.StatusForbidden || !strings.Contains(body, "EMAIL_NOT_VERIFIED") {
		t.Fatalf("unverified got %d body=%s, want 403 EMAIL_NOT_VERIFIED", st, body)
	}
	if rem := srv.VoiceLimiter.Remaining("voice:uid-unv-r80"); rem != 1 {
		t.Fatalf("unverified consumed VoiceLimiter token: remaining=%d", rem)
	}

	// 2. Unreadable key returns 428 USER_KEY_UNREADABLE without consuming VoiceLimiter.
	if err := base.SetSetting(verifiedCtx, settingGeminiKey, "enc:v2:corrupt"); err != nil {
		t.Fatalf("SetSetting corrupt: %v", err)
	}
	st, body = callWS(verifiedCtx)
	if st != http.StatusPreconditionRequired || !strings.Contains(body, "USER_KEY_UNREADABLE") {
		t.Fatalf("unreadable got %d body=%s, want 428 USER_KEY_UNREADABLE", st, body)
	}
	if rem := srv.VoiceLimiter.Remaining("voice:uid-ver-r80"); rem != 1 {
		t.Fatalf("unreadable key consumed VoiceLimiter token: remaining=%d", rem)
	}

	// 3. Invalid key and status read error fail closed without consuming VoiceLimiter.
	enc, err := srv.encryptUserAPIKey(verifiedCtx, makeDummyGeminiKeyR80("BYOK"))
	if err != nil {
		t.Fatalf("encryptUserAPIKey: %v", err)
	}
	_ = base.SetSetting(verifiedCtx, settingGeminiKey, enc)
	_ = base.SetSetting(verifiedCtx, settingGeminiKeyStatus, "invalid")
	st, body = callWS(verifiedCtx)
	if st != http.StatusPreconditionRequired || !strings.Contains(body, "USER_KEY_INVALID") {
		t.Fatalf("invalid key got %d body=%s, want 428 USER_KEY_INVALID", st, body)
	}
	store.failStatus.Store(true)
	st, body = callWS(verifiedCtx)
	if st != http.StatusServiceUnavailable || !strings.Contains(body, "QUOTA_UNAVAILABLE") {
		t.Fatalf("status err got %d body=%s, want 503 QUOTA_UNAVAILABLE", st, body)
	}
	store.failStatus.Store(false)
	if rem := srv.VoiceLimiter.Remaining("voice:uid-ver-r80"); rem != 1 {
		t.Fatalf("invalid/error key consumed VoiceLimiter token: remaining=%d", rem)
	}

	// 4. Valid BYOK key consumes the 1 token (fails at WS upgrade, not 429) and next call returns 429 RATE_LIMITED.
	_ = base.SetSetting(verifiedCtx, settingGeminiKeyStatus, "valid")
	firstCode, firstBody := callWS(verifiedCtx)
	if firstCode == http.StatusTooManyRequests || strings.Contains(firstBody, "RATE_LIMITED") {
		t.Fatalf("first valid BYOK call unexpectedly rate-limited: %d body=%s", firstCode, firstBody)
	}
	if rem := srv.VoiceLimiter.Remaining("voice:uid-ver-r80"); rem != 0 {
		t.Fatalf("valid BYOK call did not consume VoiceLimiter token: remaining=%d", rem)
	}
	secondCode, secondBody := callWS(verifiedCtx)
	if secondCode != http.StatusTooManyRequests || !strings.Contains(secondBody, "RATE_LIMITED") {
		t.Fatalf("second valid BYOK call got %d body=%s, want 429 RATE_LIMITED", secondCode, secondBody)
	}
	// Concurrent burst under -race stays strictly blocked (RATE_LIMITED or TOO_MANY_CONCURRENT_VOICE).
	var wg sync.WaitGroup
	var blockedCount atomic.Int32
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codeStatus, respBody := callWS(verifiedCtx)
			if codeStatus == http.StatusTooManyRequests || codeStatus == http.StatusServiceUnavailable {
				blockedCount.Add(1)
			} else {
				t.Errorf("unexpected unblocked status=%d body=%s", codeStatus, respBody)
			}
		}()
	}
	wg.Wait()
	if blockedCount.Load() != 6 {
		t.Fatalf("concurrent burst blocked = %d, want 6", blockedCount.Load())
	}
}

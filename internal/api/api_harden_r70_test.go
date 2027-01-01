package api

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/aiclient"
	"github.com/jpaquay/shelfbox/internal/auth"
	"github.com/jpaquay/shelfbox/internal/blob"
	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/crypto"
	"github.com/jpaquay/shelfbox/internal/db"
	"github.com/jpaquay/shelfbox/internal/enrich"
)

type atomicErrorQuotaStore struct {
	db.Store
	reserveErr atomic.Bool
	allowDaily atomic.Bool
	calls      atomic.Int32
}

func (s *atomicErrorQuotaStore) IncrementQuotaIfUnderLimit(ctx context.Context, key string, limit int) (int, bool, error) {
	return 1, true, nil
}

func (s *atomicErrorQuotaStore) ReserveGlobalDailyCap(ctx context.Context, key, day string, limit int) (bool, error) {
	s.calls.Add(1)
	if s.reserveErr.Load() {
		return false, errors.New("transient firestore error")
	}
	return s.allowDaily.Load(), nil
}

type failingSetItemCoverStore struct {
	db.Store
	failCover atomic.Bool
}

func (s *failingSetItemCoverStore) SetItemCover(ctx context.Context, itemID, coverPath, coverSourceURL string) error {
	if s.failCover.Load() {
		return errors.New("simulated cover persist failure")
	}
	return s.Store.SetItemCover(ctx, itemID, coverPath, coverSourceURL)
}

type trackingBlobStore struct {
	blob.Store
	mu      sync.Mutex
	puts    []string
	deletes []string
}

func (b *trackingBlobStore) Put(ctx context.Context, kind, name string, data []byte, contentType string) error {
	b.mu.Lock()
	b.puts = append(b.puts, name)
	b.mu.Unlock()
	return b.Store.Put(ctx, kind, name, data, contentType)
}

func (b *trackingBlobStore) Delete(ctx context.Context, kind, name string) error {
	b.mu.Lock()
	b.deletes = append(b.deletes, name)
	b.mu.Unlock()
	return b.Store.Delete(ctx, kind, name)
}

func (b *trackingBlobStore) snapshot() (puts, deletes []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.puts...), append([]string(nil), b.deletes...)
}

func encodeTinyPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 12, 16))
	img.Set(0, 0, color.RGBA{R: 120, G: 80, B: 40, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func TestVoiceResolversFailClosedForUnreadableOrInvalidUserKeyR70(t *testing.T) {
	store := openTestAPIStore(t)
	ctx := db.WithUserID(context.Background(), "uid-voice-r70")

	enr := &enrich.Service{}
	srv, err := NewServerWithError(config.Config{
		AuthMode:             "firebase",
		FirebaseProjectID:    "proj-r70",
		StorageBackend:       "firestore",
		AllowServerGeminiKey: true,
		GeminiAPIKey:         "dummy-server-key-r70",
		SessionSecret:        strings.Repeat("s", 32),
		KeyEncryptionSecret:  strings.Repeat("k", 32),
	}, store, nil, enr, nil)
	if err != nil {
		t.Fatalf("NewServerWithError: %v", err)
	}
	srv.ServerTarget = aiclient.ForAPIKey("dummy-server-key-r70")

	callStatus := func() string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/voice/status", nil).WithContext(ctx)
		rec := httptest.NewRecorder()
		srv.Voice.HandleStatus(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("HandleStatus code=%d body=%s", rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}

	// 1. Unreadable BYOK ciphertext must NOT fall back to ServerTarget.
	if err := store.SetSetting(ctx, settingGeminiKey, "enc:v2:corrupt-ciphertext"); err != nil {
		t.Fatalf("SetSetting corrupt key: %v", err)
	}
	if body := callStatus(); !strings.Contains(body, `"enabled":false`) {
		t.Fatalf("HandleStatus with unreadable BYOK = %s, want enabled:false", body)
	}

	// 2. Validly encrypted but status=invalid BYOK key must fail closed on HandleStatus.
	enc, err := srv.encryptUserAPIKey(ctx, "dummy-user-invalid-r70")
	if err != nil {
		t.Fatalf("encryptUserAPIKey: %v", err)
	}
	if err := store.SetSetting(ctx, settingGeminiKey, enc); err != nil {
		t.Fatalf("SetSetting valid enc key: %v", err)
	}
	if err := store.SetSetting(ctx, settingGeminiKeyStatus, "invalid"); err != nil {
		t.Fatalf("SetSetting status invalid: %v", err)
	}
	if body := callStatus(); !strings.Contains(body, `"enabled":false`) {
		t.Fatalf("HandleStatus with invalid BYOK = %s, want enabled:false", body)
	}

	// 3. Valid BYOK key reports enabled:true.
	if err := store.SetSetting(ctx, settingGeminiKeyStatus, "valid"); err != nil {
		t.Fatalf("SetSetting status valid: %v", err)
	}
	if body := callStatus(); !strings.Contains(body, `"enabled":true`) {
		t.Fatalf("HandleStatus with valid BYOK = %s, want enabled:true", body)
	}
}

func TestEnrichResolversPreserveDailyLimiterOnAtomicFailureR70(t *testing.T) {
	base := openTestAPIStore(t)
	store := &atomicErrorQuotaStore{Store: base}
	verifiedCtx := auth.WithUser(db.WithUserID(context.Background(), "uid-enrich-r70"), &auth.User{
		UID:           "uid-enrich-r70",
		Email:         "reader@example.test",
		EmailVerified: true,
	})

	enr := &enrich.Service{}
	srv, err := NewServerWithError(config.Config{
		AuthMode:             "firebase",
		FirebaseProjectID:    "proj-r70",
		StorageBackend:       "firestore",
		AllowServerGeminiKey: true,
		GeminiAPIKey:         "dummy-server-enrich-r70",
		SessionSecret:        strings.Repeat("s", 32),
		KeyEncryptionSecret:  strings.Repeat("k", 32),
		ServerDailyEnrichCap: 1,
	}, store, nil, enr, nil)
	if err != nil {
		t.Fatalf("NewServerWithError: %v", err)
	}
	srv.ServerTarget = aiclient.ForAPIKey("dummy-server-enrich-r70")
	srv.SummaryLimiter = newUserRateLimiter(10, time.Minute)
	srv.DailySummaryLimiter = newUserRateLimiter(1, time.Minute)

	// Transient Firestore error must fail closed without consuming the in-memory DailySummaryLimiter slot.
	store.reserveErr.Store(true)
	if key, _ := srv.Enrich.ResolveGemini(verifiedCtx); key != "" {
		t.Fatalf("expected ResolveGemini to fail closed on ReserveGlobalDailyCap error, got %q", key)
	}
	if rem := srv.DailySummaryLimiter.Remaining("global:summary"); rem != 1 {
		t.Fatalf("DailySummaryLimiter remaining after transient error = %d, want 1", rem)
	}
	if tgt, _ := srv.Enrich.ResolveGeminiTarget(verifiedCtx); tgt.IsConfigured() {
		t.Fatalf("expected ResolveGeminiTarget to fail closed on ReserveGlobalDailyCap error")
	}
	if rem := srv.DailySummaryLimiter.Remaining("global:summary"); rem != 1 {
		t.Fatalf("DailySummaryLimiter remaining after target transient error = %d, want 1", rem)
	}

	// Once Firestore recovers, the single daily slot succeeds cleanly and then blocks locally without extra RPCs.
	store.reserveErr.Store(false)
	store.allowDaily.Store(true)
	if tgt, _ := srv.Enrich.ResolveGeminiTarget(verifiedCtx); !tgt.IsConfigured() {
		t.Fatal("expected ResolveGeminiTarget to succeed after atomic store recovery")
	}
	callsAfterSuccess := store.calls.Load()
	if tgt, _ := srv.Enrich.ResolveGeminiTarget(verifiedCtx); tgt.IsConfigured() {
		t.Fatal("expected second ResolveGeminiTarget call to be blocked by DailySummaryLimiter")
	}
	if store.calls.Load() != callsAfterSuccess {
		t.Fatalf("expected locally capped request to avoid ReserveGlobalDailyCap RPC (before=%d after=%d)", callsAfterSuccess, store.calls.Load())
	}
}

func TestInvalidUTF8ResourceIDsAndScanCandidateValidationR70(t *testing.T) {
	if isValidResourceID("bad\xffid") {
		t.Fatal("isValidResourceID must reject invalid UTF-8")
	}
	if isSafeBlobFilename("cover\xfe.png") {
		t.Fatal("isSafeBlobFilename must reject invalid UTF-8")
	}
	if !isValidResourceID("item-valid-123") || !isSafeBlobFilename("item-valid-123.png") {
		t.Fatal("valid ASCII resource ID and blob filename must be accepted")
	}

	store := openTestAPIStore(t)
	srv := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil)
	ctx := context.Background()
	sess, err := store.CreateScanSession(ctx, "scan.jpg", "image/jpeg", 100, 100, "", "gemini-4-helium")
	if err != nil {
		t.Fatalf("CreateScanSession: %v", err)
	}

	// NUL byte inside candidate fields must return 400.
	badPayloads := []string{
		`{"title":"Book\u0000One"}`,
		`{"title":"Valid Title","authors":"Author\u0000Bad"}`,
		`{"title":"Valid Title","series_name":"Series\u0000Bad"}`,
		`{"title":"Valid Title","isbn":"9780000000000\u0000"}`,
	}
	for _, body := range badPayloads {
		req := httptest.NewRequest(http.MethodPost, "/api/scans/"+sess.ID+"/candidates", strings.NewReader(body))
		req.SetPathValue("id", sess.ID)
		rec := httptest.NewRecorder()
		srv.handleAddScanCandidate(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("handleAddScanCandidate(%s) status = %d body=%s, want 400", body, rec.Code, rec.Body.String())
		}
	}

	// Valid candidate still returns 201 Created.
	okReq := httptest.NewRequest(http.MethodPost, "/api/scans/"+sess.ID+"/candidates", strings.NewReader(`{"title":"Valid Book","authors":"Generic Author"}`))
	okReq.SetPathValue("id", sess.ID)
	okRec := httptest.NewRecorder()
	srv.handleAddScanCandidate(okRec, okReq)
	if okRec.Code != http.StatusCreated {
		t.Fatalf("handleAddScanCandidate valid status = %d body=%s, want 201", okRec.Code, okRec.Body.String())
	}
}

func TestStaleKeyRotationRaceProtectionR70(t *testing.T) {
	store := openTestAPIStore(t)
	ctx := db.WithUserID(context.Background(), "uid-keyrace-r70")

	oldKey := fakeTestKey("SyOldKeyValue0123456789ABCDEFGH")
	newKey := fakeTestKey("SyNewKeyValue0123456789ABCDEFGH")

	probeDone := make(chan struct{})
	probeStarted := make(chan struct{})
	probeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(probeStarted)
		<-probeDone
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"API_KEY_INVALID"}}`))
	}))
	defer probeSrv.Close()

	srv, err := NewServerWithError(config.Config{
		AuthMode:            "firebase",
		FirebaseProjectID:   "proj-r70",
		StorageBackend:      "firestore",
		SessionSecret:       strings.Repeat("s", 32),
		KeyEncryptionSecret: strings.Repeat("k", 32),
	}, store, nil, nil, nil)
	if err != nil {
		t.Fatalf("NewServerWithError: %v", err)
	}
	srv.ProbeBaseURL = probeSrv.URL

	// Seed old key.
	encOld, err := srv.encryptUserAPIKey(ctx, oldKey)
	if err != nil {
		t.Fatalf("encryptUserAPIKey old: %v", err)
	}
	_ = store.SetSetting(ctx, settingGeminiKey, encOld)
	_ = store.SetSetting(ctx, settingGeminiFingerprint, crypto.Fingerprint(oldKey))
	_ = store.SetSetting(ctx, settingGeminiKeyStatus, "valid")

	// 1. Late auth failure from oldKey must NOT mark newKey invalid.
	encNew, err := srv.encryptUserAPIKey(ctx, newKey)
	if err != nil {
		t.Fatalf("encryptUserAPIKey new: %v", err)
	}
	_ = store.SetSetting(ctx, settingGeminiKey, encNew)
	_ = store.SetSetting(ctx, settingGeminiFingerprint, crypto.Fingerprint(newKey))
	_ = store.SetSetting(ctx, settingGeminiKeyStatus, "valid")

	srv.markUserKeyInvalidIfMatching(ctx, "settings", oldKey, errors.New("API_KEY_INVALID"))
	if st, _ := store.GetSetting(ctx, settingGeminiKeyStatus); st != "valid" {
		t.Fatalf("stale oldKey failure poisoned newKey status to %q, want valid", st)
	}

	// Matching newKey auth failure DOES mark it invalid.
	srv.markUserKeyInvalidIfMatching(ctx, "settings", newKey, errors.New("API_KEY_INVALID"))
	if st, _ := store.GetSetting(ctx, settingGeminiKeyStatus); st != "invalid" {
		t.Fatalf("matching newKey failure set status to %q, want invalid", st)
	}

	// 2. Concurrent handleTestAPIKey(use_saved=true) must not resurrect status after DELETE.
	_ = store.SetSetting(ctx, settingGeminiKeyStatus, "valid")
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		req := httptest.NewRequest(http.MethodPost, "/api/settings/test-key", strings.NewReader(`{"use_saved":true}`)).WithContext(ctx)
		rec := httptest.NewRecorder()
		srv.handleTestAPIKey(rec, req)
	}()
	<-probeStarted
	delReq := httptest.NewRequest(http.MethodDelete, "/api/settings/api-key", nil).WithContext(ctx)
	delRec := httptest.NewRecorder()
	srv.handleDeleteAPIKey(delRec, delReq)
	if delRec.Code != http.StatusOK {
		close(probeDone)
		wg.Wait()
		t.Fatalf("handleDeleteAPIKey status=%d, want 200", delRec.Code)
	}
	close(probeDone)
	wg.Wait()

	if st, _ := store.GetSetting(ctx, settingGeminiKeyStatus); st != "" {
		t.Fatalf("in-flight handleTestAPIKey resurrected deleted key status to %q, want empty", st)
	}
}

type roundTripFuncR70 func(*http.Request) (*http.Response, error)

func (f roundTripFuncR70) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCoverBlobCleanupWhenSetItemCoverFailsR70(t *testing.T) {
	pngData := encodeTinyPNG(t)

	base := openTestAPIStore(t)
	store := &failingSetItemCoverStore{Store: base}
	store.failCover.Store(true)
	blobs := &trackingBlobStore{Store: blob.NewLocalStore(t.TempDir())}
	enr := enrich.NewService(store, t.TempDir(), "", config.DefaultSummaryModel, blobs)
	enr.CoverClient = &http.Client{
		Transport: roundTripFuncR70(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"image/png"}},
				Body:       io.NopCloser(bytes.NewReader(pngData)),
			}, nil
		}),
	}

	srv := NewServer(config.Config{AuthMode: "none"}, store, nil, enr, nil, blobs)

	// 1. handleCreateItem preserves shared content-addressed cover blobs when SetItemCover fails.
	reqCreate := httptest.NewRequest(http.MethodPost, "/api/items", strings.NewReader(
		`{"title":"Cover Cleanup Book","cover_source_url":"https://covers.example.com/cover.png"}`,
	))
	recCreate := httptest.NewRecorder()
	srv.handleCreateItem(recCreate, reqCreate)
	if recCreate.Code != http.StatusCreated {
		t.Fatalf("handleCreateItem status=%d body=%s, want 201", recCreate.Code, recCreate.Body.String())
	}
	puts1, deletes1 := blobs.snapshot()
	if len(puts1) == 0 || len(deletes1) != 0 {
		t.Fatalf("handleCreateItem must keep shared cover blob when SetItemCover fails: puts=%v deletes=%v", puts1, deletes1)
	}

	// 2. handleConfirmCandidate preserves shared content-addressed cover blobs when SetItemCover fails.
	sess, err := base.CreateScanSession(context.Background(), "shelf.jpg", "image/jpeg", 100, 100, "", "gemini-4-helium")
	if err != nil {
		t.Fatalf("CreateScanSession: %v", err)
	}
	cand, err := base.AddScanCandidate(context.Background(), sess.ID, db.ScanCandidateInput{Title: "Scanned Book"})
	if err != nil {
		t.Fatalf("AddScanCandidate: %v", err)
	}
	beforeDeletes := len(deletes1)
	reqConf := httptest.NewRequest(http.MethodPost, "/api/scans/"+sess.ID+"/candidates/"+cand.ID+"/confirm", strings.NewReader(
		`{"title":"Scanned Book","summary":"Short summary","cover_source_url":"https://covers.example.com/cover2.png"}`,
	))
	reqConf.SetPathValue("id", sess.ID)
	reqConf.SetPathValue("cid", cand.ID)
	recConf := httptest.NewRecorder()
	srv.handleConfirmCandidate(recConf, reqConf)
	if recConf.Code != http.StatusOK {
		t.Fatalf("handleConfirmCandidate status=%d body=%s, want 200", recConf.Code, recConf.Body.String())
	}
	_, afterDeletes := blobs.snapshot()
	if len(afterDeletes) != beforeDeletes {
		t.Fatalf("handleConfirmCandidate must keep shared cover blob when SetItemCover fails: beforeDeletes=%d afterDeletes=%d", beforeDeletes, len(afterDeletes))
	}
}

package api

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/auth"
	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/db"
	"github.com/jpaquay/shelfbox/internal/enrich"
	"github.com/jpaquay/shelfbox/internal/vision"
)

type failingMetaStore struct {
	db.Store
	statsErr  error
	listErr   error
	locErr    error
	seriesErr error
	labelErr  error
	backupErr error
}

func (f *failingMetaStore) ListLocations(ctx context.Context) ([]db.Location, error) {
	if f.locErr != nil {
		return nil, f.locErr
	}
	return f.Store.ListLocations(ctx)
}

func (f *failingMetaStore) ListSeries(ctx context.Context) ([]db.Series, error) {
	if f.seriesErr != nil {
		return nil, f.seriesErr
	}
	return f.Store.ListSeries(ctx)
}

func (f *failingMetaStore) ListLabels(ctx context.Context) ([]db.Label, error) {
	if f.labelErr != nil {
		return nil, f.labelErr
	}
	return f.Store.ListLabels(ctx)
}

func (f *failingMetaStore) GetStats(ctx context.Context) (db.Stats, error) {
	if f.statsErr != nil {
		return db.Stats{}, f.statsErr
	}
	return f.Store.GetStats(ctx)
}

func (f *failingMetaStore) ListItems(ctx context.Context, filter db.ItemFilter) ([]db.Item, int, error) {
	if f.listErr != nil {
		return nil, 0, f.listErr
	}
	return f.Store.ListItems(ctx, filter)
}

func (f *failingMetaStore) BackupTo(ctx context.Context, destPath string) error {
	if f.backupErr != nil {
		return f.backupErr
	}
	return f.Store.BackupTo(ctx, destPath)
}

func newQuickIdentifyReq(t *testing.T, field, filename string, data []byte) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if field != "" {
		fw, err := mw.CreateFormFile(field, filename)
		if err != nil {
			t.Fatalf("CreateFormFile: %v", err)
		}
		_, _ = fw.Write(data)
	}
	_ = mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/api/quick-identify", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return req
}

func TestHandleStatsAndSettings(t *testing.T) {
	store := openTestAPIStore(t)

	t.Run("blobBackend and stats", func(t *testing.T) {
		srvLocal := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil)
		if srvLocal.blobBackend() != "local" {
			t.Fatalf("expected local backend")
		}
		srvGCS := NewServer(config.Config{AuthMode: "none", GCSBucket: "my-bucket"}, store, nil, nil, nil)
		if srvGCS.blobBackend() != "gcs" {
			t.Fatalf("expected gcs backend")
		}

		rec := httptest.NewRecorder()
		srvLocal.handleGetStats(rec, httptest.NewRequest(http.MethodGet, "/api/stats", nil))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"blob_backend":"local"`) {
			t.Fatalf("stats status=%d body=%s", rec.Code, rec.Body.String())
		}

		srvFail := NewServer(config.Config{AuthMode: "none"}, &failingMetaStore{Store: store, statsErr: errors.New("boom")}, nil, nil, nil)
		recFail := httptest.NewRecorder()
		srvFail.handleGetStats(recFail, httptest.NewRequest(http.MethodGet, "/api/stats", nil))
		if recFail.Code != http.StatusInternalServerError {
			t.Fatalf("stats fail status=%d, want 500", recFail.Code)
		}
	})

	t.Run("settings get orders full_shelf first when configured", func(t *testing.T) {
		srv := NewServer(config.Config{
			AuthMode:        "none",
			DefaultScanMode: config.ScanModeFullShelf,
			AIBackend:       "vertex",
			VertexProjectID: "proj-v",
			VertexLocation:  "us-central1",
		}, store, nil, nil, nil)
		rec := httptest.NewRecorder()
		srv.handleGetSettings(rec, httptest.NewRequest(http.MethodGet, "/api/settings", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("settings status=%d body=%s", rec.Code, rec.Body.String())
		}
		var out struct {
			HasAPIKey  bool `json:"has_api_key"`
			ScanConfig struct {
				DefaultMode string           `json:"default_mode"`
				Modes       []map[string]any `json:"modes"`
			} `json:"scan_config"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if !out.HasAPIKey {
			t.Fatal("expected has_api_key=true for vertex backend")
		}
		if out.ScanConfig.DefaultMode != config.ScanModeFullShelf || out.ScanConfig.Modes[0]["id"] != config.ScanModeFullShelf {
			t.Fatalf("unexpected scan_config: %+v", out.ScanConfig)
		}
	})

	t.Run("put settings validation, free-tier downgrade, verify_key=false, and delete", func(t *testing.T) {
		probeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "gemini-4-helium") {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"OK"}]}}]}`))
				return
			}
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"message":"billing required"}}`))
		}))
		defer probeSrv.Close()

		s2 := openTestAPIStore(t)
		srv := NewServer(config.Config{AuthMode: "none"}, s2, nil, nil, nil)
		srv.ProbeBaseURL = probeSrv.URL

		for _, tc := range []struct {
			name, body, wantCode string
		}{
			{"invalid JSON", `{bad`, ""},
			{"invalid vision model", `{"vision_model":"not-allowed-model"}`, "INVALID_MODEL"},
			{"invalid summary model", `{"summary_model":"not-allowed-model"}`, "INVALID_MODEL"},
			{"invalid key format", `{"gemini_api_key":"bad-key"}`, "INVALID_KEY_FORMAT"},
		} {
			rec := httptest.NewRecorder()
			srv.handlePutSettings(rec, httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(tc.body)))
			if rec.Code != http.StatusBadRequest || (tc.wantCode != "" && !strings.Contains(rec.Body.String(), tc.wantCode)) {
				t.Fatalf("%s: status=%d body=%s", tc.name, rec.Code, rec.Body.String())
			}
		}

		// Valid free-tier key auto-downgrades vision_model from gemini-4-neon to gemini-4-helium.
		key := fakeTestKey("SyMetaFreeTestKey0123456789ABCDEFGH")
		rec := httptest.NewRecorder()
		srv.handlePutSettings(rec, httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(
			`{"gemini_api_key":"`+key+`","vision_model":"gemini-4-neon","preferred_language":"FR"}`,
		)))
		if rec.Code != http.StatusOK {
			t.Fatalf("put settings free key status=%d body=%s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), `"vision_model":"gemini-4-helium"`) || !strings.Contains(rec.Body.String(), `"preferred_language":"fr"`) {
			t.Fatalf("expected auto-downgraded vision_model and lowercased lang, got %s", rec.Body.String())
		}

		// Test saved key updates status/tier.
		trec := httptest.NewRecorder()
		srv.handleTestAPIKey(trec, httptest.NewRequest(http.MethodPost, "/api/settings/test-key", strings.NewReader(`{"use_saved":true}`)))
		if trec.Code != http.StatusOK || !strings.Contains(trec.Body.String(), `"valid":true`) {
			t.Fatalf("test saved key status=%d body=%s", trec.Code, trec.Body.String())
		}

		// Rate limited key test returns 429.
		srv.KeyTestLimiter = newUserRateLimiter(0, time.Minute)
		rlRec := httptest.NewRecorder()
		srv.handleTestAPIKey(rlRec, httptest.NewRequest(http.MethodPost, "/api/settings/test-key", strings.NewReader(`{"use_saved":true}`)))
		if rlRec.Code != http.StatusTooManyRequests {
			t.Fatalf("rate limited test-key status=%d, want 429", rlRec.Code)
		}

		// verify_key=false saves key without probing even when rate limiter is exhausted.
		key2 := fakeTestKey("SyMetaNoProbeKey0123456789ABCDEFGHI")
		npRec := httptest.NewRecorder()
		srv.handlePutSettings(npRec, httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(
			`{"gemini_api_key":"`+key2+`","verify_key":false}`,
		)))
		if npRec.Code != http.StatusOK {
			t.Fatalf("verify_key=false status=%d body=%s", npRec.Code, npRec.Body.String())
		}

		// Delete API key clears stored settings.
		drec := httptest.NewRecorder()
		srv.handleDeleteAPIKey(drec, httptest.NewRequest(http.MethodDelete, "/api/settings/api-key", nil))
		if drec.Code != http.StatusOK || strings.Contains(drec.Body.String(), `"api_key_source":"settings"`) {
			t.Fatalf("delete api key status=%d body=%s", drec.Code, drec.Body.String())
		}
	})

	t.Run("test-key validation errors", func(t *testing.T) {
		srv := NewServer(config.Config{AuthMode: "none"}, openTestAPIStore(t), nil, nil, nil)
		for _, tc := range []struct {
			body, code string
		}{
			{`{bad`, ""},
			{`{}`, "MISSING_KEY"},
			{`{"gemini_api_key":"short"}`, "INVALID_KEY_FORMAT"},
		} {
			rec := httptest.NewRecorder()
			srv.handleTestAPIKey(rec, httptest.NewRequest(http.MethodPost, "/api/settings/test-key", strings.NewReader(tc.body)))
			if rec.Code != http.StatusBadRequest || (tc.code != "" && !strings.Contains(rec.Body.String(), tc.code)) {
				t.Fatalf("test-key %q status=%d body=%s", tc.body, rec.Code, rec.Body.String())
			}
		}
	})
}

func TestHandleLocationsAndLabelsCRUD(t *testing.T) {
	store := openTestAPIStore(t)
	srv := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil)

	// Locations CRUD
	badLoc := httptest.NewRecorder()
	srv.handleCreateLocation(badLoc, httptest.NewRequest(http.MethodPost, "/api/locations", strings.NewReader(`{bad`)))
	if badLoc.Code != http.StatusBadRequest {
		t.Fatalf("create bad location = %d, want 400", badLoc.Code)
	}

	cLocRec := httptest.NewRecorder()
	srv.handleCreateLocation(cLocRec, httptest.NewRequest(http.MethodPost, "/api/locations", strings.NewReader(`{"name":"Study","description":"Top shelf"}`)))
	if cLocRec.Code != http.StatusCreated {
		t.Fatalf("create location = %d body=%s", cLocRec.Code, cLocRec.Body.String())
	}
	var loc db.Location
	if err := json.Unmarshal(cLocRec.Body.Bytes(), &loc); err != nil {
		t.Fatalf("decode location: %v", err)
	}

	lLocRec := httptest.NewRecorder()
	srv.handleListLocations(lLocRec, httptest.NewRequest(http.MethodGet, "/api/locations", nil))
	if lLocRec.Code != http.StatusOK || !strings.Contains(lLocRec.Body.String(), "Study") {
		t.Fatalf("list locations = %d body=%s", lLocRec.Code, lLocRec.Body.String())
	}

	uLocBad := httptest.NewRequest(http.MethodPut, "/api/locations/"+loc.ID, strings.NewReader(`{bad`))
	uLocBad.SetPathValue("id", loc.ID)
	uLocBadRec := httptest.NewRecorder()
	srv.handleUpdateLocation(uLocBadRec, uLocBad)
	if uLocBadRec.Code != http.StatusBadRequest {
		t.Fatalf("update bad location = %d, want 400", uLocBadRec.Code)
	}

	uLocReq := httptest.NewRequest(http.MethodPut, "/api/locations/"+loc.ID, strings.NewReader(`{"name":"Office","description":"Shelf B"}`))
	uLocReq.SetPathValue("id", loc.ID)
	uLocRec := httptest.NewRecorder()
	srv.handleUpdateLocation(uLocRec, uLocReq)
	if uLocRec.Code != http.StatusOK || !strings.Contains(uLocRec.Body.String(), "Office") {
		t.Fatalf("update location = %d body=%s", uLocRec.Code, uLocRec.Body.String())
	}

	dLocReq := httptest.NewRequest(http.MethodDelete, "/api/locations/"+loc.ID, nil)
	dLocReq.SetPathValue("id", loc.ID)
	dLocRec := httptest.NewRecorder()
	srv.handleDeleteLocation(dLocRec, dLocReq)
	if dLocRec.Code != http.StatusOK {
		t.Fatalf("delete location = %d body=%s", dLocRec.Code, dLocRec.Body.String())
	}

	dLocMissing := httptest.NewRequest(http.MethodDelete, "/api/locations/missing", nil)
	dLocMissing.SetPathValue("id", "missing")
	dLocMissingRec := httptest.NewRecorder()
	srv.handleDeleteLocation(dLocMissingRec, dLocMissing)
	if dLocMissingRec.Code != http.StatusNotFound {
		t.Fatalf("delete missing location = %d, want 404", dLocMissingRec.Code)
	}

	// Labels CRUD
	badLbl := httptest.NewRecorder()
	srv.handleCreateLabel(badLbl, httptest.NewRequest(http.MethodPost, "/api/labels", strings.NewReader(`{bad`)))
	if badLbl.Code != http.StatusBadRequest {
		t.Fatalf("create bad label = %d, want 400", badLbl.Code)
	}

	cLblRec := httptest.NewRecorder()
	srv.handleCreateLabel(cLblRec, httptest.NewRequest(http.MethodPost, "/api/labels", strings.NewReader(`{"name":"Sci-Fi","color":"#0088ff"}`)))
	if cLblRec.Code != http.StatusCreated {
		t.Fatalf("create label = %d body=%s", cLblRec.Code, cLblRec.Body.String())
	}
	var lbl db.Label
	if err := json.Unmarshal(cLblRec.Body.Bytes(), &lbl); err != nil {
		t.Fatalf("decode label: %v", err)
	}

	lLblRec := httptest.NewRecorder()
	srv.handleListLabels(lLblRec, httptest.NewRequest(http.MethodGet, "/api/labels", nil))
	if lLblRec.Code != http.StatusOK || !strings.Contains(lLblRec.Body.String(), "Sci-Fi") {
		t.Fatalf("list labels = %d body=%s", lLblRec.Code, lLblRec.Body.String())
	}

	uLblBad := httptest.NewRequest(http.MethodPut, "/api/labels/"+lbl.ID, strings.NewReader(`{bad`))
	uLblBad.SetPathValue("id", lbl.ID)
	uLblBadRec := httptest.NewRecorder()
	srv.handleUpdateLabel(uLblBadRec, uLblBad)
	if uLblBadRec.Code != http.StatusBadRequest {
		t.Fatalf("update bad label = %d, want 400", uLblBadRec.Code)
	}

	uLblReq := httptest.NewRequest(http.MethodPut, "/api/labels/"+lbl.ID, strings.NewReader(`{"name":"Speculative","color":"#112233"}`))
	uLblReq.SetPathValue("id", lbl.ID)
	uLblRec := httptest.NewRecorder()
	srv.handleUpdateLabel(uLblRec, uLblReq)
	if uLblRec.Code != http.StatusOK || !strings.Contains(uLblRec.Body.String(), "Speculative") {
		t.Fatalf("update label = %d body=%s", uLblRec.Code, uLblRec.Body.String())
	}

	dLblReq := httptest.NewRequest(http.MethodDelete, "/api/labels/"+lbl.ID, nil)
	dLblReq.SetPathValue("id", lbl.ID)
	dLblRec := httptest.NewRecorder()
	srv.handleDeleteLabel(dLblRec, dLblReq)
	if dLblRec.Code != http.StatusOK {
		t.Fatalf("delete label = %d body=%s", dLblRec.Code, dLblRec.Body.String())
	}

	dLblMissing := httptest.NewRequest(http.MethodDelete, "/api/labels/missing", nil)
	dLblMissing.SetPathValue("id", "missing")
	dLblMissingRec := httptest.NewRecorder()
	srv.handleDeleteLabel(dLblMissingRec, dLblMissing)
	if dLblMissingRec.Code != http.StatusNotFound {
		t.Fatalf("delete missing label = %d, want 404", dLblMissingRec.Code)
	}
}

func TestHandleLookupAndQuickIdentify(t *testing.T) {
	store := openTestAPIStore(t)
	pngData := makeTinyPNG(t)

	// handleLookup with nil Enrich returns empty matches slice.
	srvNoEnrich := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil)
	lrec := httptest.NewRecorder()
	srvNoEnrich.handleLookup(lrec, httptest.NewRequest(http.MethodGet, "/api/lookup?title=Dune", nil))
	if lrec.Code != http.StatusOK || !strings.Contains(lrec.Body.String(), `"matches":[]`) {
		t.Fatalf("lookup nil enrich status=%d body=%s", lrec.Code, lrec.Body.String())
	}

	// handleLookup with Enrich initialized (empty query returns no outbound HTTP calls).
	srvNoEnrich.Enrich = enrich.NewService(store, t.TempDir(), "", config.DefaultSummaryModel, nil)
	lrec2 := httptest.NewRecorder()
	srvNoEnrich.handleLookup(lrec2, httptest.NewRequest(http.MethodGet, "/api/lookup", nil))
	if lrec2.Code != http.StatusOK {
		t.Fatalf("lookup empty query status=%d body=%s", lrec2.Code, lrec2.Body.String())
	}

	// handleQuickIdentify nil Vision -> 503
	recNil := httptest.NewRecorder()
	srvNoEnrich.handleQuickIdentify(recNil, newQuickIdentifyReq(t, "image", "b.png", pngData))
	if recNil.Code != http.StatusServiceUnavailable {
		t.Fatalf("nil vision status=%d, want 503", recNil.Code)
	}

	// Input validation errors
	srvVal := NewServer(config.Config{AuthMode: "none", MaxUploadMB: 5}, store, &mockAnalyzer{}, nil, nil)
	for _, tc := range []struct {
		name, field, file string
		data              []byte
	}{
		{"missing image", "other", "b.png", pngData},
		{"empty image", "image", "b.png", nil},
		{"bad format", "image", "b.txt", []byte("not an image")},
	} {
		rec := httptest.NewRecorder()
		srvVal.handleQuickIdentify(rec, newQuickIdentifyReq(t, tc.field, tc.file, tc.data))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("quick-identify %s status=%d, want 400", tc.name, rec.Code)
		}
	}

	// Error mapping: ErrMissingAPIKey -> 428, ErrNoBooksDetected -> 422, generic -> 502.
	for _, tc := range []struct {
		err      error
		wantCode int
		wantTag  string
	}{
		{vision.ErrMissingAPIKey, http.StatusPreconditionRequired, "GEMINI_KEY_REQUIRED"},
		{vision.ErrNoBooksDetected, http.StatusUnprocessableEntity, "NO_BOOKS_DETECTED"},
		{errors.New("upstream timeout"), http.StatusBadGateway, "vision identification failed"},
	} {
		srvErr := NewServer(
			config.Config{AuthMode: "none", MaxUploadMB: 5, AllowServerGeminiKey: true, GeminiAPIKey: "fake-srv-key"},
			store, failingAnalyzer{err: tc.err}, nil, nil,
		)
		rec := httptest.NewRecorder()
		srvErr.handleQuickIdentify(rec, newQuickIdentifyReq(t, "image", "b.png", pngData))
		if rec.Code != tc.wantCode || !strings.Contains(rec.Body.String(), tc.wantTag) {
			t.Fatalf("quick-identify err=%v got status=%d body=%s, want %d %q", tc.err, rec.Code, rec.Body.String(), tc.wantCode, tc.wantTag)
		}
	}

	// Detailed analyzer returns detected + triage.
	detailed := &mockSingleItemDetailedAnalyzer{
		singleRes: &vision.SingleItemResult{
			Book:   &vision.DetectedBook{Title: "Foundation", Authors: "Isaac Asimov", ItemType: "book"},
			Triage: &vision.SingleItemTriage{Route: "fast_lite", PrimaryMedia: "cover"},
		},
	}
	srvDet := NewServer(
		config.Config{AuthMode: "none", MaxUploadMB: 5, AllowServerGeminiKey: true, GeminiAPIKey: "fake-srv-key"},
		store, detailed, nil, nil,
	)
	recDet := httptest.NewRecorder()
	srvDet.handleQuickIdentify(recDet, newQuickIdentifyReq(t, "image", "b.png", pngData))
	if recDet.Code != http.StatusOK || !strings.Contains(recDet.Body.String(), `"Foundation"`) || !strings.Contains(recDet.Body.String(), `"fast_lite"`) {
		t.Fatalf("detailed quick-identify status=%d body=%s", recDet.Code, recDet.Body.String())
	}
}

func TestHandleEnrichMissingExportAndBackupErrors(t *testing.T) {
	ctx := context.Background()
	store := openTestAPIStore(t)

	// handleEnrichMissing nil Enrich -> 503
	srv := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil)
	rec := httptest.NewRecorder()
	srv.handleEnrichMissing(rec, httptest.NewRequest(http.MethodPost, "/api/enrich/missing", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("enrich missing nil = %d, want 503", rec.Code)
	}

	// handleEnrichMissing rate limit -> 429
	srv.Enrich = enrich.NewService(store, t.TempDir(), "", config.DefaultSummaryModel, nil)
	srv.EnrichLimiter = newUserRateLimiter(0, time.Minute)
	rlRec := httptest.NewRecorder()
	srv.handleEnrichMissing(rlRec, httptest.NewRequest(http.MethodPost, "/api/enrich/missing", nil))
	if rlRec.Code != http.StatusTooManyRequests || !strings.Contains(rlRec.Body.String(), "RATE_LIMITED") {
		t.Fatalf("enrich missing rate limit = %d body=%s", rlRec.Code, rlRec.Body.String())
	}

	// Exports with formula cell & published year + store error propagation
	yr := 2024
	_, err := store.CreateItem(ctx, db.ItemInput{
		Title:         "=HYPERLINK(\"http://evil\")",
		Authors:       "Author One",
		PublishedYear: &yr,
	})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}
	jRec := httptest.NewRecorder()
	srv.handleExportJSON(jRec, httptest.NewRequest(http.MethodGet, "/api/export/json", nil))
	if jRec.Code != http.StatusOK || !strings.Contains(jRec.Header().Get("Content-Disposition"), "shelfbox-export.json") {
		t.Fatalf("export json = %d header=%q", jRec.Code, jRec.Header().Get("Content-Disposition"))
	}

	cRec := httptest.NewRecorder()
	srv.handleExportCSV(cRec, httptest.NewRequest(http.MethodGet, "/api/export/csv", nil))
	if cRec.Code != http.StatusOK || !strings.Contains(cRec.Header().Get("Content-Disposition"), "shelfbox-export.csv") {
		t.Fatalf("export csv = %d", cRec.Code)
	}
	rows, err := csv.NewReader(bytes.NewReader(cRec.Body.Bytes())).ReadAll()
	if err != nil || len(rows) != 2 {
		t.Fatalf("csv rows=%v err=%v", rows, err)
	}
	if !strings.HasPrefix(rows[1][1], "'=") || rows[1][9] != "2024" {
		t.Fatalf("unexpected CSV row: %v", rows[1])
	}

	srvFailList := NewServer(config.Config{AuthMode: "none"}, &failingMetaStore{Store: store, listErr: errors.New("list fail")}, nil, nil, nil)
	fj := httptest.NewRecorder()
	srvFailList.handleExportJSON(fj, httptest.NewRequest(http.MethodGet, "/api/export/json", nil))
	if fj.Code != http.StatusInternalServerError {
		t.Fatalf("export json fail = %d, want 500", fj.Code)
	}
	fc := httptest.NewRecorder()
	srvFailList.handleExportCSV(fc, httptest.NewRequest(http.MethodGet, "/api/export/csv", nil))
	if fc.Code != http.StatusInternalServerError {
		t.Fatalf("export csv fail = %d, want 500", fc.Code)
	}

	// BackupDB rate limit, busy semaphore, and store BackupTo failure.
	srvBackup := NewServer(config.Config{AuthMode: "none", DataDir: t.TempDir()}, store, nil, nil, nil)
	srvBackup.BackupLimiter = newUserRateLimiter(0, time.Minute)
	bRL := httptest.NewRecorder()
	srvBackup.handleBackupDB(bRL, httptest.NewRequest(http.MethodGet, "/api/backup/db", nil))
	if bRL.Code != http.StatusTooManyRequests || !strings.Contains(bRL.Body.String(), "RATE_LIMITED") {
		t.Fatalf("backup rate limit = %d body=%s", bRL.Code, bRL.Body.String())
	}

	srvBackup.BackupLimiter = newUserRateLimiter(10, time.Minute)
	srvBackup.backupSem <- struct{}{}
	srvBackup.backupSem <- struct{}{}
	bBusy := httptest.NewRecorder()
	srvBackup.handleBackupDB(bBusy, httptest.NewRequest(http.MethodGet, "/api/backup/db", nil))
	if bBusy.Code != http.StatusServiceUnavailable || !strings.Contains(bBusy.Body.String(), "BACKUP_BUSY") {
		t.Fatalf("backup busy = %d body=%s", bBusy.Code, bBusy.Body.String())
	}
	<-srvBackup.backupSem
	<-srvBackup.backupSem

	srvFailBackup := NewServer(config.Config{AuthMode: "none", DataDir: t.TempDir()}, &failingMetaStore{Store: store, backupErr: errors.New("backup fail")}, nil, nil, nil)
	bFail := httptest.NewRecorder()
	srvFailBackup.handleBackupDB(bFail, httptest.NewRequest(http.MethodGet, "/api/backup/db", nil))
	if bFail.Code != http.StatusInternalServerError {
		t.Fatalf("backup fail = %d, want 500", bFail.Code)
	}
}

func TestHandleExportEmptyFormulaAndConcurrency(t *testing.T) {
	ctx := context.Background()
	store := openTestAPIStore(t)
	srv := NewServer(config.Config{AuthMode: "none", DataDir: t.TempDir()}, store, nil, nil, nil)

	// Empty DB exports return valid empty JSON array and header-only CSV.
	jRec := httptest.NewRecorder()
	srv.handleExportJSON(jRec, httptest.NewRequest(http.MethodGet, "/api/export/json", nil))
	if jRec.Code != http.StatusOK {
		t.Fatalf("empty export json = %d", jRec.Code)
	}
	var payload struct {
		Items []db.Item `json:"items"`
	}
	if err := json.Unmarshal(jRec.Body.Bytes(), &payload); err != nil || payload.Items == nil || len(payload.Items) != 0 {
		t.Fatalf("unexpected empty export json payload: %s err=%v", jRec.Body.String(), err)
	}

	cRec := httptest.NewRecorder()
	srv.handleExportCSV(cRec, httptest.NewRequest(http.MethodGet, "/api/export/csv", nil))
	if cRec.Code != http.StatusOK {
		t.Fatalf("empty export csv = %d", cRec.Code)
	}
	rows, err := csv.NewReader(bytes.NewReader(cRec.Body.Bytes())).ReadAll()
	if err != nil || len(rows) != 1 {
		t.Fatalf("empty csv rows=%v err=%v", rows, err)
	}

	// sanitizeCSVCell guards formula triggers including leading whitespace, controls, Cf format chars, BOM, and fullwidth prefixes.
	for _, tc := range []struct {
		in   string
		want string
	}{
		{"", ""},
		{"normal title", "normal title"},
		{"Astérix", "Astérix"},
		{"Édition", "Édition"},
		{"=SUM(A1:A2)", "'=SUM(A1:A2)"},
		{"+1+1", "'+1+1"},
		{"-cmd", "'-cmd"},
		{"@import", "'@import"},
		{"  =cmd", "'  =cmd"},
		{"\u00a0=nbsp", "'\u00a0=nbsp"},
		{"\ufeff=evil", "'\ufeff=evil"},
		{"\u200b=zwsp", "'\u200b=zwsp"},
		{"\u200c+zwnj", "'\u200c+zwnj"},
		{"\u200e-lrm", "'\u200e-lrm"},
		{"\u2060@wj", "'\u2060@wj"},
		{"\u00ad=shy", "'\u00ad=shy"},
		{"\tplain", "'\tplain"},
		{"\x7f=del", "'\x7f=del"},
		{"\u0080=c1", "'\u0080=c1"},
		{"\uff1d1+1", "'\uff1d1+1"},
		{"\uff0b1+1", "'\uff0b1+1"},
		{"\uff0d1", "'\uff0d1"},
		{"\uff20import", "'\uff20import"},
	} {
		if got := sanitizeCSVCell(tc.in); got != tc.want {
			t.Fatalf("sanitizeCSVCell(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// Empty JSON export returns non-nil empty arrays for all collections.
	var fullEmpty struct {
		Items     []db.Item     `json:"items"`
		Series    []db.Series   `json:"series"`
		Locations []db.Location `json:"locations"`
		Labels    []db.Label    `json:"labels"`
	}
	if err := json.Unmarshal(jRec.Body.Bytes(), &fullEmpty); err != nil {
		t.Fatalf("decode fullEmpty: %v", err)
	}
	if fullEmpty.Items == nil || fullEmpty.Series == nil || fullEmpty.Locations == nil || fullEmpty.Labels == nil {
		t.Fatalf("expected non-nil empty slices in JSON export, got %s", jRec.Body.String())
	}

	// Canceled context stops listAllItemsForExport cleanly.
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := srv.listAllItemsForExport(cancelCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from listAllItemsForExport, got %v", err)
	}

	// Store errors on locations, series, and labels propagate from handleExportJSON.
	for _, tc := range []struct {
		name string
		st   *failingMetaStore
	}{
		{"locations", &failingMetaStore{Store: store, locErr: errors.New("loc fail")}},
		{"series", &failingMetaStore{Store: store, seriesErr: errors.New("series fail")}},
		{"labels", &failingMetaStore{Store: store, labelErr: errors.New("label fail")}},
	} {
		s := NewServer(config.Config{AuthMode: "none", DataDir: t.TempDir()}, tc.st, nil, nil, nil)
		rec := httptest.NewRecorder()
		s.handleExportJSON(rec, httptest.NewRequest(http.MethodGet, "/api/export/json", nil))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("export json %s err = %d, want 500", tc.name, rec.Code)
		}
	}

	// JSON and CSV exports escape formula-injection prefixes across items, series, locations, and labels without races.
	loc, err := store.CreateLocation(ctx, "=LOC()", "  +desc", "")
	if err != nil {
		t.Fatalf("CreateLocation: %v", err)
	}
	lbl, err := store.CreateLabel(ctx, "@LBL", "#123456")
	if err != nil {
		t.Fatalf("CreateLabel: %v", err)
	}
	if _, err := store.CreateItem(ctx, db.ItemInput{
		Title:        "=HYPERLINK(\"http://evil\")",
		Subtitle:     "\u200b+sub",
		SeriesName:   "-series",
		Authors:      "@author",
		Summary:      "\ufeff=summary",
		Notes:        "  -notes",
		LocationID:   loc.ID,
		LabelIDs:     []string{lbl.ID},
		VolumeNumber: "+1",
	}); err != nil {
		t.Fatalf("CreateItem: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			rec := httptest.NewRecorder()
			if idx%2 == 0 {
				srv.handleExportJSON(rec, httptest.NewRequest(http.MethodGet, "/api/export/json", nil))
				if rec.Code != http.StatusOK {
					t.Errorf("concurrent export json %d status = %d", idx, rec.Code)
					return
				}
				var exp struct {
					Items     []db.Item     `json:"items"`
					Series    []db.Series   `json:"series"`
					Locations []db.Location `json:"locations"`
					Labels    []db.Label    `json:"labels"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &exp); err != nil {
					t.Errorf("decode concurrent export json %d: %v", idx, err)
					return
				}
				if len(exp.Items) != 1 || !strings.HasPrefix(exp.Items[0].Title, "'=") ||
					!strings.HasPrefix(exp.Items[0].Subtitle, "'\u200b+") ||
					!strings.HasPrefix(exp.Items[0].SeriesName, "'-") ||
					!strings.HasPrefix(exp.Items[0].Authors, "'@") ||
					!strings.HasPrefix(exp.Items[0].Summary, "'\ufeff=") ||
					!strings.HasPrefix(exp.Items[0].Notes, "'-") ||
					!strings.HasPrefix(exp.Items[0].VolumeNumber, "'+") ||
					!strings.HasPrefix(exp.Items[0].LocationPath, "'=") ||
					len(exp.Items[0].Labels) != 1 || !strings.HasPrefix(exp.Items[0].Labels[0].Name, "'@") {
					t.Errorf("unsafe JSON export item %d: %+v", idx, exp.Items)
				}
				if len(exp.Series) != 1 || !strings.HasPrefix(exp.Series[0].Name, "'-") {
					t.Errorf("unsafe JSON export series %d: %+v", idx, exp.Series)
				}
				if len(exp.Locations) != 1 || !strings.HasPrefix(exp.Locations[0].Name, "'=") || !strings.HasPrefix(exp.Locations[0].Description, "'+") {
					t.Errorf("unsafe JSON export locations %d: %+v", idx, exp.Locations)
				}
				if len(exp.Labels) != 1 || !strings.HasPrefix(exp.Labels[0].Name, "'@") {
					t.Errorf("unsafe JSON export labels %d: %+v", idx, exp.Labels)
				}
			} else {
				srv.handleExportCSV(rec, httptest.NewRequest(http.MethodGet, "/api/export/csv", nil))
				if rec.Code != http.StatusOK {
					t.Errorf("concurrent export csv %d status = %d", idx, rec.Code)
					return
				}
				parsed, err := csv.NewReader(bytes.NewReader(rec.Body.Bytes())).ReadAll()
				if err != nil || len(parsed) != 2 {
					t.Errorf("concurrent export csv %d rows=%v err=%v", idx, parsed, err)
					return
				}
				if !strings.HasPrefix(parsed[1][1], "'=") || !strings.HasPrefix(parsed[1][2], "'\u200b+") ||
					!strings.HasPrefix(parsed[1][4], "'-") || !strings.HasPrefix(parsed[1][5], "'+") ||
					!strings.HasPrefix(parsed[1][6], "'@") || !strings.HasPrefix(parsed[1][13], "'=") ||
					!strings.HasPrefix(parsed[1][17], "'\ufeff=") {
					t.Errorf("unsafe CSV export row %d: %v", idx, parsed[1])
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestExportEscapingQuotesNewlinesUnicodeAndRace(t *testing.T) {
	t.Run("unicode formula lookalikes and safe prefixes", func(t *testing.T) {
		for _, tc := range []struct {
			in   string
			want string
		}{
			{"\ufe621+1", "'\ufe621+1"},
			{"\ufe631", "'\ufe631"},
			{"\ufe66SUM(A1)", "'\ufe66SUM(A1)"},
			{"\ufe6bimport", "'\ufe6bimport"},
			{"\u221210", "'\u221210"},
			{"  \r\n=1+1", "'  \r\n=1+1"},
			{" \u202e\uff1dcmd", "' \u202e\uff1dcmd"},
			{"\ufeffSafe title", "\ufeffSafe title"},
			{"\u00a0Safe NBSP", "\u00a0Safe NBSP"},
			{"日本語タイトル 📚", "日本語タイトル 📚"},
			{"مرحبا بالعالم", "مرحبا بالعالم"},
			{"\"Quoted\", line1\nline2", "\"Quoted\", line1\nline2"},
		} {
			if got := sanitizeCSVCell(tc.in); got != tc.want {
				t.Fatalf("sanitizeCSVCell(%q) = %q, want %q", tc.in, got, tc.want)
			}
		}
	})

	t.Run("quotes newlines and unicode round-trip cleanly under race", func(t *testing.T) {
		ctx := context.Background()
		store := openTestAPIStore(t)
		srv := NewServer(config.Config{AuthMode: "none", DataDir: t.TempDir()}, store, nil, nil, nil)

		title := "Book \"One\", Vol. 1"
		subtitle := "Line 1\r\nLine 2\nLine 3"
		authors := "Jean-Luc, 日本語, مرحبا 📚"
		summary := "Has \"quotes\", commas, line\u2028sep\u2029par and \u2212minus"
		notes := "\ufe66SUM(A1:A2)"

		if _, err := store.CreateItem(ctx, db.ItemInput{
			Title:    title,
			Subtitle: subtitle,
			Authors:  authors,
			Summary:  summary,
			Notes:    notes,
		}); err != nil {
			t.Fatalf("CreateItem: %v", err)
		}

		// encoding/csv normalizes embedded CRLF to LF when decoding quoted fields.
		wantCSVSubtitle := "Line 1\nLine 2\nLine 3"

		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				rec := httptest.NewRecorder()
				if idx%2 == 0 {
					srv.handleExportJSON(rec, httptest.NewRequest(http.MethodGet, "/api/export/json", nil))
					if rec.Code != http.StatusOK {
						t.Errorf("export json %d status = %d", idx, rec.Code)
						return
					}
					if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
						t.Errorf("export json %d content-type = %q", idx, ct)
					}
					var exp struct {
						Items []db.Item `json:"items"`
					}
					if err := json.Unmarshal(rec.Body.Bytes(), &exp); err != nil {
						t.Errorf("decode export json %d: %v", idx, err)
						return
					}
					if len(exp.Items) != 1 {
						t.Errorf("expected 1 item, got %d", len(exp.Items))
						return
					}
					it := exp.Items[0]
					if it.Title != title || it.Subtitle != subtitle || it.Authors != authors || it.Summary != summary || it.Notes != "'"+notes {
						t.Errorf("JSON export round-trip mismatch: %+v", it)
					}
				} else {
					srv.handleExportCSV(rec, httptest.NewRequest(http.MethodGet, "/api/export/csv", nil))
					if rec.Code != http.StatusOK {
						t.Errorf("export csv %d status = %d", idx, rec.Code)
						return
					}
					if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/csv") {
						t.Errorf("export csv %d content-type = %q", idx, ct)
					}
					parsed, err := csv.NewReader(bytes.NewReader(rec.Body.Bytes())).ReadAll()
					if err != nil || len(parsed) != 2 {
						t.Errorf("csv parse %d rows=%v err=%v", idx, parsed, err)
						return
					}
					row := parsed[1]
					if row[1] != title || row[2] != wantCSVSubtitle || row[6] != authors || row[17] != summary {
						t.Errorf("CSV export round-trip mismatch: row=%q", row)
					}
				}
			}(i)
		}
		close(start)
		wg.Wait()
	})
}

func TestPass2MetaSecurityRegressions(t *testing.T) {
	// 1. P2-M4: pipe, fullwidth pipe, and invalid leading UTF-8 bytes before formula prefixes.
	for _, tc := range []struct {
		in   string
		want string
	}{
		{"|cmd|'/C calc'!A0", "'|cmd|'/C calc'!A0"},
		{"\uff5ccmd", "'\uff5ccmd"},
		{" \t|calc", "' \t|calc"},
		{"\xff=1+1", "'\xff=1+1"},
		{"\xc0\xaf+1", "'\xc0\xaf+1"},
		{"normal title", "normal title"},
	} {
		if got := sanitizeCSVCell(tc.in); got != tc.want {
			t.Errorf("sanitizeCSVCell(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// 2. P2-M5, P2-M6, P2-L1, P2-L3, P2-L4, P2-L5 on API handlers.
	store := openTestAPIStore(t)
	srv := NewServer(config.Config{
		AuthMode:             "firebase",
		AllowServerGeminiKey: true,
		GeminiAPIKey:         "srv-key",
		DataDir:              t.TempDir(),
	}, store, failingAnalyzer{err: errors.New("secret upstream internal host:1234")}, nil, nil)

	// P2-L1: location ID and field length bounds.
	reqBadLoc := httptest.NewRequest(http.MethodPost, "/api/locations", strings.NewReader(`{"name":"`+strings.Repeat("a", maxLocationNameLen+1)+`"}`))
	recBadLoc := httptest.NewRecorder()
	srv.handleCreateLocation(recBadLoc, reqBadLoc)
	if recBadLoc.Code != http.StatusBadRequest {
		t.Fatalf("oversized location name = %d, want 400", recBadLoc.Code)
	}
	reqBadLocID := httptest.NewRequest(http.MethodDelete, "/api/locations/bad%20id", nil)
	reqBadLocID.SetPathValue("id", "bad id")
	recBadLocID := httptest.NewRecorder()
	srv.handleDeleteLocation(recBadLocID, reqBadLocID)
	if recBadLocID.Code != http.StatusBadRequest {
		t.Fatalf("invalid location id = %d, want 400", recBadLocID.Code)
	}

	// P2-L5: preferred_language validation.
	reqBadLang := httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(`{"preferred_language":"not a valid lang tag!!!"}`))
	recBadLang := httptest.NewRecorder()
	srv.handlePutSettings(recBadLang, reqBadLang)
	if recBadLang.Code != http.StatusBadRequest || !strings.Contains(recBadLang.Body.String(), "INVALID_LANGUAGE") {
		t.Fatalf("invalid preferred_language = %d body=%s", recBadLang.Code, recBadLang.Body.String())
	}

	// P2-M6: lookup query bounds and rate limiter.
	reqLongLookup := httptest.NewRequest(http.MethodGet, "/api/lookup?title="+strings.Repeat("x", maxQueryParamLen+1), nil)
	recLongLookup := httptest.NewRecorder()
	srv.handleLookup(recLongLookup, reqLongLookup)
	if recLongLookup.Code != http.StatusBadRequest {
		t.Fatalf("oversized lookup title = %d, want 400", recLongLookup.Code)
	}
	srv.LookupLimiter = newUserRateLimiter(1, time.Minute)
	recL1 := httptest.NewRecorder()
	srv.handleLookup(recL1, httptest.NewRequest(http.MethodGet, "/api/lookup?title=ok", nil))
	recL2 := httptest.NewRecorder()
	srv.handleLookup(recL2, httptest.NewRequest(http.MethodGet, "/api/lookup?title=ok", nil))
	if recL1.Code != http.StatusOK || recL2.Code != http.StatusTooManyRequests {
		t.Fatalf("lookup limiter = (%d,%d), want (200,429)", recL1.Code, recL2.Code)
	}

	// P2-M6: export rate limiter.
	srv.ExportLimiter = newUserRateLimiter(1, time.Hour)
	recE1 := httptest.NewRecorder()
	srv.handleExportCSV(recE1, httptest.NewRequest(http.MethodGet, "/api/export/csv", nil))
	recE2 := httptest.NewRecorder()
	srv.handleExportJSON(recE2, httptest.NewRequest(http.MethodGet, "/api/export/json", nil))
	if recE1.Code != http.StatusOK || recE2.Code != http.StatusTooManyRequests {
		t.Fatalf("export limiter = (%d,%d), want (200,429)", recE1.Code, recE2.Code)
	}

	// P2-M5: handleQuickIdentify does not leak raw vision error text.
	ct, body := buildMultipartBytes(t, "image", "cover.jpg", makeTinyJPEG(t, 16, 16, 1))
	reqQI := httptest.NewRequest(http.MethodPost, "/api/quick-identify", bytes.NewReader(body))
	reqQI.Header.Set("Content-Type", ct)
	reqQI = reqQI.WithContext(verifiedUserCtx("u-qi", "qi@example.com"))
	recQI := httptest.NewRecorder()
	srv.handleQuickIdentify(recQI, reqQI)
	if recQI.Code != http.StatusBadGateway || strings.Contains(recQI.Body.String(), "secret upstream") {
		t.Fatalf("quick-identify leaked or wrong status: %d body=%s", recQI.Code, recQI.Body.String())
	}

	// P2-L3: unverified email rejected on handleEnrichMissing when using server key.
	srv.Enrich = &enrich.Service{}
	unverifiedCtx := auth.WithUser(db.WithUserID(context.Background(), "u-unver"), &auth.User{UID: "u-unver", Email: "u@example.com", EmailVerified: false})
	reqEM := httptest.NewRequest(http.MethodPost, "/api/enrich/missing", nil).WithContext(unverifiedCtx)
	recEM := httptest.NewRecorder()
	srv.handleEnrichMissing(recEM, reqEM)
	if recEM.Code != http.StatusForbidden || !strings.Contains(recEM.Body.String(), "EMAIL_NOT_VERIFIED") {
		t.Fatalf("unverified enrich/missing = %d body=%s, want 403 EMAIL_NOT_VERIFIED", recEM.Code, recEM.Body.String())
	}

	// P2-L4: non-sqlite backend returns 501 before creating backup temp dirs.
	srvNonSQLite := NewServer(config.Config{DataDir: "/nonexistent/readonly/path"}, &nonSQLiteBackendStore{Store: store}, nil, nil, nil)
	recBk := httptest.NewRecorder()
	srvNonSQLite.handleBackupDB(recBk, httptest.NewRequest(http.MethodGet, "/api/backup/db", nil))
	if recBk.Code != http.StatusNotImplemented {
		t.Fatalf("non-sqlite backup = %d body=%s, want 501", recBk.Code, recBk.Body.String())
	}
}

type nonSQLiteBackendStore struct {
	db.Store
}

func (n *nonSQLiteBackendStore) Backend() string { return "firestore" }

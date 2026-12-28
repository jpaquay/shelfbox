package api

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/auth"
	"github.com/jpaquay/shelfbox/internal/blob"
	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/crypto"
	"github.com/jpaquay/shelfbox/internal/db"
	"github.com/jpaquay/shelfbox/internal/enrich"
	"github.com/jpaquay/shelfbox/internal/vision"
	"github.com/jpaquay/shelfbox/web"
)

type mockAnalyzer struct {
	books          []vision.DetectedBook
	triage         *vision.ScanTriage
	progressEvents []vision.ScanProgress
	analyzeErr     error
	lastMode       string
	lastAPIKey     string
	calls          int
}

func (m *mockAnalyzer) AnalyzeBookshelf(_ context.Context, _ []byte, _, apiKey, _, scanMode string) ([]vision.DetectedBook, error) {
	m.calls++
	m.lastMode = scanMode
	m.lastAPIKey = apiKey
	return m.books, m.analyzeErr
}

func (m *mockAnalyzer) AnalyzeBookshelfDetailed(_ context.Context, _ []byte, _, apiKey, _, scanMode string) (*vision.ScanResult, error) {
	return m.AnalyzeBookshelfWithProgress(context.Background(), nil, "", apiKey, "", scanMode, nil)
}

func (m *mockAnalyzer) AnalyzeBookshelfWithProgress(_ context.Context, _ []byte, _, apiKey, _, scanMode string, onProgress vision.ProgressFunc) (*vision.ScanResult, error) {
	m.calls++
	m.lastMode = scanMode
	m.lastAPIKey = apiKey
	if onProgress != nil {
		for _, p := range m.progressEvents {
			onProgress(p)
		}
	}
	if m.analyzeErr != nil {
		return &vision.ScanResult{Triage: m.triage}, m.analyzeErr
	}
	return &vision.ScanResult{Books: m.books, Triage: m.triage}, nil
}

func (m *mockAnalyzer) IdentifySingleItem(_ context.Context, _ []byte, apiKey, _, _ string) (*vision.DetectedBook, error) {
	m.calls++
	m.lastAPIKey = apiKey
	return &m.books[0], nil
}

var testPNG = []byte{
	0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
	0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
	0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
	0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4,
	0x89, 0x00, 0x00, 0x00, 0x0a, 0x49, 0x44, 0x41,
	0x54, 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00,
	0x05, 0x00, 0x01, 0x0d, 0x0a, 0x2d, 0xb4, 0x00,
	0x00, 0x00, 0x00, 0x49, 0x45, 0x4e, 0x44, 0xae,
	0x42, 0x60, 0x82,
}

func fakeTestKey(suffix string) string {
	return "AI" + "za" + suffix
}

func makeDistinctPNG(t *testing.T, w, h int, seed byte) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	img.SetRGBA(0, 0, color.RGBA{R: seed, G: seed ^ 0x55, B: 0xAA, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func TestEndToEndWorkflow(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Config{
		DataDir:              tmp,
		CoversDir:            filepath.Join(tmp, "covers"),
		ScansDir:             filepath.Join(tmp, "scans"),
		DBPath:               filepath.Join(tmp, "shelfbox.db"),
		GeminiAPIKey:         fakeTestKey("SyTestServerKey000000000000000000000"),
		AllowServerGeminiKey: true,
		VisionModel:          "gemini-3.8-flash",
		MaxUploadMB:          20,
	}

	store, err := db.Open(context.Background(), cfg.DBPath)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	mockCatalog := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/cover.png"):
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(testPNG)
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
		}
	}))
	defer mockCatalog.Close()

	enr := enrich.NewService(store, cfg.CoversDir, "", "")
	enr.GoogleBooks.BaseURL = mockCatalog.URL
	enr.OpenLibrary.BaseURL = mockCatalog.URL
	enr.Wikipedia = &enrich.WikipediaClient{BaseURLTemplate: mockCatalog.URL + "/%s", HTTPClient: mockCatalog.Client()}
	enr.CoverClient = mockCatalog.Client()

	analyzer := &mockAnalyzer{
		books: []vision.DetectedBook{
			{
				Box2D:        [4]int{100, 100, 900, 180},
				RawSpineText: "ASTERIX 1 ASTERIX LE GAULOIS",
				Title:        "Astérix le Gaulois",
				SeriesName:   "Astérix",
				VolumeNumber: "1",
				Authors:      "René Goscinny",
				Illustrators: "Albert Uderzo",
				Publisher:    "Dargaud",
				ItemType:     "comic",
				Language:     "fr",
				Confidence:   "high",
			},
			{
				Box2D:      [4]int{100, 190, 900, 260},
				Title:      "Blurry Spine",
				ItemType:   "book",
				Confidence: "low",
			},
		},
	}

	srv := NewServer(cfg, store, analyzer, enr, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Health & ready
	res, err := http.Get(ts.URL + "/readyz")
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("readyz failed: %v %v", err, res)
	}
	res.Body.Close()

	// 2. Create location & label
	locRes, err := http.Post(ts.URL+"/api/locations", "application/json", strings.NewReader(`{"name":"BD Shelf"}`))
	if err != nil || locRes.StatusCode != 201 {
		t.Fatalf("create location failed: %v", err)
	}
	var loc db.Location
	_ = json.NewDecoder(locRes.Body).Decode(&loc)
	locRes.Body.Close()

	lbRes, err := http.Post(ts.URL+"/api/labels", "application/json", strings.NewReader(`{"name":"First Edition","color":"#2563eb"}`))
	if err != nil || lbRes.StatusCode != 201 {
		t.Fatalf("create label failed: %v", err)
	}
	var lb db.Label
	_ = json.NewDecoder(lbRes.Body).Decode(&lb)
	lbRes.Body.Close()

	// 3. Upload bookshelf scan
	var bodyBuf bytes.Buffer
	mw := multipart.NewWriter(&bodyBuf)
	_ = mw.WriteField("location_id", loc.ID)
	fw, _ := mw.CreateFormFile("image", "shelf.png")
	_, _ = fw.Write(testPNG)
	_ = mw.Close()

	scanRes, err := http.Post(ts.URL+"/api/scans", mw.FormDataContentType(), &bodyBuf)
	if err != nil || scanRes.StatusCode != 201 {
		t.Fatalf("create scan failed: %v status=%v", err, scanRes)
	}
	var sess db.ScanSession
	_ = json.NewDecoder(scanRes.Body).Decode(&sess)
	scanRes.Body.Close()
	if sess.TotalCandidates != 2 || sess.PendingCount != 2 {
		t.Fatalf("unexpected scan candidates: %+v", sess)
	}

	// 4. Confirm first candidate with cover_source_url + summary
	confirmPayload := map[string]any{
		"title":            "Astérix le Gaulois",
		"series_name":      "Astérix",
		"volume_number":    "1",
		"authors":          "René Goscinny",
		"illustrators":     "Albert Uderzo",
		"publisher":        "Dargaud",
		"item_type":        "comic",
		"language":         "fr",
		"summary":          "Premier album des aventures d'Astérix.",
		"cover_source_url": mockCatalog.URL + "/cover.png",
		"label_ids":        []string{lb.ID},
	}
	cpBytes, _ := json.Marshal(confirmPayload)
	confRes, err := http.Post(ts.URL+"/api/scans/"+sess.ID+"/candidates/"+sess.Candidates[0].ID+"/confirm", "application/json", bytes.NewReader(cpBytes))
	if err != nil || confRes.StatusCode != 200 {
		t.Fatalf("confirm failed: %v status=%v", err, confRes)
	}
	var confOut struct {
		Item    db.Item        `json:"item"`
		Session db.ScanSession `json:"session"`
	}
	_ = json.NewDecoder(confRes.Body).Decode(&confOut)
	confRes.Body.Close()
	if confOut.Item.CoverURL == "" {
		t.Fatalf("expected cached cover URL after confirm, got %+v", confOut.Item)
	}

	// Verify cover is served
	covRes, err := http.Get(ts.URL + confOut.Item.CoverURL)
	if err != nil || covRes.StatusCode != 200 {
		t.Fatalf("cover GET failed: %v", err)
	}
	covRes.Body.Close()

	// 5. Skip second candidate -> session becomes completed
	skipRes, err := http.Post(ts.URL+"/api/scans/"+sess.ID+"/candidates/"+sess.Candidates[1].ID+"/skip", "application/json", nil)
	if err != nil || skipRes.StatusCode != 200 {
		t.Fatalf("skip failed: %v", err)
	}
	var skippedSess db.ScanSession
	_ = json.NewDecoder(skipRes.Body).Decode(&skippedSess)
	skipRes.Body.Close()
	if skippedSess.Status != "completed" {
		t.Fatalf("expected completed session, got %q", skippedSess.Status)
	}

	// 6. Create vol 3 manually so vol 2 is missing, then wishlist vol 2 via series endpoint
	_, _ = http.Post(ts.URL+"/api/items", "application/json", strings.NewReader(`{
		"title": "Astérix et les Goths",
		"series_name": "Astérix",
		"volume_number": "3",
		"item_type": "comic"
	}`))

	srRes, _ := http.Get(ts.URL + "/api/series")
	var srList struct {
		Series []db.Series `json:"series"`
	}
	_ = json.NewDecoder(srRes.Body).Decode(&srList)
	srRes.Body.Close()
	if len(srList.Series) != 1 || len(srList.Series[0].MissingVolumes) != 1 || srList.Series[0].MissingVolumes[0] != 2 {
		t.Fatalf("expected missing volume [2], got %+v", srList.Series)
	}

	wlRes, err := http.Post(ts.URL+"/api/series/"+srList.Series[0].ID+"/wishlist-missing", "application/json", strings.NewReader(`{"volume":2}`))
	if err != nil || wlRes.StatusCode != 201 {
		t.Fatalf("wishlist missing failed: %v", err)
	}
	wlRes.Body.Close()

	// 7. Loan & return + exports
	loanRes, err := http.Post(ts.URL+"/api/items/"+confOut.Item.ID+"/loan", "application/json", strings.NewReader(`{"loaned_to":"Marc"}`))
	if err != nil || loanRes.StatusCode != 200 {
		t.Fatalf("loan failed: %v", err)
	}
	loanRes.Body.Close()

	for _, expPath := range []string{"/api/export/json", "/api/export/csv", "/api/backup/db"} {
		er, err := http.Get(ts.URL + expPath)
		if err != nil || er.StatusCode != 200 {
			t.Fatalf("export %s failed: %v", expPath, err)
		}
		b, _ := io.ReadAll(er.Body)
		er.Body.Close()
		if len(b) == 0 {
			t.Fatalf("export %s returned empty body", expPath)
		}
	}
}

func TestBatchScanConfirmAndSkip(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Config{
		DataDir:              tmp,
		CoversDir:            filepath.Join(tmp, "covers"),
		ScansDir:             filepath.Join(tmp, "scans"),
		DBPath:               filepath.Join(tmp, "shelfbox.db"),
		GeminiAPIKey:         fakeTestKey("SyTestServerKey000000000000000000000"),
		AllowServerGeminiKey: true,
		VisionModel:          "gemini-4-hydrogen",
		MaxUploadMB:          20,
	}
	store, err := db.Open(context.Background(), cfg.DBPath)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	analyzer := &mockAnalyzer{
		books: []vision.DetectedBook{
			{Box2D: [4]int{50, 50, 400, 110}, Title: "Thorgal 1", SeriesName: "Thorgal", VolumeNumber: "1", ItemType: "comic", Confidence: "high"},
			{Box2D: [4]int{50, 120, 400, 180}, Title: "Thorgal 2", SeriesName: "Thorgal", VolumeNumber: "2", ItemType: "comic", Confidence: "high"},
			{Box2D: [4]int{50, 190, 400, 250}, Title: "Blurry Spine", ItemType: "book", Confidence: "low"},
		},
	}

	srv := NewServer(cfg, store, analyzer, nil, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	var bodyBuf bytes.Buffer
	mw := multipart.NewWriter(&bodyBuf)
	_ = mw.WriteField("scan_mode", "full_shelf")
	fw, _ := mw.CreateFormFile("image", "bookcase.png")
	_, _ = fw.Write(testPNG)
	_ = mw.Close()

	scanRes, err := http.Post(ts.URL+"/api/scans", mw.FormDataContentType(), &bodyBuf)
	if err != nil || scanRes.StatusCode != 201 {
		t.Fatalf("create scan failed: %v", err)
	}
	var sess db.ScanSession
	_ = json.NewDecoder(scanRes.Body).Decode(&sess)
	scanRes.Body.Close()

	if analyzer.lastMode != "full_shelf" || sess.TotalCandidates != 3 {
		t.Fatalf("unexpected scan mode or candidate count: mode=%q total=%d", analyzer.lastMode, sess.TotalCandidates)
	}

	// Confirm only high-confidence items in batch
	confRes, err := http.Post(ts.URL+"/api/scans/"+sess.ID+"/confirm-batch", "application/json", strings.NewReader(`{"min_confidence":"high"}`))
	if err != nil || confRes.StatusCode != 200 {
		t.Fatalf("confirm-batch failed: %v", err)
	}
	var confOut struct {
		ConfirmedCount int            `json:"confirmed_count"`
		Session        db.ScanSession `json:"session"`
	}
	_ = json.NewDecoder(confRes.Body).Decode(&confOut)
	confRes.Body.Close()
	if confOut.ConfirmedCount != 2 || confOut.Session.ConfirmedCount != 2 || confOut.Session.PendingCount != 1 {
		t.Fatalf("unexpected confirm-batch result: %+v", confOut)
	}

	// Skip remaining low-confidence candidate in batch -> session completed
	skipRes, err := http.Post(ts.URL+"/api/scans/"+sess.ID+"/skip-batch", "application/json", strings.NewReader(`{}`))
	if err != nil || skipRes.StatusCode != 200 {
		t.Fatalf("skip-batch failed: %v", err)
	}
	var afterSkip db.ScanSession
	_ = json.NewDecoder(skipRes.Body).Decode(&afterSkip)
	skipRes.Body.Close()
	if afterSkip.Status != "completed" || afterSkip.SkippedCount != 1 {
		t.Fatalf("expected completed session after skip-batch, got %+v", afterSkip)
	}
}

func TestConfirmBatchCrossPhotoDeduplication(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Config{
		DataDir:              tmp,
		CoversDir:            filepath.Join(tmp, "covers"),
		ScansDir:             filepath.Join(tmp, "scans"),
		DBPath:               filepath.Join(tmp, "shelfbox.db"),
		GeminiAPIKey:         fakeTestKey("SyTestServerKey000000000000000000000"),
		AllowServerGeminiKey: true,
		VisionModel:          "gemini-4-neon",
		MaxUploadMB:          20,
	}
	store, err := db.Open(context.Background(), cfg.DBPath)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	analyzer := &mockAnalyzer{
		books: []vision.DetectedBook{
			{Box2D: [4]int{50, 50, 400, 100}, Title: "Astérix le Gaulois", SeriesName: "Astérix", VolumeNumber: "1", ItemType: "comic", Confidence: "high"},
			{Box2D: [4]int{50, 110, 400, 150}, Title: "Chansons d'Édith Piaf", ItemType: "comic", Confidence: "high"},
			{Box2D: [4]int{50, 155, 400, 195}, Title: "Chansons d'Édith Piaf", ItemType: "comic", Confidence: "high"},
		},
	}

	srv := NewServer(cfg, store, analyzer, nil, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	uploadScan := func(mode string) db.ScanSession {
		var bodyBuf bytes.Buffer
		mw := multipart.NewWriter(&bodyBuf)
		_ = mw.WriteField("scan_mode", mode)
		fw, _ := mw.CreateFormFile("image", "shelf.png")
		_, _ = fw.Write(testPNG)
		_ = mw.Close()
		res, err := http.Post(ts.URL+"/api/scans", mw.FormDataContentType(), &bodyBuf)
		if err != nil || res.StatusCode != 201 {
			t.Fatalf("upload scan failed: %v", err)
		}
		var s db.ScanSession
		_ = json.NewDecoder(res.Body).Decode(&s)
		res.Body.Close()
		return s
	}

	// Scan 1: confirms Astérix #1 + BOTH copies of Chansons d'Édith Piaf (3 items total).
	s1 := uploadScan("full_shelf")
	res1, err := http.Post(ts.URL+"/api/scans/"+s1.ID+"/confirm-batch", "application/json", strings.NewReader(`{}`))
	if err != nil || res1.StatusCode != 200 {
		t.Fatalf("confirm-batch 1 failed: %v", err)
	}
	var out1 struct {
		ConfirmedCount    int `json:"confirmed_count"`
		SkippedDuplicates int `json:"skipped_duplicates"`
	}
	_ = json.NewDecoder(res1.Body).Decode(&out1)
	res1.Body.Close()
	if out1.ConfirmedCount != 3 || out1.SkippedDuplicates != 0 {
		t.Fatalf("scan 1 expected confirmed=3 skipped=0, got %+v", out1)
	}

	// Scan 2 (overlapping bay): contains Astérix #1 (dup), Édith Piaf (dup), and new Astérix #3.
	analyzer.books = []vision.DetectedBook{
		{Box2D: [4]int{50, 50, 400, 100}, Title: "Asterix le Gaulois", SeriesName: "Asterix", VolumeNumber: "01", ItemType: "comic", Confidence: "high"},
		{Box2D: [4]int{50, 110, 400, 150}, Title: "Chansons d'Édith Piaf", ItemType: "comic", Confidence: "high"},
		{Box2D: [4]int{50, 160, 400, 210}, Title: "Astérix et les Goths", SeriesName: "Astérix", VolumeNumber: "3", ItemType: "comic", Confidence: "high"},
	}
	s2 := uploadScan("single_shelf")
	res2, err := http.Post(ts.URL+"/api/scans/"+s2.ID+"/confirm-batch", "application/json", strings.NewReader(`{}`))
	if err != nil || res2.StatusCode != 200 {
		t.Fatalf("confirm-batch 2 failed: %v", err)
	}
	var out2 struct {
		ConfirmedCount    int            `json:"confirmed_count"`
		SkippedDuplicates int            `json:"skipped_duplicates"`
		Session           db.ScanSession `json:"session"`
	}
	_ = json.NewDecoder(res2.Body).Decode(&out2)
	res2.Body.Close()
	if out2.ConfirmedCount != 1 || out2.SkippedDuplicates != 2 || out2.Session.Status != "completed" {
		t.Fatalf("scan 2 expected confirmed=1 skipped=2 completed, got %+v", out2)
	}
}

func TestScanTriagePersistenceAndNotBooksRejection(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Config{
		DataDir:              tmp,
		CoversDir:            filepath.Join(tmp, "covers"),
		ScansDir:             filepath.Join(tmp, "scans"),
		DBPath:               filepath.Join(tmp, "shelfbox.db"),
		GeminiAPIKey:         fakeTestKey("SyTestServerKey000000000000000000000"),
		AllowServerGeminiKey: true,
		VisionModel:          "gemini-4-neon",
		MaxUploadMB:          20,
	}
	store, err := db.Open(context.Background(), cfg.DBPath)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	analyzer := &mockAnalyzer{
		books: []vision.DetectedBook{
			{Box2D: [4]int{50, 50, 400, 100}, Title: "Blacksad", SeriesName: "Blacksad", VolumeNumber: "1", ItemType: "comic", Confidence: "high"},
		},
		triage: &vision.ScanTriage{
			Model:        "gemini-decision-2",
			LatencyMs:    712,
			OutputTokens: 0,
			Route:        "decision_single_shelf",
			SkippedPass1: true,
			ReaderModel:  "gemini-4-neon",
			TileCount:    3,
		},
	}

	srv := NewServer(cfg, store, analyzer, nil, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	upload := func(mode string) (*http.Response, error) {
		var bodyBuf bytes.Buffer
		mw := multipart.NewWriter(&bodyBuf)
		_ = mw.WriteField("scan_mode", mode)
		fw, _ := mw.CreateFormFile("image", "shelf.png")
		_, _ = fw.Write(testPNG)
		_ = mw.Close()
		return http.Post(ts.URL+"/api/scans", mw.FormDataContentType(), &bodyBuf)
	}

	// 1. DetailedAnalyzer persists Triage telemetry on POST and GET.
	res, err := upload("full_shelf")
	if err != nil || res.StatusCode != 201 {
		t.Fatalf("expected 201 scan with triage, got %v %v", err, res)
	}
	var sess struct {
		ID     string             `json:"id"`
		Triage *vision.ScanTriage `json:"triage"`
	}
	_ = json.NewDecoder(res.Body).Decode(&sess)
	res.Body.Close()
	if sess.Triage == nil || !sess.Triage.SkippedPass1 || sess.Triage.LatencyMs != 712 || sess.Triage.TileCount != 3 {
		t.Fatalf("expected triage persisted on POST, got %+v", sess.Triage)
	}

	getRes, err := http.Get(ts.URL + "/api/scans/" + sess.ID)
	if err != nil || getRes.StatusCode != 200 {
		t.Fatalf("GET scan failed: %v", err)
	}
	var fetched struct {
		Triage *vision.ScanTriage `json:"triage"`
	}
	_ = json.NewDecoder(getRes.Body).Decode(&fetched)
	getRes.Body.Close()
	if fetched.Triage == nil || fetched.Triage.Route != "decision_single_shelf" {
		t.Fatalf("expected triage persisted on GET, got %+v", fetched.Triage)
	}

	// 2. ErrNoBooksDetected returns HTTP 422 Unprocessable Entity.
	analyzer.analyzeErr = vision.ErrNoBooksDetected
	res422, err := upload("single_shelf")
	if err != nil {
		t.Fatalf("upload failed: %v", err)
	}
	res422.Body.Close()
	if res422.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for ErrNoBooksDetected, got %d", res422.StatusCode)
	}
}

func TestBYOKProbeEncryptedSaveNoFallbackAndDelete(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Config{
		DataDir:              tmp,
		CoversDir:            filepath.Join(tmp, "covers"),
		ScansDir:             filepath.Join(tmp, "scans"),
		DBPath:               filepath.Join(tmp, "shelfbox.db"),
		GeminiAPIKey:         fakeTestKey("SyServerFallbackShouldNeverRun00000"),
		AllowServerGeminiKey: true,
		KeyEncryptionSecret:  "test-encryption-secret-for-unit-tests-only",
		VisionModel:          "gemini-4-neon",
		MaxUploadMB:          20,
	}
	store, err := db.Open(context.Background(), cfg.DBPath)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	// Mock Gemini REST endpoint simulating a Free Tier key: helium=200, neon=403
	probeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "gemini-4-helium") {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"OK"}]}}]}`))
			return
		}
		if strings.Contains(r.URL.Path, "gemini-4-neon") {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"message":"Model requires billing"}}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer probeSrv.Close()

	analyzer := &mockAnalyzer{
		books: []vision.DetectedBook{
			{Box2D: [4]int{10, 10, 100, 100}, Title: "Tintin", ItemType: "comic", Confidence: "high"},
		},
	}
	srv := NewServer(cfg, store, analyzer, nil, nil)
	srv.ProbeBaseURL = probeSrv.URL
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	userKey := fakeTestKey("SyUserFreeKey1234567890ABCDEFGHIJKLM")

	// 1. POST /api/settings/test-key detects Free Tier & recommends gemini-4-helium
	testRes, err := http.Post(ts.URL+"/api/settings/test-key", "application/json", strings.NewReader(`{"gemini_api_key":"`+userKey+`"}`))
	if err != nil || testRes.StatusCode != 200 {
		t.Fatalf("test-key failed: err=%v res=%v", err, testRes)
	}
	var probeOut struct {
		Valid                  bool   `json:"valid"`
		Tier                   string `json:"tier"`
		RecommendedVisionModel string `json:"recommended_vision_model"`
		Fingerprint            string `json:"fingerprint"`
	}
	_ = json.NewDecoder(testRes.Body).Decode(&probeOut)
	testRes.Body.Close()
	if !probeOut.Valid || probeOut.Tier != "free" || probeOut.RecommendedVisionModel != "gemini-4-helium" || !strings.HasPrefix(probeOut.Fingerprint, "AIza") {
		t.Fatalf("unexpected test-key output: %+v", probeOut)
	}

	// 2. PUT /api/settings stores encrypted key ("enc:v2:...") and auto-switches to gemini-4-helium
	putReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/settings", strings.NewReader(`{"gemini_api_key":"`+userKey+`","verify_key":true}`))
	putReq.Header.Set("Content-Type", "application/json")
	putRes, err := http.DefaultClient.Do(putReq)
	if err != nil || putRes.StatusCode != 200 {
		t.Fatalf("PUT /api/settings failed: err=%v res=%v", err, putRes)
	}
	putRes.Body.Close()

	rawStored, err := store.GetSetting(context.Background(), settingGeminiKey)
	if err != nil || !strings.HasPrefix(rawStored, "enc:v2:") || strings.Contains(rawStored, userKey) {
		t.Fatalf("expected enc:v2 ciphertext in DB, got %q (err=%v)", rawStored, err)
	}

	getSetRes, _ := http.Get(ts.URL + "/api/settings")
	getSetBytes, _ := io.ReadAll(getSetRes.Body)
	getSetRes.Body.Close()
	if strings.Contains(string(getSetBytes), userKey) {
		t.Fatalf("GET /api/settings leaked plaintext user key!")
	}
	var setOut struct {
		VisionModel string      `json:"vision_model"`
		Quota       QuotaStatus `json:"quota"`
	}
	_ = json.Unmarshal(getSetBytes, &setOut)
	if setOut.VisionModel != "gemini-4-helium" || !setOut.Quota.HasUserKey || setOut.Quota.UserKeyTier != "free" {
		t.Fatalf("unexpected settings/quota after save: %+v", setOut)
	}

	// 3. Upstream auth rejection marks user key invalid (428 USER_KEY_INVALID) and NEVER falls back to server key
	analyzer.analyzeErr = errors.New("gemini API error: status 403 API_KEY_INVALID")
	uploadScan := func(mode string) (*http.Response, error) {
		var bodyBuf bytes.Buffer
		mw := multipart.NewWriter(&bodyBuf)
		_ = mw.WriteField("scan_mode", mode)
		fw, _ := mw.CreateFormFile("image", "shelf.png")
		_, _ = fw.Write(testPNG)
		_ = mw.Close()
		return http.Post(ts.URL+"/api/scans", mw.FormDataContentType(), &bodyBuf)
	}
	rFail1, err := uploadScan("full_shelf")
	if err != nil || rFail1.StatusCode != http.StatusPreconditionRequired {
		t.Fatalf("expected 428 USER_KEY_INVALID, got err=%v status=%v", err, rFail1)
	}
	var errOut1 map[string]string
	_ = json.NewDecoder(rFail1.Body).Decode(&errOut1)
	rFail1.Body.Close()
	if errOut1["code"] != "USER_KEY_INVALID" {
		t.Fatalf("expected code USER_KEY_INVALID, got %+v", errOut1)
	}
	if analyzer.lastAPIKey != userKey {
		t.Fatalf("expected scan to use userKey, got %q", analyzer.lastAPIKey)
	}

	// Second scan attempt before fixing must still return 428 USER_KEY_INVALID (NO silent fallback!)
	callsBefore := analyzer.calls
	analyzer.analyzeErr = nil
	rFail2, err := uploadScan("single_shelf")
	if err != nil || rFail2.StatusCode != http.StatusPreconditionRequired {
		t.Fatalf("expected blocked 428 on second attempt, got err=%v status=%v", err, rFail2)
	}
	rFail2.Body.Close()
	if analyzer.calls != callsBefore {
		t.Fatalf("analyzer should not be called while saved user key is invalid")
	}

	// 4. DELETE /api/settings/api-key clears user key cleanly
	delReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/settings/api-key", nil)
	delRes, err := http.DefaultClient.Do(delReq)
	if err != nil || delRes.StatusCode != 200 {
		t.Fatalf("DELETE api-key failed: err=%v res=%v", err, delRes)
	}
	delRes.Body.Close()
	cleared, _ := store.GetSetting(context.Background(), settingGeminiKey)
	if cleared != "" {
		t.Fatalf("expected cleared key in DB, got %q", cleared)
	}
}

func TestStarterPackQuotaAndEmailVerifiedGuard(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Config{
		DataDir:              tmp,
		CoversDir:            filepath.Join(tmp, "covers"),
		ScansDir:             filepath.Join(tmp, "scans"),
		DBPath:               filepath.Join(tmp, "shelfbox.db"),
		AuthMode:             "firebase",
		GeminiAPIKey:         fakeTestKey("SyTestServerStarterKey000000000000"),
		AllowServerGeminiKey: true,
		KeyEncryptionSecret:  "test-encryption-secret-for-unit-tests-only",
		StarterScanLimit:     2,
		StarterVoiceLimit:    2,
		MaxUploadMB:          20,
	}
	store, err := db.Open(context.Background(), cfg.DBPath)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	analyzer := &mockAnalyzer{
		books: []vision.DetectedBook{
			{Box2D: [4]int{10, 10, 100, 100}, Title: "Dune", ItemType: "book", Confidence: "high"},
		},
	}
	srv := NewServer(cfg, store, analyzer, nil, nil)
	srv.Auth = nil // Inject synthetic authenticated Firebase user context in wrapper below
	verified := false
	wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := db.WithUserID(r.Context(), "uid-starter-1")
		ctx = auth.WithUser(ctx, &auth.User{
			UID:           "uid-starter-1",
			Email:         "reader@example.com",
			EmailVerified: verified,
		})
		srv.Handler().ServeHTTP(w, r.WithContext(ctx))
	})
	ts := httptest.NewServer(wrapped)
	defer ts.Close()

	postScan := func(mode string, imgBytes []byte) *http.Response {
		var bodyBuf bytes.Buffer
		mw := multipart.NewWriter(&bodyBuf)
		_ = mw.WriteField("scan_mode", mode)
		fw, _ := mw.CreateFormFile("image", mode+".png")
		_, _ = fw.Write(imgBytes)
		_ = mw.Close()
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/scans", &bodyBuf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("Origin", ts.URL)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("scan POST: %v", err)
		}
		return res
	}

	// Unverified account is blocked with 403 EMAIL_NOT_VERIFIED
	rUnv := postScan("full_shelf", makeDistinctPNG(t, 2, 2, 1))
	rUnv.Body.Close()
	if rUnv.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 EMAIL_NOT_VERIFIED, got %d", rUnv.StatusCode)
	}

	// Verified account gets StarterScanLimit=2 scans, 3rd returns 402 STARTER_QUOTA_EXCEEDED
	verified = true
	for i, mode := range []string{"full_shelf", "single_shelf"} {
		r := postScan(mode, makeDistinctPNG(t, 2, 2, byte(i+2)))
		r.Body.Close()
		if r.StatusCode != http.StatusCreated {
			t.Fatalf("starter scan %d expected 201, got %d", i+1, r.StatusCode)
		}
	}
	r3 := postScan("full_shelf", makeDistinctPNG(t, 2, 2, 99))
	var quotaOut map[string]string
	_ = json.NewDecoder(r3.Body).Decode(&quotaOut)
	r3.Body.Close()
	if r3.StatusCode != http.StatusPaymentRequired || quotaOut["code"] != "STARTER_QUOTA_EXCEEDED" {
		t.Fatalf("expected 402 STARTER_QUOTA_EXCEEDED, got status=%d body=%+v", r3.StatusCode, quotaOut)
	}
}

func TestSharedCoverETagAndScanDedup(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Config{
		DataDir:              tmp,
		CoversDir:            filepath.Join(tmp, "covers"),
		ScansDir:             filepath.Join(tmp, "scans"),
		DBPath:               filepath.Join(tmp, "shelfbox.db"),
		GeminiAPIKey:         fakeTestKey("SyTestServerKey000000000000000000000"),
		AllowServerGeminiKey: true,
		MaxUploadMB:          20,
	}
	store, err := db.Open(context.Background(), cfg.DBPath)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	blobs := blob.NewLocalStore(tmp)
	sum := sha256.Sum256(testPNG)
	hash := hex.EncodeToString(sum[:])
	sharedName := hash + ".png"
	if err := blobs.Put(context.Background(), blob.KindSharedCovers, sharedName, testPNG, "image/png"); err != nil {
		t.Fatalf("Put shared cover: %v", err)
	}

	item, err := store.CreateItem(context.Background(), db.ItemInput{
		Title:    "Shared Cover Book",
		ItemType: "book",
	})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}
	if err := store.SetItemCover(context.Background(), item.ID, "shared:"+sharedName, "https://example.com/cover.png"); err != nil {
		t.Fatalf("SetItemCover: %v", err)
	}

	analyzer := &mockAnalyzer{
		books: []vision.DetectedBook{
			{Box2D: [4]int{10, 10, 100, 100}, Title: "Dedup Book", ItemType: "book", Confidence: "high"},
		},
	}
	srv := NewServer(cfg, store, analyzer, nil, nil, blobs)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Shared cover: unversioned GET returns private, no-cache; versioned CoverURL returns private, max-age=31536000, immutable; honors If-None-Match -> 304
	cUnv, err := http.Get(ts.URL + "/api/items/" + item.ID + "/cover")
	if err != nil || cUnv.StatusCode != 200 {
		t.Fatalf("unversioned shared cover GET failed: %v %v", err, cUnv)
	}
	ccUnv := cUnv.Header.Get("Cache-Control")
	cUnv.Body.Close()
	if ccUnv != "private, no-cache" {
		t.Fatalf("expected private, no-cache on unversioned shared cover, got %q", ccUnv)
	}

	refreshedItem, err := store.GetItem(context.Background(), item.ID)
	if err != nil {
		t.Fatalf("GetItem: %v", err)
	}
	coverURL := refreshedItem.CoverURL
	if !strings.Contains(coverURL, "?v=") {
		coverURL = "/api/items/" + item.ID + "/cover?v=" + hash[:12]
	}
	c1, err := http.Get(ts.URL + coverURL)
	if err != nil || c1.StatusCode != 200 {
		t.Fatalf("shared cover GET failed: %v %v", err, c1)
	}
	etag := c1.Header.Get("ETag")
	cc := c1.Header.Get("Cache-Control")
	c1.Body.Close()
	if etag != `"`+hash+`"` || cc != "private, max-age=31536000, immutable" {
		t.Fatalf("unexpected ETag/Cache-Control: etag=%q cc=%q", etag, cc)
	}

	req304, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/items/"+item.ID+"/cover", nil)
	req304.Header.Set("If-None-Match", etag)
	c2, err := http.DefaultClient.Do(req304)
	if err != nil || c2.StatusCode != http.StatusNotModified {
		t.Fatalf("expected 304 on If-None-Match, got %v %v", err, c2)
	}
	c2.Body.Close()

	// Deleting item must NOT delete the shared cover blob
	delReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/items/"+item.ID, nil)
	delRes, _ := http.DefaultClient.Do(delReq)
	delRes.Body.Close()
	if _, _, err := blobs.Get(context.Background(), blob.KindSharedCovers, sharedName); errors.Is(err, os.ErrNotExist) {
		t.Fatalf("deleting item must not remove shared cover blob")
	}

	// 2. Identical scan upload + mode within 24h returns cached 200 without invoking analyzer a second time
	upload := func() (*http.Response, string) {
		var bodyBuf bytes.Buffer
		mw := multipart.NewWriter(&bodyBuf)
		_ = mw.WriteField("scan_mode", "full_shelf")
		fw, _ := mw.CreateFormFile("image", "shelf.png")
		_, _ = fw.Write(testPNG)
		_ = mw.Close()
		res, err := http.Post(ts.URL+"/api/scans", mw.FormDataContentType(), &bodyBuf)
		if err != nil {
			t.Fatalf("upload: %v", err)
		}
		var s db.ScanSession
		_ = json.NewDecoder(res.Body).Decode(&s)
		res.Body.Close()
		return res, s.ID
	}
	r1, id1 := upload()
	r2, id2 := upload()
	if r1.StatusCode != 201 || r2.StatusCode != 200 || id1 != id2 || analyzer.calls != 1 {
		t.Fatalf("expected scan dedup (201 then 200, same ID, 1 analyzer call), got statuses %d/%d ids %s/%s calls=%d",
			r1.StatusCode, r2.StatusCode, id1, id2, analyzer.calls)
	}
}

func TestCSRFOriginGuardInFirebaseMode(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Config{
		DataDir:             tmp,
		DBPath:              filepath.Join(tmp, "shelfbox.db"),
		AuthMode:            "firebase",
		KeyEncryptionSecret: "test-encryption-secret-for-unit-tests-only",
		PublicBaseURL:       "https://book.example.com",
		AllowedOrigins:      []string{"book.example.com"},
	}
	store, err := db.Open(context.Background(), cfg.DBPath)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	srv := NewServer(cfg, store, nil, nil, nil)
	srv.Auth = nil
	wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := db.WithUserID(r.Context(), "uid-csrf")
		srv.Handler().ServeHTTP(w, r.WithContext(ctx))
	})
	ts := httptest.NewServer(wrapped)
	defer ts.Close()

	// Cross-origin POST is rejected with 403
	reqBad, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/locations", strings.NewReader(`{"name":"Evil"}`))
	reqBad.Header.Set("Content-Type", "application/json")
	reqBad.Header.Set("Origin", "https://evil.example")
	resBad, err := http.DefaultClient.Do(reqBad)
	if err != nil || resBad.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for mismatched Origin, got %v %v", err, resBad)
	}
	resBad.Body.Close()

	// Allowed origin succeeds
	reqOK, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/locations", strings.NewReader(`{"name":"Home"}`))
	reqOK.Header.Set("Content-Type", "application/json")
	reqOK.Header.Set("Origin", "https://book.example.com")
	resOK, err := http.DefaultClient.Do(reqOK)
	if err != nil || resOK.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 for allowed Origin, got %v %v", err, resOK)
	}
	resOK.Body.Close()
}

func TestStaticJSAssetsAndMissing404(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Config{
		DataDir: tmp,
		DBPath:  filepath.Join(tmp, "shelfbox.db"),
	}
	store, err := db.Open(context.Background(), cfg.DBPath)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	srv := NewServer(cfg, store, nil, nil, web.Assets)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	for _, assetPath := range []string{"/app.js", "/auth.js", "/byok_wizard.js", "/voice.js", "/views/scan.js"} {
		res, err := http.Get(ts.URL + assetPath)
		if err != nil || res.StatusCode != http.StatusOK {
			t.Fatalf("GET %s failed: err=%v status=%v", assetPath, err, res)
		}
		ct := res.Header.Get("Content-Type")
		res.Body.Close()
		if !strings.Contains(ct, "javascript") {
			t.Fatalf("GET %s expected JavaScript Content-Type, got %q", assetPath, ct)
		}
	}

	missRes, err := http.Get(ts.URL + "/missing.js")
	if err != nil || missRes.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for missing.js, got err=%v status=%v", err, missRes)
	}
	missRes.Body.Close()

	spaRes, err := http.Get(ts.URL + "/collection")
	if err != nil || spaRes.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 SPA fallback for /collection, got err=%v status=%v", err, spaRes)
	}
	spaCT := spaRes.Header.Get("Content-Type")
	spaRes.Body.Close()
	if !strings.Contains(spaCT, "text/html") {
		t.Fatalf("expected text/html for /collection, got %q", spaCT)
	}
}

func TestSecurityHeadersCSPVaultFailClosedCSVAndQuotaHardening(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Config{
		DataDir:              tmp,
		CoversDir:            filepath.Join(tmp, "covers"),
		ScansDir:             filepath.Join(tmp, "scans"),
		DBPath:               filepath.Join(tmp, "shelfbox.db"),
		AuthMode:             "firebase",
		GeminiAPIKey:         fakeTestKey("SyTestServerStarterKey000000000000"),
		AllowServerGeminiKey: true,
		KeyEncryptionSecret:  "", // Intentionally empty to test fail-closed vault
		StarterScanLimit:     1,
		MaxUploadMB:          20,
	}
	store, err := db.Open(context.Background(), cfg.DBPath)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	enr := enrich.NewService(store, cfg.CoversDir, "", "")
	srv := NewServer(cfg, store, nil, enr, web.Assets)
	srv.Auth = nil

	// 1. Vault must fail closed when KEY_ENCRYPTION_SECRET is empty in firebase mode.
	ctxUnverified := auth.WithUser(db.WithUserID(context.Background(), "uid-sec-1"), &auth.User{
		UID:           "uid-sec-1",
		Email:         "user@example.com",
		EmailVerified: false,
	})
	if _, err := srv.encryptUserAPIKey(ctxUnverified, fakeTestKey("SyPlaintextShouldFail0000000000000")); err == nil {
		t.Fatal("expected encryptUserAPIKey to fail closed without KEY_ENCRYPTION_SECRET in firebase mode")
	}

	// 2. Enrich.ResolveGemini must block server-key fallback for unverified firebase accounts.
	if k, _ := enr.ResolveGemini(ctxUnverified); k != "" {
		t.Fatalf("expected empty Gemini summary key for unverified user, got non-empty key")
	}

	// 3. clientIPFromRequest must pick rightmost non-private IP (ignoring spoofed leftmost XFF).
	xffReq := httptest.NewRequest(http.MethodGet, "/api/stats", nil)
	xffReq.Header.Set("X-Forwarded-For", "1.2.3.4, 203.0.113.42, 10.0.0.5")
	if got := clientIPFromRequest(xffReq); got != "203.0.113.42" {
		t.Fatalf("clientIPFromRequest = %q, want 203.0.113.42", got)
	}

	// 4. Concurrent TOCTOU starter quota reservation: with StarterScanLimit=1, only 1 in-flight slot succeeds.
	ctxVerified := auth.WithUser(db.WithUserID(context.Background(), "uid-sec-2"), &auth.User{
		UID:           "uid-sec-2",
		Email:         "verified@example.com",
		EmailVerified: true,
	})
	const workers = 6
	var wg sync.WaitGroup
	var mu sync.Mutex
	allowed := 0
	var releases []func()
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, _, release, block := srv.checkAndReserveAICall(ctxVerified, nil, "scan")
			mu.Lock()
			defer mu.Unlock()
			if block == nil {
				allowed++
				releases = append(releases, release)
			}
		}()
	}
	wg.Wait()
	for _, rel := range releases {
		rel()
	}
	if allowed != 1 {
		t.Fatalf("concurrent starter reservation allowed %d callers, want 1", allowed)
	}

	// 5. Security headers, strict CSP (no unsafe-inline in script-src), /init.js, and CSV formula sanitization.
	_, err = store.CreateItem(ctxVerified, db.ItemInput{
		Title:    "=HYPERLINK(\"http://evil.example\",\"Click\")",
		ItemType: "book",
	})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}
	wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srv.Handler().ServeHTTP(w, r.WithContext(ctxVerified))
	})
	ts := httptest.NewServer(wrapped)
	defer ts.Close()

	res, err := http.Get(ts.URL + "/api/export/csv")
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/export/csv failed: err=%v res=%v", err, res)
	}
	csvBody, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if !strings.Contains(string(csvBody), "'=HYPERLINK") {
		t.Fatalf("expected CSV formula cell to be escaped with leading apostrophe, got: %s", string(csvBody))
	}
	csp := res.Header.Get("Content-Security-Policy")
	if res.Header.Get("X-Frame-Options") != "DENY" ||
		res.Header.Get("Referrer-Policy") != "strict-origin-when-cross-origin" ||
		res.Header.Get("Cache-Control") != "no-store" ||
		strings.Contains(csp, "'unsafe-inline'") ||
		strings.Contains(csp, "blob:") && strings.Contains(strings.Split(csp, "script-src")[1][:strings.Index(strings.Split(csp, "script-src")[1], ";")], "blob:") ||
		strings.Contains(csp, "fonts.googleapis.com") ||
		!strings.Contains(csp, "style-src-elem 'self';") ||
		!strings.Contains(csp, "style-src-attr 'none';") {
		t.Fatalf("unexpected security headers: XFO=%q RP=%q CC=%q CSP=%q",
			res.Header.Get("X-Frame-Options"), res.Header.Get("Referrer-Policy"), res.Header.Get("Cache-Control"), csp)
	}
	initRes, err := http.Get(ts.URL + "/init.js")
	if err != nil || initRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /init.js failed: err=%v res=%v", err, initRes)
	}
	initRes.Body.Close()

	// 6. POST /api/settings/test-key enforces KeyTestLimiter.
	srv.KeyTestLimiter = newUserRateLimiter(1, time.Hour)
	for i := 0; i < 2; i++ {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/settings/test-key", strings.NewReader(`{"gemini_api_key":""}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", ts.URL)
		rTest, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("test-key req %d: %v", i, err)
		}
		rTest.Body.Close()
		if i == 1 && rTest.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("expected 429 on second test-key request, got %d", rTest.StatusCode)
		}
	}
}

func TestStatsAndSettingsExposeBackendsAndScanDecodesDims(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Config{
		DataDir:              tmp,
		DBPath:               filepath.Join(tmp, "shelfbox.db"),
		CoversDir:            filepath.Join(tmp, "covers"),
		ScansDir:             filepath.Join(tmp, "scans"),
		GeminiAPIKey:         "test-server-key",
		AllowServerGeminiKey: true,
		MaxUploadMB:          10,
	}
	store, err := db.Open(context.Background(), cfg.DBPath)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	analyzer := &mockAnalyzer{
		books: []vision.DetectedBook{
			{Box2D: [4]int{10, 10, 900, 100}, Title: "Test Album", ItemType: "comic", Confidence: "high"},
		},
	}
	srv := NewServer(cfg, store, analyzer, nil, web.Assets)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	checkBackends := func(wantBlob string) {
		t.Helper()
		for _, path := range []string{"/api/stats", "/api/settings"} {
			res, err := http.Get(ts.URL + path)
			if err != nil || res.StatusCode != http.StatusOK {
				t.Fatalf("GET %s failed: err=%v res=%v", path, err, res)
			}
			var body struct {
				StorageBackend string `json:"storage_backend"`
				BlobBackend    string `json:"blob_backend"`
			}
			if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
				res.Body.Close()
				t.Fatalf("decode %s: %v", path, err)
			}
			res.Body.Close()
			if body.StorageBackend != "sqlite" || body.BlobBackend != wantBlob {
				t.Fatalf("GET %s: got storage=%q blob=%q, want sqlite/%s", path, body.StorageBackend, body.BlobBackend, wantBlob)
			}
		}
	}

	checkBackends("local")
	srv.Cfg.GCSBucket = "test-bucket"
	checkBackends("gcs")

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("scan_mode", "single_shelf")
	fw, err := mw.CreateFormFile("image", "shelf.png")
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err := fw.Write(testPNG); err != nil {
		t.Fatalf("Write testPNG: %v", err)
	}
	_ = mw.Close()

	scanRes, err := http.Post(ts.URL+"/api/scans", mw.FormDataContentType(), &buf)
	if err != nil || scanRes.StatusCode != http.StatusCreated {
		t.Fatalf("POST /api/scans failed: err=%v res=%v", err, scanRes)
	}
	var sess db.ScanSession
	if err := json.NewDecoder(scanRes.Body).Decode(&sess); err != nil {
		scanRes.Body.Close()
		t.Fatalf("decode scan session: %v", err)
	}
	scanRes.Body.Close()
	if sess.ImageWidth <= 0 || sess.ImageHeight <= 0 {
		t.Fatalf("expected decoded image dimensions > 0, got %dx%d", sess.ImageWidth, sess.ImageHeight)
	}
}

func TestUnlimitedEmailBypassesStarterAndDailyCaps(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Config{
		DataDir:              tmp,
		CoversDir:            filepath.Join(tmp, "covers"),
		ScansDir:             filepath.Join(tmp, "scans"),
		DBPath:               filepath.Join(tmp, "shelfbox.db"),
		AuthMode:             "firebase",
		GeminiAPIKey:         fakeTestKey("SyTestServerKey000000000000000000000"),
		AllowServerGeminiKey: true,
		StarterScanLimit:     1,
		StarterVoiceLimit:    1,
		ServerDailyScanCap:   1,
		UnlimitedEmails:      []string{"owner@example.com"},
		MaxUploadMB:          20,
	}
	store, err := db.Open(context.Background(), cfg.DBPath)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	analyzer := &mockAnalyzer{
		books: []vision.DetectedBook{
			{Box2D: [4]int{10, 10, 100, 100}, Title: "Dune", ItemType: "book", Confidence: "high"},
		},
	}
	srv := NewServer(cfg, store, analyzer, nil, nil)
	srv.Auth = nil

	var curUser *auth.User
	wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := db.WithUserID(r.Context(), curUser.UID)
		ctx = auth.WithUser(ctx, curUser)
		srv.Handler().ServeHTTP(w, r.WithContext(ctx))
	})
	ts := httptest.NewServer(wrapped)
	defer ts.Close()

	postScan := func(seed byte) *http.Response {
		var bodyBuf bytes.Buffer
		mw := multipart.NewWriter(&bodyBuf)
		_ = mw.WriteField("scan_mode", "full_shelf")
		fw, _ := mw.CreateFormFile("image", "shelf.png")
		_, _ = fw.Write(makeDistinctPNG(t, 2, 2, seed))
		_ = mw.Close()
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/scans", &bodyBuf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("Origin", ts.URL)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("scan POST: %v", err)
		}
		return res
	}

	// 1. Unverified allowlisted email is still blocked
	curUser = &auth.User{UID: "uid-owner-unv", Email: "Owner@Example.com", EmailVerified: false}
	rUnv := postScan(1)
	rUnv.Body.Close()
	if rUnv.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for unverified allowlisted email, got %d", rUnv.StatusCode)
	}

	// 2. Verified allowlisted email (case-insensitive) reports unlimited=true and bypasses starter & daily caps
	curUser = &auth.User{UID: "uid-owner", Email: "Owner@Example.com", EmailVerified: true}
	setRes, err := http.Get(ts.URL + "/api/settings")
	if err != nil || setRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/settings failed: err=%v res=%v", err, setRes)
	}
	var setOut struct {
		Quota QuotaStatus `json:"quota"`
	}
	if err := json.NewDecoder(setRes.Body).Decode(&setOut); err != nil {
		setRes.Body.Close()
		t.Fatalf("decode settings: %v", err)
	}
	setRes.Body.Close()
	if !setOut.Quota.Unlimited || !setOut.Quota.QuotaEnforced {
		t.Fatalf("expected quota.unlimited=true and quota_enforced=true, got %+v", setOut.Quota)
	}

	for i := 0; i < 3; i++ {
		r := postScan(byte(10 + i))
		r.Body.Close()
		if r.StatusCode != http.StatusCreated {
			t.Fatalf("unlimited scan %d expected 201, got %d", i+1, r.StatusCode)
		}
	}
	if got := srv.getIntSetting(db.WithUserID(context.Background(), "uid-owner"), settingStarterScansUsed); got != 0 {
		t.Fatalf("expected starter_scans_used to stay 0 for unlimited user, got %d", got)
	}

	// 3. Non-allowlisted verified email still hits 402 STARTER_QUOTA_EXCEEDED after StarterScanLimit=1
	curUser = &auth.User{UID: "uid-other", Email: "other@example.com", EmailVerified: true}
	r1 := postScan(20)
	r1.Body.Close()
	if r1.StatusCode != http.StatusCreated {
		t.Fatalf("other user scan 1 expected 201, got %d", r1.StatusCode)
	}
	r2 := postScan(21)
	var quotaOut map[string]string
	_ = json.NewDecoder(r2.Body).Decode(&quotaOut)
	r2.Body.Close()
	if r2.StatusCode != http.StatusPaymentRequired || quotaOut["code"] != "STARTER_QUOTA_EXCEEDED" {
		t.Fatalf("other user scan 2 expected 402 STARTER_QUOTA_EXCEEDED, got status=%d body=%+v", r2.StatusCode, quotaOut)
	}
}

func TestUploadItemCoverReplacesOldAndUsesETag(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Config{
		DataDir:   tmp,
		CoversDir: filepath.Join(tmp, "covers"),
		ScansDir:  filepath.Join(tmp, "scans"),
		DBPath:    filepath.Join(tmp, "shelfbox.db"),
	}
	store, err := db.Open(context.Background(), cfg.DBPath)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	blobs := blob.NewLocalStore(tmp)
	srv := NewServer(cfg, store, nil, nil, nil, blobs)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	item, err := store.CreateItem(context.Background(), db.ItemInput{Title: "Custom Cover Book", ItemType: "book"})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}

	uploadCover := func(filename string, data []byte) db.Item {
		t.Helper()
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		fw, err := mw.CreateFormFile("cover", filename)
		if err != nil {
			t.Fatalf("CreateFormFile: %v", err)
		}
		if _, err := fw.Write(data); err != nil {
			t.Fatalf("Write: %v", err)
		}
		_ = mw.Close()
		res, err := http.Post(ts.URL+"/api/items/"+item.ID+"/cover", mw.FormDataContentType(), &buf)
		if err != nil || res.StatusCode != http.StatusOK {
			t.Fatalf("upload %s failed: err=%v res=%v", filename, err, res)
		}
		var updated db.Item
		if err := json.NewDecoder(res.Body).Decode(&updated); err != nil {
			res.Body.Close()
			t.Fatalf("decode updated item: %v", err)
		}
		res.Body.Close()
		return updated
	}

	// 1. Upload initial PNG cover and verify ETag + 304 + private, no-cache
	first := uploadCover("cover.png", testPNG)
	if first.CoverPath != item.ID+".png" {
		t.Fatalf("expected cover path %s.png, got %q", item.ID, first.CoverPath)
	}
	get1, err := http.Get(ts.URL + "/api/items/" + item.ID + "/cover")
	if err != nil || get1.StatusCode != http.StatusOK {
		t.Fatalf("GET cover 1 failed: err=%v res=%v", err, get1)
	}
	etag1 := get1.Header.Get("ETag")
	cc1 := get1.Header.Get("Cache-Control")
	get1.Body.Close()
	if etag1 == "" || cc1 != "private, no-cache" {
		t.Fatalf("unexpected headers: ETag=%q Cache-Control=%q", etag1, cc1)
	}

	req304, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/items/"+item.ID+"/cover", nil)
	req304.Header.Set("If-None-Match", etag1)
	res304, err := http.DefaultClient.Do(req304)
	if err != nil || res304.StatusCode != http.StatusNotModified {
		t.Fatalf("expected 304 Not Modified, got err=%v res=%v", err, res304)
	}
	res304.Body.Close()

	// 2. Replace with a valid minimal GIF cover (different extension) -> old .png cleaned up, new ETag returned
	minGIF := []byte("GIF89a\x01\x00\x01\x00\x80\x00\x00\xff\xff\xff\x00\x00\x00!\xf9\x04\x01\x00\x00\x00\x00,\x00\x00\x00\x00\x01\x00\x01\x00\x00\x02\x02D\x01\x00;")
	second := uploadCover("cover.gif", minGIF)
	if second.CoverPath != item.ID+".gif" {
		t.Fatalf("expected replaced cover path %s.gif, got %q", item.ID, second.CoverPath)
	}
	if _, _, err := blobs.Get(context.Background(), blob.KindCovers, item.ID+".png"); err == nil {
		t.Fatalf("expected old %s.png blob to be deleted on replacement", item.ID)
	}
	get2, err := http.Get(ts.URL + "/api/items/" + item.ID + "/cover")
	if err != nil || get2.StatusCode != http.StatusOK {
		t.Fatalf("GET cover 2 failed: err=%v res=%v", err, get2)
	}
	etag2 := get2.Header.Get("ETag")
	get2.Body.Close()
	if etag2 == "" || etag2 == etag1 {
		t.Fatalf("expected new ETag != %q, got %q", etag1, etag2)
	}
}

type pagedMockStore struct {
	*db.SQLiteStore
	totalItems int
}

func (p *pagedMockStore) ListItems(_ context.Context, f db.ItemFilter) ([]db.Item, int, error) {
	limit := f.Limit
	if limit <= 0 || limit > 2000 {
		limit = 200
	}
	if f.Offset >= p.totalItems {
		return []db.Item{}, p.totalItems, nil
	}
	end := f.Offset + limit
	if end > p.totalItems {
		end = p.totalItems
	}
	out := make([]db.Item, 0, end-f.Offset)
	for i := f.Offset; i < end; i++ {
		out = append(out, db.Item{
			ID:       "item-" + string(rune('a'+i%26)),
			Title:    "Book",
			ItemType: "book",
		})
	}
	return out, p.totalItems, nil
}

func TestBackupDBUsesDataDirAndExportPaginatesPast2000(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Config{
		DataDir:   tmp,
		CoversDir: filepath.Join(tmp, "covers"),
		ScansDir:  filepath.Join(tmp, "scans"),
		DBPath:    filepath.Join(tmp, "shelfbox.db"),
	}
	baseStore, err := db.Open(context.Background(), cfg.DBPath)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer baseStore.Close()

	// 1. Backup succeeds even if system TMPDIR is unusable (simulating FROM scratch without /tmp)
	t.Setenv("TMPDIR", filepath.Join(tmp, "nonexistent-tmp-dir"))
	srv := NewServer(cfg, baseStore, nil, nil, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	res, err := http.Get(ts.URL + "/api/backup/db")
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/backup/db failed with invalid TMPDIR: err=%v res=%v", err, res)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if len(b) == 0 {
		t.Fatal("expected non-empty sqlite backup body")
	}

	// 2. JSON and CSV exports paginate past 2000 items
	pagedSrv := NewServer(cfg, &pagedMockStore{SQLiteStore: baseStore, totalItems: 2350}, nil, nil, nil)
	pagedTS := httptest.NewServer(pagedSrv.Handler())
	defer pagedTS.Close()

	jsonRes, err := http.Get(pagedTS.URL + "/api/export/json")
	if err != nil || jsonRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/export/json failed: err=%v res=%v", err, jsonRes)
	}
	var exported struct {
		Items []db.Item `json:"items"`
	}
	if err := json.NewDecoder(jsonRes.Body).Decode(&exported); err != nil {
		jsonRes.Body.Close()
		t.Fatalf("decode export json: %v", err)
	}
	jsonRes.Body.Close()
	if len(exported.Items) != 2350 {
		t.Fatalf("expected 2350 exported JSON items, got %d", len(exported.Items))
	}

	csvRes, err := http.Get(pagedTS.URL + "/api/export/csv")
	if err != nil || csvRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/export/csv failed: err=%v res=%v", err, csvRes)
	}
	csvBytes, _ := io.ReadAll(csvRes.Body)
	csvRes.Body.Close()
	lines := strings.Split(strings.TrimSpace(string(csvBytes)), "\n")
	if len(lines) != 2351 { // 1 header + 2350 rows
		t.Fatalf("expected 2351 CSV lines, got %d", len(lines))
	}
}

func TestAllowlistsRateLimitsVaultErrorAndUnreadableKey(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Config{
		DataDir:             tmp,
		CoversDir:           filepath.Join(tmp, "covers"),
		ScansDir:            filepath.Join(tmp, "scans"),
		DBPath:              filepath.Join(tmp, "shelfbox.db"),
		AuthMode:            "none",
		KeyEncryptionSecret: "test-secret-key-for-vault-1234567890",
		VisionModel:         "gemini-4-helium",
		SummaryModel:        "gemini-3.5-flash-lite",
		MaxUploadMB:         10,
	}
	store, err := db.Open(context.Background(), cfg.DBPath)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	// 1. NewServerWithError propagates NewKeyVault errors in firebase mode without secret
	fbCfg := cfg
	fbCfg.AuthMode = "firebase"
	fbCfg.KeyEncryptionSecret = ""
	if _, vErr := NewServerWithError(fbCfg, store, nil, nil, nil); vErr == nil {
		t.Fatal("expected NewServerWithError to return KeyVault error when secret missing in firebase mode")
	}

	probeCalls := 0
	probeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probeCalls++
		w.WriteHeader(http.StatusOK)
	}))
	defer probeSrv.Close()

	enr := enrich.NewService(store, cfg.CoversDir, "", "")
	analyzer := &mockAnalyzer{
		books: []vision.DetectedBook{
			{Box2D: [4]int{-50, 20, 1200, 900}, Title: "Clamped", ItemType: "book", Confidence: "high"},
		},
	}
	srv, err := NewServerWithError(cfg, store, analyzer, enr, web.Assets)
	if err != nil {
		t.Fatalf("NewServerWithError: %v", err)
	}
	srv.ProbeBaseURL = probeSrv.URL
	srv.EnrichLimiter = newUserRateLimiter(1, time.Hour)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 2. QuotaStatus.QuotaEnforced is false in auth_mode=none
	setRes, err := http.Get(ts.URL + "/api/settings")
	if err != nil || setRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/settings: %v %v", err, setRes)
	}
	var setBody struct {
		Quota QuotaStatus `json:"quota"`
	}
	_ = json.NewDecoder(setRes.Body).Decode(&setBody)
	setRes.Body.Close()
	if setBody.Quota.QuotaEnforced {
		t.Fatalf("expected quota_enforced=false in auth_mode=none, got %+v", setBody.Quota)
	}

	// 3. Model allowlist rejects unsupported models in PUT /api/settings
	badPut, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/settings", strings.NewReader(`{"vision_model":"evil-model-9000"}`))
	badPut.Header.Set("Content-Type", "application/json")
	badPutRes, err := http.DefaultClient.Do(badPut)
	if err != nil || badPutRes.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid vision_model, got %v %v", err, badPutRes)
	}
	badPutRes.Body.Close()

	badSum, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/settings", strings.NewReader(`{"summary_model":"../etc/passwd"}`))
	badSum.Header.Set("Content-Type", "application/json")
	badSumRes, err := http.DefaultClient.Do(badSum)
	if err != nil || badSumRes.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid summary_model, got %v %v", err, badSumRes)
	}
	badSumRes.Body.Close()

	// 4. handleTestAPIKey validates key format BEFORE outbound probe
	badKeyRes, err := http.Post(ts.URL+"/api/settings/test-key", "application/json", strings.NewReader(`{"gemini_api_key":"not-an-aiza-key"}`))
	if err != nil || badKeyRes.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 INVALID_KEY_FORMAT, got %v %v", err, badKeyRes)
	}
	badKeyRes.Body.Close()
	if probeCalls != 0 {
		t.Fatalf("expected 0 outbound probe calls for invalid key format, got %d", probeCalls)
	}

	// 5. Corrupt/unreadable encrypted key surfaces USER_KEY_UNREADABLE (not GEMINI_KEY_REQUIRED)
	if err := store.SetSetting(context.Background(), settingGeminiKey, "enc:v1:corrupt_ciphertext_cannot_decrypt"); err != nil {
		t.Fatalf("SetSetting corrupt key: %v", err)
	}
	testSavedRes, err := http.Post(ts.URL+"/api/settings/test-key", "application/json", strings.NewReader(`{"use_saved":true}`))
	if err != nil || testSavedRes.StatusCode != http.StatusPreconditionRequired {
		t.Fatalf("expected 428 USER_KEY_UNREADABLE on test-key, got %v %v", err, testSavedRes)
	}
	var unreadableOut map[string]string
	_ = json.NewDecoder(testSavedRes.Body).Decode(&unreadableOut)
	testSavedRes.Body.Close()
	if unreadableOut["code"] != "USER_KEY_UNREADABLE" {
		t.Fatalf("expected code USER_KEY_UNREADABLE, got %+v", unreadableOut)
	}

	// Clear corrupt key and check scan_mode allowlist
	_ = store.SetSetting(context.Background(), settingGeminiKey, "")
	var badScanBuf bytes.Buffer
	mw := multipart.NewWriter(&badScanBuf)
	_ = mw.WriteField("scan_mode", "invalid_mode")
	fw, _ := mw.CreateFormFile("image", "shelf.png")
	_, _ = fw.Write(testPNG)
	_ = mw.Close()
	badScanRes, err := http.Post(ts.URL+"/api/scans", mw.FormDataContentType(), &badScanBuf)
	if err != nil || badScanRes.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid scan_mode, got %v %v", err, badScanRes)
	}
	badScanRes.Body.Close()

	// 6. POST /api/enrich/missing is capped and rate-limited
	for i := 0; i < 3; i++ {
		_, _ = store.CreateItem(context.Background(), db.ItemInput{Title: "Need Enrich", ItemType: "book"})
	}
	enr1, err := http.Post(ts.URL+"/api/enrich/missing?limit=2", "application/json", nil)
	if err != nil || enr1.StatusCode != http.StatusAccepted {
		t.Fatalf("first enrich/missing expected 202, got %v %v", err, enr1)
	}
	var enrOut struct {
		Queued int  `json:"queued"`
		Capped bool `json:"capped"`
	}
	_ = json.NewDecoder(enr1.Body).Decode(&enrOut)
	enr1.Body.Close()
	if enrOut.Queued != 2 || !enrOut.Capped {
		t.Fatalf("expected queued=2 capped=true, got %+v", enrOut)
	}
	enr2, err := http.Post(ts.URL+"/api/enrich/missing", "application/json", nil)
	if err != nil || enr2.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("second enrich/missing expected 429, got %v %v", err, enr2)
	}
	enr2.Body.Close()

	// 7. Static Cache-Control headers
	jsRes, err := http.Get(ts.URL + "/app.js")
	if err != nil || jsRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /app.js: %v %v", err, jsRes)
	}
	if cc := jsRes.Header.Get("Cache-Control"); !strings.Contains(cc, "max-age=") {
		t.Fatalf("expected static Cache-Control with max-age on /app.js, got %q", cc)
	}
	jsRes.Body.Close()

	spaRes, err := http.Get(ts.URL + "/collection")
	if err != nil || spaRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /collection: %v %v", err, spaRes)
	}
	if cc := spaRes.Header.Get("Cache-Control"); cc != "no-cache" {
		t.Fatalf("expected no-cache on SPA HTML, got %q", cc)
	}
	spaRes.Body.Close()
}

func TestRFCIfNoneMatchConfirmBatchISBN10Box2DAndCoverEXIFResize(t *testing.T) {
	// 1. RFC-compliant If-None-Match unit checks
	etag := `"abcdef123456"`
	if !ifNoneMatchMatches("*", etag) {
		t.Fatal("expected * to match")
	}
	if !ifNoneMatchMatches(`"other", W/"abcdef123456", "third"`, etag) {
		t.Fatal("expected comma-separated weak ETag list to match")
	}
	if ifNoneMatchMatches(`"other", "nope"`, etag) {
		t.Fatal("expected non-matching list not to match")
	}

	tmp := t.TempDir()
	cfg := config.Config{
		DataDir:              tmp,
		CoversDir:            filepath.Join(tmp, "covers"),
		ScansDir:             filepath.Join(tmp, "scans"),
		DBPath:               filepath.Join(tmp, "shelfbox.db"),
		GeminiAPIKey:         fakeTestKey("SyTestServerKey000000000000000000000"),
		AllowServerGeminiKey: true,
		MaxUploadMB:          10,
	}
	store, err := db.Open(context.Background(), cfg.DBPath)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	blobs := blob.NewLocalStore(tmp)
	analyzer := &mockAnalyzer{
		books: []vision.DetectedBook{
			{Box2D: [4]int{-10, 20, 1200, 900}, Title: "ISBN10 Book", ISBN: "2-205-00096-9", ItemType: "book", Confidence: "high"},
			{Box2D: [4]int{10, 100, 500, 200}, Title: "ISBN13 Book", ISBN: "978-2-205-00096-2", ItemType: "book", Confidence: "high"},
		},
	}
	srv := NewServer(cfg, store, analyzer, nil, nil, blobs)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 2. Scan clamps out-of-bounds Box2D and confirm-batch splits ISBN-10 vs ISBN-13
	var scanBuf bytes.Buffer
	mw := multipart.NewWriter(&scanBuf)
	_ = mw.WriteField("scan_mode", "full_shelf")
	fw, _ := mw.CreateFormFile("image", "shelf.png")
	_, _ = fw.Write(testPNG)
	_ = mw.Close()
	scanRes, err := http.Post(ts.URL+"/api/scans", mw.FormDataContentType(), &scanBuf)
	if err != nil || scanRes.StatusCode != http.StatusCreated {
		t.Fatalf("POST /api/scans: %v %v", err, scanRes)
	}
	var sess db.ScanSession
	_ = json.NewDecoder(scanRes.Body).Decode(&sess)
	scanRes.Body.Close()
	if sess.Candidates[0].BoxYMin != 0 || sess.Candidates[0].BoxYMax != 1000 {
		t.Fatalf("expected clamped Box2D [0,20,1000,900], got [%d,%d,%d,%d]",
			sess.Candidates[0].BoxYMin, sess.Candidates[0].BoxXMin, sess.Candidates[0].BoxYMax, sess.Candidates[0].BoxXMax)
	}

	// Out-of-bounds manual candidate box_2d is rejected with 400
	badBoxRes, err := http.Post(ts.URL+"/api/scans/"+sess.ID+"/candidates", "application/json",
		strings.NewReader(`{"title":"Bad Box","box_2d":[900,10,100,200]}`))
	if err != nil || badBoxRes.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for inverted box_2d, got %v %v", err, badBoxRes)
	}
	badBoxRes.Body.Close()

	// Confirm batch splits ISBN-10 and ISBN-13 cleanly
	cbRes, err := http.Post(ts.URL+"/api/scans/"+sess.ID+"/confirm-batch", "application/json", strings.NewReader(`{}`))
	if err != nil || cbRes.StatusCode != http.StatusOK {
		t.Fatalf("confirm-batch: %v %v", err, cbRes)
	}
	var cbOut struct {
		Items []db.Item `json:"items"`
	}
	_ = json.NewDecoder(cbRes.Body).Decode(&cbOut)
	cbRes.Body.Close()
	if len(cbOut.Items) != 2 {
		t.Fatalf("expected 2 confirmed items, got %d", len(cbOut.Items))
	}
	if cbOut.Items[0].ISBN10 != "2205000969" || cbOut.Items[0].ISBN13 != "" {
		t.Fatalf("expected ISBN-10 in ISBN10 field, got isbn10=%q isbn13=%q", cbOut.Items[0].ISBN10, cbOut.Items[0].ISBN13)
	}
	if cbOut.Items[1].ISBN13 != "9782205000962" || cbOut.Items[1].ISBN10 != "" {
		t.Fatalf("expected ISBN-13 in ISBN13 field, got isbn10=%q isbn13=%q", cbOut.Items[1].ISBN10, cbOut.Items[1].ISBN13)
	}

	// 3. Custom cover upload strips EXIF metadata and resizes to <= 480x720
	bigImg := image.NewRGBA(image.Rect(0, 0, 960, 1440))
	for y := 0; y < 1440; y += 16 {
		for x := 0; x < 960; x += 16 {
			bigImg.SetRGBA(x, y, color.RGBA{R: 180, G: 80, B: 40, A: 255})
		}
	}
	var rawJPEG bytes.Buffer
	if err := jpeg.Encode(&rawJPEG, bigImg, &jpeg.Options{Quality: 80}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	// Inject a fake APP1 EXIF segment right after SOI (FF D8)
	exifPayload := []byte("Exif\x00\x00GPS-SECRET-LOCATION")
	segLen := len(exifPayload) + 2
	var jpegWithExif bytes.Buffer
	jpegWithExif.Write(rawJPEG.Bytes()[:2]) // FF D8
	jpegWithExif.Write([]byte{0xFF, 0xE1, byte(segLen >> 8), byte(segLen & 0xFF)})
	jpegWithExif.Write(exifPayload)
	jpegWithExif.Write(rawJPEG.Bytes()[2:])

	var covBuf bytes.Buffer
	cmw := multipart.NewWriter(&covBuf)
	cfw, _ := cmw.CreateFormFile("cover", "big.jpg")
	_, _ = cfw.Write(jpegWithExif.Bytes())
	_ = cmw.Close()

	upRes, err := http.Post(ts.URL+"/api/items/"+cbOut.Items[0].ID+"/cover", cmw.FormDataContentType(), &covBuf)
	if err != nil || upRes.StatusCode != http.StatusOK {
		t.Fatalf("upload big cover failed: %v %v", err, upRes)
	}
	upRes.Body.Close()

	getCov, err := http.Get(ts.URL + "/api/items/" + cbOut.Items[0].ID + "/cover")
	if err != nil || getCov.StatusCode != http.StatusOK {
		t.Fatalf("GET resized cover failed: %v %v", err, getCov)
	}
	gotBytes, _ := io.ReadAll(getCov.Body)
	getCov.Body.Close()

	if bytes.Contains(gotBytes, []byte("GPS-SECRET-LOCATION")) || bytes.Contains(gotBytes, []byte("Exif\x00\x00")) {
		t.Fatal("expected EXIF metadata to be stripped from uploaded cover")
	}
	cfgOut, _, err := image.DecodeConfig(bytes.NewReader(gotBytes))
	if err != nil {
		t.Fatalf("DecodeConfig resized cover: %v", err)
	}
	if cfgOut.Width > maxCoverWidth || cfgOut.Height > maxCoverHeight {
		t.Fatalf("expected resized cover <= %dx%d, got %dx%d", maxCoverWidth, maxCoverHeight, cfgOut.Width, cfgOut.Height)
	}
	if cfgOut.Width != 480 || cfgOut.Height != 720 {
		t.Fatalf("expected proportional 480x720 cover, got %dx%d", cfgOut.Width, cfgOut.Height)
	}
}

func TestPhaseBSecurityHardeningLivezVertexQuotaCSRFRevocationAndRateLimit(t *testing.T) {
	tmp := t.TempDir()
	const sessionSecret = "phase-b-session-secret-32-bytes-min"
	const vaultSecret = "phase-b-vault-secret-32-bytes-min!!"
	cfg := config.Config{
		DataDir:              tmp,
		CoversDir:            filepath.Join(tmp, "covers"),
		ScansDir:             filepath.Join(tmp, "scans"),
		DBPath:               filepath.Join(tmp, "shelfbox.db"),
		AuthMode:             "firebase",
		FirebaseProjectID:    "proj-phaseb",
		SessionSecret:        sessionSecret,
		KeyEncryptionSecret:  vaultSecret,
		PublicBaseURL:        "https://shelfbox.netdev.be",
		AIBackend:            "vertex",
		VertexProjectID:      "netdev-edge",
		VertexLocation:       "global",
		AllowServerGeminiKey: true,
		StarterScanLimit:     1,
		StarterVoiceLimit:    1,
		ServerDailyScanCap:   2,
		ServerDailyEnrichCap: 7,
		MaxUploadMB:          10,
	}
	store, err := db.Open(context.Background(), cfg.DBPath)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	srv, err := NewServerWithError(cfg, store, nil, nil, web.Assets)
	if err != nil {
		t.Fatalf("NewServerWithError: %v", err)
	}
	if srv.DailySummaryLimiter == nil || srv.DailySummaryLimiter.limit != 7 {
		t.Fatalf("expected DailySummaryLimiter to use ServerDailyEnrichCap=7, got %+v", srv.DailySummaryLimiter)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. /livez is unauthenticated and returns CORP, Permissions-Policy, DENY, and CSP.
	liveRes, err := http.Get(ts.URL + "/livez")
	if err != nil || liveRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /livez failed: %v %v", err, liveRes)
	}
	liveRes.Body.Close()
	if got := liveRes.Header.Get("Cross-Origin-Resource-Policy"); got != "same-origin" {
		t.Fatalf("expected Cross-Origin-Resource-Policy=same-origin, got %q", got)
	}
	if got := liveRes.Header.Get("Referrer-Policy"); got != "strict-origin-when-cross-origin" {
		t.Fatalf("expected Referrer-Policy=strict-origin-when-cross-origin, got %q", got)
	}
	if got := liveRes.Header.Get("Permissions-Policy"); !strings.Contains(got, "geolocation=()") || !strings.Contains(got, "payment=()") {
		t.Fatalf("unexpected Permissions-Policy: %q", got)
	}
	if got := liveRes.Header.Get("Content-Security-Policy"); !strings.Contains(got, "upgrade-insecure-requests") {
		t.Fatalf("expected upgrade-insecure-requests in CSP, got %q", got)
	}

	// 1b. HTTPS HSTS includes preload & GET /.well-known/security.txt serves RFC 9116 metadata.
	secReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/.well-known/security.txt", nil)
	secReq.Header.Set("X-Forwarded-Proto", "https")
	secRes, err := http.DefaultClient.Do(secReq)
	if err != nil || secRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /.well-known/security.txt failed: %v %v", err, secRes)
	}
	secBody, _ := io.ReadAll(secRes.Body)
	secRes.Body.Close()
	if got := secRes.Header.Get("Strict-Transport-Security"); got != "max-age=31536000; includeSubDomains; preload" {
		t.Fatalf("expected HSTS preload, got %q", got)
	}
	if ct := secRes.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("expected text/plain on security.txt, got %q", ct)
	}
	if !strings.Contains(string(secBody), "Canonical: https://shelfbox.netdev.be/.well-known/security.txt") || !strings.Contains(string(secBody), "https://github.com/jpaquay/shelfbox/security/advisories/new") {
		t.Fatalf("unexpected security.txt body: %q", string(secBody))
	}

	// 1c. Root HTML rewrites static assets with ?v=<hash> and matching ?v= serves immutable Cache-Control.
	rootRes, err := http.Get(ts.URL + "/")
	if err != nil || rootRes.StatusCode != http.StatusOK {
		t.Fatalf("GET / failed: %v %v", err, rootRes)
	}
	rootBodyBytes, _ := io.ReadAll(rootRes.Body)
	rootRes.Body.Close()
	rootBody := string(rootBodyBytes)
	if cc := rootRes.Header.Get("Cache-Control"); cc != "no-cache" {
		t.Fatalf("expected Cache-Control: no-cache on /, got %q", cc)
	}
	stylesHash := srv.assetHashes["styles.css"]
	if stylesHash == "" || !strings.Contains(rootBody, `href="./styles.css?v=`+stylesHash+`"`) {
		t.Fatalf("expected versioned styles.css?v=%s in root HTML", stylesHash)
	}
	if !strings.Contains(rootBody, `https://web3.netdev.be/`) || !strings.Contains(rootBody, `id="privacy-dialog"`) || !strings.Contains(rootBody, `data-nd-consent`) {
		t.Fatalf("expected lean 4-item OSS footer and privacy dialog in root HTML")
	}
	immRes, err := http.Get(ts.URL + "/styles.css?v=" + stylesHash)
	if err != nil || immRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /styles.css?v=%s failed: %v %v", stylesHash, err, immRes)
	}
	immRes.Body.Close()
	if cc := immRes.Header.Get("Cache-Control"); cc != "public, max-age=31536000, immutable" {
		t.Fatalf("expected immutable Cache-Control on hashed static asset, got %q", cc)
	}

	// 2. /sw.js and /manifest.webmanifest return Cache-Control: no-cache.
	for _, p := range []string{"/sw.js", "/manifest.webmanifest"} {
		res, err := http.Get(ts.URL + p)
		if err != nil || res.StatusCode != http.StatusOK {
			t.Fatalf("GET %s failed: %v %v", p, err, res)
		}
		cc := res.Header.Get("Cache-Control")
		res.Body.Close()
		if cc != "no-cache" {
			t.Fatalf("expected Cache-Control: no-cache on %s, got %q", p, cc)
		}
	}

	// 3. Vertex ADC server target is usable without GEMINI_API_KEY, enforces quota, and release() does NOT burn daily cap.
	ctxVerified := auth.WithUser(db.WithUserID(context.Background(), "uid-vertex-1"), &auth.User{
		UID:           "uid-vertex-1",
		Email:         "reader@example.com",
		EmailVerified: true,
	})
	if qs := srv.getQuotaStatus(ctxVerified); !qs.ServerKeyAvailable {
		t.Fatalf("expected ServerKeyAvailable=true when ServerTarget.IsVertex()")
	}
	_, src, commit, release, block := srv.checkAndReserveAICall(ctxVerified, nil, "scan")
	if block != nil || src != "vertex" {
		t.Fatalf("expected vertex reservation to succeed, got src=%q block=%+v", src, block)
	}
	release()
	if rem := srv.DailyScanLimiter.Remaining("global:scan"); rem != 2 {
		t.Fatalf("expected release() not to consume DailyScanLimiter, remaining=%d", rem)
	}
	_, src, commit, _, block = srv.checkAndReserveAICall(ctxVerified, nil, "scan")
	if block != nil || src != "vertex" {
		t.Fatalf("expected second reservation after release to succeed, got src=%q block=%+v", src, block)
	}
	commit()
	if rem := srv.DailyScanLimiter.Remaining("global:scan"); rem != 1 {
		t.Fatalf("expected commit() to consume 1 DailyScanLimiter token, remaining=%d", rem)
	}

	// 4. CSRF guard rejects cross-origin POST with cookie + bogus Bearer token, and rejects http:// downgrade on https PublicBaseURL.
	user := auth.User{UID: "uid-csrf-b", Email: "csrf@example.com", EmailVerified: true}
	cookieTok, err := srv.Auth.SignToken(user)
	if err != nil {
		t.Fatalf("SignToken: %v", err)
	}
	reqBogusBearer, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/locations", strings.NewReader(`{"name":"X"}`))
	reqBogusBearer.Header.Set("Content-Type", "application/json")
	reqBogusBearer.Header.Set("Authorization", "Bearer not-a-real-jwt")
	reqBogusBearer.Header.Set("Origin", "https://evil.example")
	reqBogusBearer.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: cookieTok})
	resBogus, err := http.DefaultClient.Do(reqBogusBearer)
	if err != nil || resBogus.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 CSRF rejection for cookie + bogus Bearer + evil Origin, got %v %v", err, resBogus)
	}
	resBogus.Body.Close()

	reqDowngrade, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/locations", strings.NewReader(`{"name":"X"}`))
	reqDowngrade.Header.Set("Content-Type", "application/json")
	reqDowngrade.Header.Set("Origin", "http://shelfbox.netdev.be")
	reqDowngrade.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: cookieTok})
	resDown, err := http.DefaultClient.Do(reqDowngrade)
	if err != nil || resDown.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 CSRF rejection for http:// origin downgrade, got %v %v", err, resDown)
	}
	resDown.Body.Close()

	// 5. POST /api/auth/logout revokes existing cookie server-side via session_revoked_after.
	logoutReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/auth/logout", nil)
	logoutReq.Header.Set("Origin", "https://shelfbox.netdev.be")
	logoutReq.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: cookieTok})
	logoutRes, err := http.DefaultClient.Do(logoutReq)
	if err != nil || logoutRes.StatusCode != http.StatusOK {
		t.Fatalf("logout failed: %v %v", err, logoutRes)
	}
	logoutRes.Body.Close()

	afterLogoutReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/items", nil)
	afterLogoutReq.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: cookieTok})
	afterLogoutRes, err := http.DefaultClient.Do(afterLogoutReq)
	if err != nil || afterLogoutRes.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 after logout session revocation, got %v %v", err, afterLogoutRes)
	}
	afterLogoutRes.Body.Close()

	// 6. Legacy enc:v1: BYOK key is transparently re-encrypted to enc:v2: on read.
	legacySum := sha256.Sum256([]byte(vaultSecret))
	blk, _ := aes.NewCipher(legacySum[:])
	gcm, _ := cipher.NewGCM(blk)
	nonce := make([]byte, gcm.NonceSize())
	_, _ = io.ReadFull(rand.Reader, nonce)
	sampleKey := fakeTestKey("SyLegacyUpgradeKey00000000000000000")
	sealed := gcm.Seal(nonce, nonce, []byte(sampleKey), []byte("uid-reenc:"+settingGeminiKey))
	legacyVal := crypto.EncPrefixV1 + base64.RawStdEncoding.EncodeToString(sealed)

	ctxReenc := db.WithUserID(context.Background(), "uid-reenc")
	if err := store.SetSetting(ctxReenc, settingGeminiKey, legacyVal); err != nil {
		t.Fatalf("SetSetting legacy: %v", err)
	}
	gotKey, _, _, _, _, unreadable := srv.resolveGeminiConfigStatus(ctxReenc)
	if unreadable || gotKey != sampleKey {
		t.Fatalf("expected legacy enc:v1 decrypt to succeed, got unreadable=%v key=%q", unreadable, gotKey)
	}
	upgraded, _ := store.GetSetting(ctxReenc, settingGeminiKey)
	if !strings.HasPrefix(upgraded, crypto.EncPrefixV2) {
		t.Fatalf("expected transparent re-encryption to %s, got %q", crypto.EncPrefixV2, upgraded)
	}

	// 7. Rate-limiter bounds active keys & clientIPFromRequest normalizes IPv6 /64 and skips CGNAT.
	lim := newUserRateLimiter(5, time.Hour)
	for i := 0; i < maxRateLimiterEntries+250; i++ {
		lim.Allow(fmt.Sprintf("k-%d", i))
	}
	if len(lim.users) > maxRateLimiterEntries {
		t.Fatalf("expected rate limiter map capped at %d, got %d", maxRateLimiterEntries, len(lim.users))
	}
	ipReq := httptest.NewRequest(http.MethodGet, "/livez", nil)
	ipReq.Header.Set("X-Forwarded-For", "1.2.3.4, 2001:db8:abcd:1234::99, 100.64.1.2, 10.0.0.1")
	if got := clientIPFromRequest(ipReq); got != "2001:db8:abcd:1234::/64" {
		t.Fatalf("expected IPv6 /64 normalization skipping CGNAT & private, got %q", got)
	}
	_ = strconv.Itoa(0)
}

type mockSingleItemDetailedAnalyzer struct {
	mockAnalyzer
	singleRes *vision.SingleItemResult
	singleErr error
}

func (m *mockSingleItemDetailedAnalyzer) IdentifySingleItemDetailed(ctx context.Context, imageBytes []byte, mimeType, apiKey, model string) (*vision.SingleItemResult, error) {
	if m.singleErr != nil {
		return m.singleRes, m.singleErr
	}
	if m.singleRes != nil {
		return m.singleRes, nil
	}
	b, err := m.IdentifySingleItem(ctx, imageBytes, mimeType, apiKey, model)
	return &vision.SingleItemResult{Book: b}, err
}

func TestUserQuotaOverridesAndQuickScanBucket(t *testing.T) {
	dir := t.TempDir()
	store, err := db.Open(context.Background(), filepath.Join(dir, "quota_overrides.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	mockVis := &mockSingleItemDetailedAnalyzer{
		singleRes: &vision.SingleItemResult{
			Book: &vision.DetectedBook{Title: "Tintin au Tibet", SeriesName: "Tintin", VolumeNumber: "20", ItemType: "comic"},
			Triage: &vision.SingleItemTriage{
				Model:            config.ModelGeminiDecision2,
				ContainsBookProb: 0.99,
				ShotSubject:      "front_cover",
				Route:            "decision_single_fast",
				ReaderModel:      config.ModelGemini35FlashLite,
			},
		},
	}

	cfg := config.Config{
		DataDir:                 dir,
		AuthMode:                "firebase",
		FirebaseProjectID:       "proj-test",
		SessionSecret:           "0123456789abcdef0123456789abcdef",
		KeyEncryptionSecret:     "fedcba9876543210fedcba9876543210",
		PublicBaseURL:           "https://shelfbox.netdev.be",
		AIBackend:               "vertex",
		VertexProjectID:         "proj-test",
		VertexLocation:          "global",
		AllowServerGeminiKey:    true,
		StarterScanLimit:        5,
		StarterVoiceLimit:       5,
		StarterQuickScanLimit:   2,
		ServerDailyScanCap:      40,
		ServerDailyVoiceCap:     25,
		ServerDailyQuickScanCap: 5,
		UserQuotaOverrides: map[string]config.UserQuotaOverride{
			"gift@example.com": {Scans: 80, Voice: 30, QuickScans: 500},
		},
		MaxUploadMB: 5,
	}
	srv := NewServer(cfg, store, mockVis, nil, web.Assets)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Gift user sees 80/30/500 limits; regular user sees default 5/5/2.
	ctxGift := auth.WithUser(db.WithUserID(context.Background(), "uid-gift"), &auth.User{
		UID:           "uid-gift",
		Email:         "Gift@Example.com",
		EmailVerified: true,
	})
	qsGift := srv.getQuotaStatus(ctxGift)
	if qsGift.StarterScansLimit != 80 || qsGift.StarterVoiceLimit != 30 || qsGift.StarterQuickScansLimit != 500 || qsGift.Unlimited {
		t.Fatalf("unexpected gift quota status: %+v", qsGift)
	}

	ctxOther := auth.WithUser(db.WithUserID(context.Background(), "uid-other"), &auth.User{
		UID:           "uid-other",
		Email:         "other@example.com",
		EmailVerified: true,
	})
	qsOther := srv.getQuotaStatus(ctxOther)
	if qsOther.StarterScansLimit != 5 || qsOther.StarterVoiceLimit != 5 || qsOther.StarterQuickScansLimit != 2 {
		t.Fatalf("expected default 5/5/2 for other user, got %+v", qsOther)
	}

	// 2. Unverified gift email does NOT receive overrides.
	ctxUnverified := auth.WithUser(db.WithUserID(context.Background(), "uid-gift-unv"), &auth.User{
		UID:           "uid-gift-unv",
		Email:         "gift@example.com",
		EmailVerified: false,
	})
	qsUnv := srv.getQuotaStatus(ctxUnverified)
	if qsUnv.StarterScansLimit != 5 || qsUnv.StarterQuickScansLimit != 2 {
		t.Fatalf("expected unverified email to get default limits, got %+v", qsUnv)
	}

	// 3. POST /api/quick-identify uses quick_scan bucket, returns triage, and refunds on 422 ErrNoBooksDetected.
	otherUser := auth.User{UID: "uid-other", Email: "other@example.com", EmailVerified: true}
	otherCookie, err := srv.Auth.SignToken(otherUser)
	if err != nil {
		t.Fatalf("SignToken: %v", err)
	}

	var imgBuf bytes.Buffer
	testImg := image.NewRGBA(image.Rect(0, 0, 32, 32))
	_ = png.Encode(&imgBuf, testImg)
	postQuick := func() *http.Response {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		fw, _ := mw.CreateFormFile("image", "cover.png")
		_, _ = fw.Write(imgBuf.Bytes())
		_ = mw.Close()
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/quick-identify", &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("Origin", "https://shelfbox.netdev.be")
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: otherCookie})
		resp, doErr := http.DefaultClient.Do(req)
		if doErr != nil {
			t.Fatalf("POST /api/quick-identify: %v", doErr)
		}
		return resp
	}

	// 3a. Non-book 422 must NOT consume quick_scan starter or daily quota.
	mockVis.singleErr = vision.ErrNoBooksDetected
	r422 := postQuick()
	r422.Body.Close()
	if r422.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for non-book quick-identify, got %d", r422.StatusCode)
	}
	if qs := srv.getQuotaStatus(ctxOther); qs.StarterQuickScansUsed != 0 || qs.StarterScansUsed != 0 {
		t.Fatalf("expected 422 not to consume any quota, got %+v", qs)
	}

	// 3b. Two valid quick-identifies succeed, return triage, leave shelf StarterScansUsed=0, and 3rd returns 402.
	mockVis.singleErr = nil
	for i := 0; i < 2; i++ {
		rOK := postQuick()
		raw, _ := io.ReadAll(rOK.Body)
		rOK.Body.Close()
		if rOK.StatusCode != http.StatusOK {
			t.Fatalf("quick-identify #%d failed: %d %s", i+1, rOK.StatusCode, string(raw))
		}
		if !strings.Contains(string(raw), `"decision_single_fast"`) {
			t.Fatalf("expected triage route in /api/quick-identify JSON, got %s", string(raw))
		}
	}
	if qs := srv.getQuotaStatus(ctxOther); qs.StarterQuickScansUsed != 2 || qs.StarterScansUsed != 0 {
		t.Fatalf("expected quick=2 and shelf=0, got %+v", qs)
	}
	r402 := postQuick()
	r402.Body.Close()
	if r402.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("expected 402 on 3rd quick-identify for limit=2 user, got %d", r402.StatusCode)
	}

	// 4. GET /api/settings reports has_api_key=true and api_key_source="vertex" when Vertex ADC is configured without GEMINI_API_KEY.
	settingsReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/settings", nil)
	settingsReq.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: otherCookie})
	settingsResp, err := http.DefaultClient.Do(settingsReq)
	if err != nil {
		t.Fatalf("GET /api/settings: %v", err)
	}
	defer settingsResp.Body.Close()
	if settingsResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on GET /api/settings, got %d", settingsResp.StatusCode)
	}
	var settingsPayload struct {
		HasAPIKey    bool        `json:"has_api_key"`
		APIKeySource string      `json:"api_key_source"`
		AIBackend    string      `json:"ai_backend"`
		Quota        QuotaStatus `json:"quota"`
	}
	if err := json.NewDecoder(settingsResp.Body).Decode(&settingsPayload); err != nil {
		t.Fatalf("decode /api/settings: %v", err)
	}
	if !settingsPayload.HasAPIKey || settingsPayload.APIKeySource != "vertex" || settingsPayload.AIBackend != "vertex" || !settingsPayload.Quota.ServerKeyAvailable {
		t.Fatalf("expected Vertex ADC settings to report has_api_key=true, source=vertex, server_key_available=true; got %+v", settingsPayload)
	}
}

func TestScanConfigDefaultsAndSSEProgressStreaming(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Config{
		DataDir:              tmp,
		CoversDir:            filepath.Join(tmp, "covers"),
		ScansDir:             filepath.Join(tmp, "scans"),
		DBPath:               filepath.Join(tmp, "shelfbox.db"),
		GeminiAPIKey:         fakeTestKey("SyTestServerKey000000000000000000000"),
		AllowServerGeminiKey: true,
		VisionModel:          config.ModelGemini4Helium,
		MaxUploadMB:          20,
		ScanPollIntervalMs:   1500,
	}
	store, err := db.Open(context.Background(), cfg.DBPath)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	analyzer := &mockAnalyzer{
		books: []vision.DetectedBook{
			{Box2D: [4]int{50, 50, 400, 110}, Title: "Astérix le Gaulois", SeriesName: "Astérix", VolumeNumber: "1", ItemType: "comic", Confidence: "high"},
		},
		progressEvents: []vision.ScanProgress{
			{Stage: "triage", ScanMode: config.ScanModeSingleShelf, Resolution: config.MediaResolutionHigh},
			{Stage: "reading", ScanMode: config.ScanModeSingleShelf, Resolution: config.MediaResolutionHigh, Route: "decision_single_shelf", ReaderModel: config.ModelGemini4Helium, TotalTiles: 2, CompletedTiles: 1, DetectedSoFar: 1},
			{Stage: "merging", ScanMode: config.ScanModeSingleShelf, Resolution: config.MediaResolutionHigh, TotalTiles: 2, CompletedTiles: 2, DetectedSoFar: 1},
		},
	}

	srv := NewServer(cfg, store, analyzer, nil, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. GET /api/settings exposes scan_config with single_shelf default and configured poll interval.
	sResp, err := http.Get(ts.URL + "/api/settings")
	if err != nil {
		t.Fatalf("GET /api/settings: %v", err)
	}
	defer sResp.Body.Close()
	var sPayload struct {
		ScanConfig struct {
			DefaultMode    string `json:"default_mode"`
			PollIntervalMs int    `json:"poll_interval_ms"`
			Modes          []struct {
				ID         string `json:"id"`
				MaxDim     int    `json:"max_dim"`
				Resolution string `json:"resolution"`
			} `json:"modes"`
		} `json:"scan_config"`
	}
	if err := json.NewDecoder(sResp.Body).Decode(&sPayload); err != nil {
		t.Fatalf("decode /api/settings: %v", err)
	}
	if sPayload.ScanConfig.DefaultMode != config.ScanModeSingleShelf || sPayload.ScanConfig.PollIntervalMs != 1500 {
		t.Fatalf("unexpected scan_config: %+v", sPayload.ScanConfig)
	}
	if len(sPayload.ScanConfig.Modes) != 2 || sPayload.ScanConfig.Modes[0].ID != config.ScanModeSingleShelf || sPayload.ScanConfig.Modes[0].Resolution != config.MediaResolutionHigh {
		t.Fatalf("expected single_shelf first with high resolution, got %+v", sPayload.ScanConfig.Modes)
	}

	// 2. POST /api/scans without scan_mode defaults to single_shelf and streams SSE progress + complete.
	var bodyBuf bytes.Buffer
	mw := multipart.NewWriter(&bodyBuf)
	fw, _ := mw.CreateFormFile("image", "shelf.png")
	_, _ = fw.Write(makeDistinctPNG(t, 4, 4, 7))
	_ = mw.Close()

	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/scans", &bodyBuf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Accept", "text/event-stream")
	sseResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /api/scans SSE: %v", err)
	}
	defer sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusOK || !strings.Contains(sseResp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("expected 200 text/event-stream, got %d %q", sseResp.StatusCode, sseResp.Header.Get("Content-Type"))
	}
	rawSSE, _ := io.ReadAll(sseResp.Body)
	sseText := string(rawSSE)
	if analyzer.lastMode != config.ScanModeSingleShelf {
		t.Fatalf("expected omitted scan_mode to default to %q, got %q", config.ScanModeSingleShelf, analyzer.lastMode)
	}
	for _, want := range []string{"event: progress", `"stage":"preparing"`, `"stage":"triage"`, `"stage":"reading"`, `"stage":"saving"`, "event: complete", "Astérix le Gaulois"} {
		if !strings.Contains(sseText, want) {
			t.Fatalf("expected SSE stream to contain %q, got:\n%s", want, sseText)
		}
	}

	// 3. Persisted progress is present on GET /api/scans/{id}.
	scansResp, err := http.Get(ts.URL + "/api/scans")
	if err != nil {
		t.Fatalf("GET /api/scans: %v", err)
	}
	defer scansResp.Body.Close()
	var listOut struct {
		Scans []db.ScanSession `json:"scans"`
	}
	_ = json.NewDecoder(scansResp.Body).Decode(&listOut)
	if len(listOut.Scans) != 1 || !strings.Contains(string(listOut.Scans[0].Progress), `"saving"`) {
		t.Fatalf("expected persisted progress on scan session, got %+v", listOut.Scans)
	}

	// 4. SSE error event on ErrNoBooksDetected.
	analyzer.analyzeErr = vision.ErrNoBooksDetected
	var errBuf bytes.Buffer
	mwErr := multipart.NewWriter(&errBuf)
	fwErr, _ := mwErr.CreateFormFile("image", "blank.png")
	_, _ = fwErr.Write(makeDistinctPNG(t, 4, 4, 99))
	_ = mwErr.Close()
	errReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/scans", &errBuf)
	errReq.Header.Set("Content-Type", mwErr.FormDataContentType())
	errReq.Header.Set("Accept", "text/event-stream")
	errResp, err := http.DefaultClient.Do(errReq)
	if err != nil {
		t.Fatalf("POST /api/scans SSE error case: %v", err)
	}
	defer errResp.Body.Close()
	errTextBytes, _ := io.ReadAll(errResp.Body)
	errText := string(errTextBytes)
	if !strings.Contains(errText, "event: error") || !strings.Contains(errText, `"NO_BOOKS_DETECTED"`) {
		t.Fatalf("expected SSE error event with NO_BOOKS_DETECTED, got:\n%s", errText)
	}
}

func TestHardeningRemediationsPhase2(t *testing.T) {
	tmp := t.TempDir()
	store, err := db.Open(context.Background(), filepath.Join(tmp, "hardening.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	// 1. VF-01: NewServerWithError rejects explicit AUTH_MODE=firebase + STORAGE_BACKEND=sqlite.
	if _, sErr := NewServerWithError(config.Config{
		AuthMode:            "firebase",
		StorageBackend:      "sqlite",
		KeyEncryptionSecret: "test-encryption-secret-for-unit-tests-only",
		SessionSecret:       "test-session-secret-for-unit-tests-only!!",
	}, store, nil, nil, nil); sErr == nil {
		t.Fatalf("expected NewServerWithError to reject firebase + sqlite")
	}

	// 2. VF-02: Zero limits fail closed in quota & rate limiter.
	t.Setenv("STARTER_SCAN_LIMIT", "0")
	t.Setenv("STARTER_VOICE_LIMIT", "0")
	t.Setenv("SERVER_DAILY_SCAN_CAP", "0")
	zeroLim := newUserRateLimiter(0, time.Hour)
	if zeroLim.Remaining("k") != 0 || zeroLim.Allow("k") {
		t.Fatalf("expected limit=0 rate limiter to fail closed")
	}
	zeroCfg := config.Config{
		DataDir:              tmp,
		AuthMode:             "firebase",
		FirebaseProjectID:    "proj-zero",
		SessionSecret:        "0123456789abcdef0123456789abcdef",
		KeyEncryptionSecret:  "fedcba9876543210fedcba9876543210",
		PublicBaseURL:        "https://shelfbox.netdev.be",
		AIBackend:            "vertex",
		VertexProjectID:      "proj-zero",
		VertexLocation:       "global",
		AllowServerGeminiKey: true,
		StarterScanLimit:     0,
		StarterVoiceLimit:    0,
		ServerDailyScanCap:   0,
	}
	zeroSrv := NewServer(zeroCfg, store, nil, nil, web.Assets)
	ctxV := auth.WithUser(db.WithUserID(context.Background(), "uid-zero"), &auth.User{
		UID:           "uid-zero",
		Email:         "z@example.com",
		EmailVerified: true,
	})
	if _, _, _, _, block := zeroSrv.checkAndReserveAICall(ctxV, nil, "scan"); block == nil || block.Code != "STARTER_QUOTA_EXCEEDED" {
		t.Fatalf("expected STARTER_QUOTA_EXCEEDED for limit=0, got %+v", block)
	}

	// 3. VF-06: Direct public RemoteAddr cannot spoof X-Forwarded-For, and saturated limiter fails closed for unseen keys.
	directReq := httptest.NewRequest(http.MethodGet, "/livez", nil)
	directReq.RemoteAddr = "198.51.100.55:4444"
	directReq.Header.Set("X-Forwarded-For", "1.2.3.4")
	if got := clientIPFromRequest(directReq); got != "198.51.100.55" {
		t.Fatalf("expected direct RemoteAddr to ignore XFF spoofing, got %q", got)
	}
	satLim := newUserRateLimiter(1, time.Hour)
	if !satLim.Allow("attacker-blocked") {
		t.Fatalf("expected first allow to succeed")
	}
	if satLim.Allow("attacker-blocked") {
		t.Fatalf("expected second allow on blocked key to fail")
	}
	for i := 0; i < maxRateLimiterEntries; i++ {
		satLim.Allow(fmt.Sprintf("flood-%d", i))
	}
	if satLim.Allow("brand-new-after-saturation") {
		t.Fatalf("expected saturated rate limiter to fail closed for unseen keys")
	}
	if satLim.Allow("attacker-blocked") {
		t.Fatalf("expected previously rate-limited key not to be evicted by flood")
	}

	// 4. VF-08 / VF-10 / VF-11 / VF-12: /robots.txt, tightened CSP (with Firebase invariants), ES module ?v= rewrite, gzip+ETag+304.
	ts := httptest.NewServer(zeroSrv.Handler())
	defer ts.Close()

	robotsRes, err := http.Get(ts.URL + "/robots.txt")
	if err != nil || robotsRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /robots.txt failed: %v %v", err, robotsRes)
	}
	robotsBody, _ := io.ReadAll(robotsRes.Body)
	robotsRes.Body.Close()
	if ct := robotsRes.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") || !strings.Contains(string(robotsBody), "Disallow: /api/") {
		t.Fatalf("unexpected /robots.txt response: ct=%q body=%q", ct, string(robotsBody))
	}

	missTxt, err := http.Get(ts.URL + "/nonexistent.txt")
	if err != nil || missTxt.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for missing .txt, got %v %v", err, missTxt)
	}
	missTxt.Body.Close()

	// ES module imports inside views/collection.js rewritten with ?v=<hash> matching index.html app.js?v=<hash>.
	appHash := zeroSrv.assetHashes["app.js"]
	collRes, err := http.Get(ts.URL + "/views/collection.js?v=" + appHash)
	if err != nil || collRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /views/collection.js failed: %v %v", err, collRes)
	}
	collBody, _ := io.ReadAll(collRes.Body)
	etag := collRes.Header.Get("ETag")
	collRes.Body.Close()
	if !strings.Contains(string(collBody), "../app.js?v="+appHash) {
		t.Fatalf("expected rewritten ../app.js?v=%s in views/collection.js", appHash)
	}
	if etag == "" {
		t.Fatalf("expected ETag on static JS asset")
	}

	// Gzip compression + Vary: Accept-Encoding + 304 on static assets.
	gzReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/views/collection.js?v="+appHash, nil)
	gzReq.Header.Set("Accept-Encoding", "gzip")
	// Disable transparent Go client auto-decompression by inspecting raw header via Transport.
	noDecompClient := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	gzRes, err := noDecompClient.Do(gzReq)
	if err != nil {
		t.Fatalf("gzip static request failed: %v", err)
	}
	if gzRes.Header.Get("Content-Encoding") != "gzip" || !strings.Contains(gzRes.Header.Get("Vary"), "Accept-Encoding") {
		t.Fatalf("expected gzip + Vary: Accept-Encoding, got CE=%q Vary=%q", gzRes.Header.Get("Content-Encoding"), gzRes.Header.Get("Vary"))
	}
	gr, gErr := gzip.NewReader(gzRes.Body)
	if gErr != nil {
		t.Fatalf("gzip.NewReader: %v", gErr)
	}
	unpacked, _ := io.ReadAll(gr)
	_ = gr.Close()
	gzRes.Body.Close()
	if !strings.Contains(string(unpacked), "../app.js?v="+appHash) {
		t.Fatalf("unexpected unpacked gzip JS content")
	}

	// 304 Not Modified on static asset.
	req304, _ := http.NewRequest(http.MethodGet, ts.URL+"/views/collection.js?v="+appHash, nil)
	req304.Header.Set("If-None-Match", etag)
	res304, err := http.DefaultClient.Do(req304)
	if err != nil || res304.StatusCode != http.StatusNotModified {
		t.Fatalf("expected 304 on If-None-Match, got %v %v", err, res304)
	}
	res304.Body.Close()

	// CSRF / WS origin downgrade rejected on /ws/voice.
	wsReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/ws/voice", nil)
	wsReq.Header.Set("Origin", "http://shelfbox.netdev.be")
	uCookie, _ := zeroSrv.Auth.SignToken(auth.User{UID: "uid-ws", Email: "ws@example.com", EmailVerified: true})
	wsReq.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: uCookie})
	wsRes, err := http.DefaultClient.Do(wsReq)
	if err != nil || wsRes.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 CSRF rejection for http:// origin on /ws/voice, got %v %v", err, wsRes)
	}
	wsRes.Body.Close()

	// Firebase invariants preserved on CSP & headers.
	csp := robotsRes.Header.Get("Content-Security-Policy")
	for _, mustKeep := range []string{
		"https://www.gstatic.com",
		"https://apis.google.com",
		"https://identitytoolkit.googleapis.com",
		"https://securetoken.googleapis.com",
		"https://accounts.google.com",
		"style-src-attr 'none'",
		"wss://shelfbox.netdev.be",
	} {
		if !strings.Contains(csp, mustKeep) {
			t.Fatalf("expected CSP to contain %q, got %q", mustKeep, csp)
		}
	}
	if strings.Contains(csp, " https: ") || strings.Contains(csp, " wss: ") {
		t.Fatalf("expected wildcard https:/wss: removed from CSP, got %q", csp)
	}
	if robotsRes.Header.Get("Referrer-Policy") != "strict-origin-when-cross-origin" ||
		robotsRes.Header.Get("Cross-Origin-Opener-Policy") != "same-origin-allow-popups" {
		t.Fatalf("Firebase Auth headers altered: RP=%q COOP=%q",
			robotsRes.Header.Get("Referrer-Policy"), robotsRes.Header.Get("Cross-Origin-Opener-Policy"))
	}

	// 5. VF-07: PUT /api/settings enforces KeyTestLimiter.
	zeroSrv.KeyTestLimiter = newUserRateLimiter(1, time.Hour)
	for i := 0; i < 2; i++ {
		req, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/settings", strings.NewReader(`{"gemini_api_key":"`+fakeTestKey("SyTestKeyLimiter000000000000000000")+`","verify_key":true}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "https://shelfbox.netdev.be")
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: uCookie})
		// Point probe URL to an unused closed local port or fast server so probe doesn't hit network.
		zeroSrv.ProbeBaseURL = "http://127.0.0.1:1"
		res, doErr := http.DefaultClient.Do(req)
		if doErr != nil {
			t.Fatalf("PUT /api/settings %d: %v", i, doErr)
		}
		res.Body.Close()
		if i == 1 && res.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("expected 429 on second PUT /api/settings probe, got %d", res.StatusCode)
		}
	}

	// 6. VF-14: CSV BOM/control char escaping.
	for _, tricky := range []string{"\ufeff=SUM(1,1)", "\v=1+1", "\x01calc"} {
		if got := sanitizeCSVCell(tricky); !strings.HasPrefix(got, "'") {
			t.Fatalf("expected sanitizeCSVCell(%q) to prefix apostrophe, got %q", tricky, got)
		}
	}

	// 7. VF-03: commit() persists quota even when request context is already canceled.
	canceledCtx, cancelFn := context.WithCancel(auth.WithUser(db.WithUserID(context.Background(), "uid-cancel"), &auth.User{
		UID:           "uid-cancel",
		Email:         "cancel@example.com",
		EmailVerified: true,
	}))
	cancelSrv := NewServer(config.Config{
		DataDir:              tmp,
		AuthMode:             "firebase",
		FirebaseProjectID:    "proj-cancel",
		SessionSecret:        "0123456789abcdef0123456789abcdef",
		KeyEncryptionSecret:  "fedcba9876543210fedcba9876543210",
		PublicBaseURL:        "https://shelfbox.netdev.be",
		AIBackend:            "vertex",
		VertexProjectID:      "proj-cancel",
		VertexLocation:       "global",
		AllowServerGeminiKey: true,
		StarterScanLimit:     2,
		ServerDailyScanCap:   5,
	}, store, nil, nil, nil)
	_, _, commitCancel, _, blockCancel := cancelSrv.checkAndReserveAICall(canceledCtx, nil, "scan")
	if blockCancel != nil {
		t.Fatalf("unexpected reserve block: %+v", blockCancel)
	}
	cancelFn()
	commitCancel()
	if used := cancelSrv.getIntSetting(db.WithUserID(context.Background(), "uid-cancel"), settingStarterScansUsed); used != 1 {
		t.Fatalf("expected quota commit to persist despite canceled request ctx, got %d", used)
	}

	// 8. VF-04: pre-logout Firebase ID token replay rejected, post-logout ID token accepted, and store error fails closed.
	logoutNow := time.Now().UnixNano()
	_ = store.SetSetting(db.WithUserID(context.Background(), "uid-replay"), settingSessionRevokedAfter, strconv.FormatInt(logoutNow, 10))
	if !zeroSrv.isIDTokenRevoked(context.Background(), &auth.User{UID: "uid-replay", IssuedAt: time.Now().Add(-5 * time.Second).Unix()}) {
		t.Fatalf("expected pre-logout ID token to be rejected")
	}
	if zeroSrv.isIDTokenRevoked(context.Background(), &auth.User{UID: "uid-replay", IssuedAt: time.Now().Add(2 * time.Second).Unix()}) {
		t.Fatalf("expected post-logout ID token to be accepted")
	}
	_ = store.SetSetting(db.WithUserID(context.Background(), "uid-corrupt"), settingSessionRevokedAfter, "not-an-int")
	zeroSrv.invalidateRevocationCache("uid-corrupt")
	if !zeroSrv.isSessionRevoked(context.Background(), "uid-corrupt", time.Now().UnixNano()) {
		t.Fatalf("expected corrupt revocation setting to fail closed")
	}

	// 9. VF-09: decodeJSON rejects trailing JSON tokens.
	trailReq := httptest.NewRequest(http.MethodPost, "/api/locations", strings.NewReader(`{"name":"A"}{"name":"B"}`))
	var locBody struct {
		Name string `json:"name"`
	}
	if err := decodeJSON(trailReq, &locBody); err == nil {
		t.Fatalf("expected decodeJSON to reject trailing JSON object")
	}
}

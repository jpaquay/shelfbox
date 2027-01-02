package api

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/auth"
	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/db"
)

func TestAPIHardenR129_LocationLabelSeriesValidationEdges(t *testing.T) {
	store := openTestAPIStore(t)
	srv := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil)
	ctx := context.Background()

	// Create valid parent and child locations.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/locations", strings.NewReader(`{"name":"Room R129","description":"Main"}`))
	srv.handleCreateLocation(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create parent location status=%d body=%s", rec.Code, rec.Body.String())
	}
	var parent db.Location
	if err := json.Unmarshal(rec.Body.Bytes(), &parent); err != nil {
		t.Fatalf("unmarshal parent: %v", err)
	}

	child, err := store.CreateLocation(ctx, "Shelf R129", "", parent.ID)
	if err != nil {
		t.Fatalf("CreateLocation child: %v", err)
	}

	// CreateLocation validation failures.
	createLocBad := []string{
		`{bad json`,
		fmt.Sprintf(`{"name":"%s"}`, strings.Repeat("a", maxLocationNameLen+1)),
		fmt.Sprintf(`{"name":"ok","description":"%s"}`, strings.Repeat("d", maxItemTextLen+1)),
		`{"name":"bad\u0000name"}`,
		`{"name":"ok","parent_id":"../escape"}`,
	}
	for i, body := range createLocBad {
		r := httptest.NewRecorder()
		q := httptest.NewRequest(http.MethodPost, "/api/locations", strings.NewReader(body))
		srv.handleCreateLocation(r, q)
		if r.Code != http.StatusBadRequest {
			t.Errorf("createLocBad[%d] status=%d want 400 body=%s", i, r.Code, r.Body.String())
		}
	}

	// UpdateLocation validation failures + circular parent + missing ID.
	updateLocCases := []struct {
		id   string
		body string
		want int
	}{
		{"../bad", `{"name":"x"}`, http.StatusBadRequest},
		{parent.ID, `{bad`, http.StatusBadRequest},
		{parent.ID, fmt.Sprintf(`{"name":"%s"}`, strings.Repeat("a", maxLocationNameLen+1)), http.StatusBadRequest},
		{parent.ID, `{"name":"ok","description":"bad\u0000desc"}`, http.StatusBadRequest},
		{parent.ID, `{"name":"ok","parent_id":"../escape"}`, http.StatusBadRequest},
		{parent.ID, fmt.Sprintf(`{"name":"Room R129","parent_id":"%s"}`, child.ID), http.StatusBadRequest},
		{"missing-loc-r129", `{"name":"Ghost"}`, http.StatusNotFound},
		{child.ID, fmt.Sprintf(`{"name":"Shelf R129 Updated","description":"Top","parent_id":"%s"}`, parent.ID), http.StatusOK},
	}
	for i, tc := range updateLocCases {
		r := httptest.NewRecorder()
		q := httptest.NewRequest(http.MethodPut, "/api/locations/"+tc.id, strings.NewReader(tc.body))
		q.SetPathValue("id", tc.id)
		srv.handleUpdateLocation(r, q)
		if r.Code != tc.want {
			t.Errorf("updateLocCases[%d] status=%d want %d body=%s", i, r.Code, tc.want, r.Body.String())
		}
	}

	// Labels create/update validation edges.
	r := httptest.NewRecorder()
	q := httptest.NewRequest(http.MethodPost, "/api/labels", strings.NewReader(`{"name":"SciFi R129","color":"#123456"}`))
	srv.handleCreateLabel(r, q)
	if r.Code != http.StatusCreated {
		t.Fatalf("create label status=%d body=%s", r.Code, r.Body.String())
	}
	var lbl db.Label
	_ = json.Unmarshal(r.Body.Bytes(), &lbl)

	for _, tc := range []struct {
		id   string
		body string
		want int
	}{
		{"../bad", `{"name":"ok"}`, http.StatusBadRequest},
		{lbl.ID, `{bad`, http.StatusBadRequest},
		{lbl.ID, fmt.Sprintf(`{"name":"%s"}`, strings.Repeat("l", maxResourceIDLen+1)), http.StatusBadRequest},
		{lbl.ID, fmt.Sprintf(`{"name":"ok","color":"%s"}`, strings.Repeat("c", maxItemCodeLen+1)), http.StatusBadRequest},
		{lbl.ID, `{"name":"bad\u0000"}`, http.StatusBadRequest},
		{"missing-lbl-r129", `{"name":"Ghost"}`, http.StatusNotFound},
		{lbl.ID, `{"name":"SciFi Updated R129","color":"#ABCDEF"}`, http.StatusOK},
	} {
		recL := httptest.NewRecorder()
		reqL := httptest.NewRequest(http.MethodPut, "/api/labels/"+tc.id, strings.NewReader(tc.body))
		reqL.SetPathValue("id", tc.id)
		srv.handleUpdateLabel(recL, reqL)
		if recL.Code != tc.want {
			t.Errorf("updateLabel id=%q status=%d want %d body=%s", tc.id, recL.Code, tc.want, recL.Body.String())
		}
	}

	// Series update validation edges.
	if _, err := store.CreateItem(ctx, db.ItemInput{
		Title:        "Series Book R129",
		SeriesName:   "Saga R129",
		VolumeNumber: "1",
		ItemType:     "comic",
	}); err != nil {
		t.Fatalf("CreateItem: %v", err)
	}
	seriesList, err := store.ListSeries(ctx)
	if err != nil || len(seriesList) == 0 {
		t.Fatalf("ListSeries: len=%d err=%v", len(seriesList), err)
	}
	sid := seriesList[0].ID

	for _, tc := range []struct {
		id   string
		body string
		want int
	}{
		{"../bad", `{}`, http.StatusBadRequest},
		{sid, `{bad`, http.StatusBadRequest},
		{sid, fmt.Sprintf(`{"item_type":"%s"}`, strings.Repeat("t", maxItemShortFieldLen+1)), http.StatusBadRequest},
		{sid, fmt.Sprintf(`{"publisher":"%s"}`, strings.Repeat("p", 301)), http.StatusBadRequest},
		{sid, `{"notes":"bad\u0000notes"}`, http.StatusBadRequest},
		{sid, `{"expected_total":-1}`, http.StatusBadRequest},
		{sid, fmt.Sprintf(`{"expected_total":%d}`, maxExpectedTotal+1), http.StatusBadRequest},
		{"missing-series-r129", `{"notes":"ghost"}`, http.StatusNotFound},
		{sid, `{"item_type":"comic","publisher":"Pub R129","expected_total":12,"notes":"Complete"}`, http.StatusOK},
	} {
		recS := httptest.NewRecorder()
		reqS := httptest.NewRequest(http.MethodPut, "/api/series/"+tc.id, strings.NewReader(tc.body))
		reqS.SetPathValue("id", tc.id)
		srv.handleUpdateSeries(recS, reqS)
		if recS.Code != tc.want {
			t.Errorf("updateSeries id=%q status=%d want %d body=%s", tc.id, recS.Code, tc.want, recS.Body.String())
		}
	}
}

func TestAPIHardenR129_ExportSeriesAndCSVFormulaSanitizationRace(t *testing.T) {
	t.Parallel()

	origItem := db.Item{
		ID:       "=item1",
		Title:    "\u200b=CMD|calc",
		Authors:  "+Author",
		Labels:   []db.Label{{ID: "@l1", Name: "=Label"}},
		ItemType: "book",
	}
	origSeries := db.Series{
		ID:       "=s1",
		Name:     "+Series",
		ItemType: "book",
		Notes:    "@note",
		Items:    []db.Item{origItem},
	}
	safeSeries := sanitizeExportSeries(origSeries)
	if !strings.HasPrefix(safeSeries.ID, "'") || !strings.HasPrefix(safeSeries.Name, "'") || !strings.HasPrefix(safeSeries.Notes, "'") {
		t.Fatalf("sanitizeExportSeries failed to guard series fields: %+v", safeSeries)
	}
	if len(safeSeries.Items) != 1 || !strings.HasPrefix(safeSeries.Items[0].Title, "'") || !strings.HasPrefix(safeSeries.Items[0].Labels[0].Name, "'") {
		t.Fatalf("sanitizeExportSeries failed to guard nested items/labels: %+v", safeSeries.Items)
	}
	// Original slice must not be mutated.
	if origSeries.Items[0].Title != "\u200b=CMD|calc" || origSeries.Items[0].Labels[0].Name != "=Label" {
		t.Fatalf("sanitizeExportSeries mutated source slice")
	}

	store := openTestAPIStore(t)
	srv := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil)
	ctx := context.Background()
	if _, err := store.CreateItem(ctx, db.ItemInput{
		Title:      "=SUM(A1:A2)",
		SeriesName: "+Dangerous Series",
		Authors:    "@Author",
		ItemType:   "book",
	}); err != nil {
		t.Fatalf("CreateItem: %v", err)
	}

	const workers = 10
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(id int) {
			defer wg.Done()
			if id%2 == 0 {
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodGet, "/api/export/json", nil)
				srv.handleExportJSON(rec, req)
				if rec.Code != http.StatusOK {
					t.Errorf("export json status=%d", rec.Code)
					return
				}
				var payload struct {
					Items  []db.Item   `json:"items"`
					Series []db.Series `json:"series"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
					t.Errorf("unmarshal json export: %v", err)
					return
				}
				if len(payload.Items) != 1 || !strings.HasPrefix(payload.Items[0].Title, "'") {
					t.Errorf("json export item title not sanitized: %+v", payload.Items)
				}
				if len(payload.Series) != 1 || !strings.HasPrefix(payload.Series[0].Name, "'") {
					t.Errorf("json export series name not sanitized: %+v", payload.Series)
				}
			} else {
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodGet, "/api/export/csv", nil)
				srv.handleExportCSV(rec, req)
				if rec.Code != http.StatusOK {
					t.Errorf("export csv status=%d", rec.Code)
					return
				}
				rows, err := csv.NewReader(strings.NewReader(rec.Body.String())).ReadAll()
				if err != nil || len(rows) != 2 {
					t.Errorf("csv rows=%d err=%v", len(rows), err)
					return
				}
				joined := strings.Join(rows[1], "|")
				if !strings.Contains(joined, "'=SUM(A1:A2)") || !strings.Contains(joined, "'+Dangerous Series") {
					t.Errorf("csv export row not sanitized: %q", joined)
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestAPIHardenR129_BulkImportCSVAndJSONEdgeCasesRace(t *testing.T) {
	t.Parallel()

	// BOM + blank lines + header + valid row + invalid year/pages/rating + over-column data row.
	overCols := strings.Repeat("x,", maxCSVColumns+2) + "end"
	rawCSV := "\xef\xbb\xbf\n\ntitle,authors,isbn,published_year,page_count,rating\n" +
		"Valid R129,Author A,9780306406157,2024,320,5\n" +
		"Bad Year,Author B,,99999,100,3\n" +
		"Bad Pages,Author C,,2020,200000,3\n" +
		"Bad Rating,Author D,,2020,100,9\n" +
		overCols + "\n" +
		"Bad NUL\x00Title,Author E,,2020,100,2\n"

	batch := parseImportCSV(rawCSV, bulkImportDefaults{ItemType: "comic", ReadingStatus: "unread"})
	if len(batch.rows) != 1 {
		t.Fatalf("expected 1 valid CSV row, got %d (invalid=%+v)", len(batch.rows), batch.invalid)
	}
	if batch.rows[0].Line != 4 || batch.rows[0].Input.ItemType != "comic" {
		t.Fatalf("unexpected row metadata: line=%d input=%+v", batch.rows[0].Line, batch.rows[0].Input)
	}
	if len(batch.invalid) != 5 {
		t.Fatalf("expected 5 invalid CSV rows, got %d: %+v", len(batch.invalid), batch.invalid)
	}

	// Unclosed quote terminates without infinite loop.
	unclosed := "title\n\"unterminated"
	ub := parseImportCSV(unclosed, bulkImportDefaults{})
	if len(ub.invalid) != 1 || ub.totalCount != 1 {
		t.Fatalf("unclosed quote batch = %+v", ub)
	}

	// Header with too many columns stops immediately.
	hdrTooWide := strings.Repeat("title,", maxCSVColumns+1) + "end\nValid"
	hb := parseImportCSV(hdrTooWide, bulkImportDefaults{})
	if len(hb.rows) != 0 || len(hb.invalid) != 1 || hb.invalid[0].Reason != "too many CSV columns" {
		t.Fatalf("wide header batch = %+v", hb)
	}

	// Headerless 5-column row (ISBN first vs Title first) + 1-column ISBN vs Title.
	headerless := "9780306406157,Book One,Author One,Series One,1\n" +
		"Book Two,0306406152,Author Two,Series Two,2\n" +
		"9780140449136\n" +
		"Title Only\n"
	hlb := parseImportCSV(headerless, bulkImportDefaults{})
	if len(hlb.rows) != 4 || len(hlb.invalid) != 0 {
		t.Fatalf("headerless batch rows=%d invalid=%+v", len(hlb.rows), hlb.invalid)
	}
	if hlb.rows[0].Input.ISBN13 != "9780306406157" || hlb.rows[0].Input.Title != "Book One" || hlb.rows[0].Input.VolumeNumber != "1" {
		t.Fatalf("headerless row 0 = %+v", hlb.rows[0].Input)
	}
	if hlb.rows[1].Input.ISBN10 != "0306406152" || hlb.rows[1].Input.Title != "Book Two" {
		t.Fatalf("headerless row 1 = %+v", hlb.rows[1].Input)
	}

	// importConcurrencyTracker race and idempotent release.
	var tr importConcurrencyTracker
	rel, ok := tr.acquire("user-r129")
	if !ok {
		t.Fatalf("expected first acquire to succeed")
	}
	var rejected atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if r2, ok2 := tr.acquire("user-r129"); ok2 {
				r2()
				t.Errorf("concurrent acquire should have been blocked")
			} else {
				rejected.Add(1)
			}
		}()
	}
	wg.Wait()
	if rejected.Load() != 8 {
		t.Fatalf("expected 8 rejections, got %d", rejected.Load())
	}
	rel()
	rel() // idempotent second release
	rel3, ok3 := tr.acquire("user-r129")
	if !ok3 {
		t.Fatalf("expected acquire after release to succeed")
	}
	rel3()
}

func TestAPIHardenR129_ScanCandidateTransitionsAndDuplicateKeysRace(t *testing.T) {
	store := openTestAPIStore(t)
	srv := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil)
	ctx := context.Background()

	// Cross-format ISBN-10/13 canonicalization, reversed fields, and invalid checksum filtering.
	keys1 := itemDuplicateMatchKeys("Saga", "1", "Book", "Author", "0306406152", "")
	keys2 := itemDuplicateMatchKeys("Saga", "1", "Book", "Author", "9780306406157", "0306406152")
	hasCanon := func(ks []string, want string) bool {
		for _, k := range ks {
			if k == want {
				return true
			}
		}
		return false
	}
	if !hasCanon(keys1, "isbn:9780306406157") || !hasCanon(keys2, "isbn:9780306406157") {
		t.Fatalf("expected canonical isbn:9780306406157 in keys1=%v keys2=%v", keys1, keys2)
	}
	badKeys := itemDuplicateMatchKeys("", "", "Title", "Author", "0000000001", "9780000000001")
	for _, k := range badKeys {
		if strings.HasPrefix(k, "isbn:") {
			t.Fatalf("invalid ISBN checksum leaked into match keys: %v", badKeys)
		}
	}

	sess, err := store.CreateScanSession(ctx, "scan.jpg", "image/jpeg", 100, 100, "", "gemini-2.5-flash")
	if err != nil {
		t.Fatalf("CreateScanSession: %v", err)
	}
	saved, err := store.SaveScanResults(ctx, sess.ID, "reviewing", "", []db.ScanCandidateInput{
		{Position: 1, Title: "Spine R129", ItemType: "book", Confidence: "high"},
	})
	if err != nil || len(saved.Candidates) != 1 {
		t.Fatalf("SaveScanResults: %v len=%d", err, len(saved.Candidates))
	}
	cid := saved.Candidates[0].ID

	// Invalid IDs return 400.
	for _, fn := range []http.HandlerFunc{srv.handleSkipCandidate, srv.handleReopenCandidate} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/scans/bad/skip", nil)
		req.SetPathValue("id", "../bad")
		req.SetPathValue("cid", cid)
		fn(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid sid status=%d want 400", rec.Code)
		}
	}

	// Missing candidate returns 404.
	rec404 := httptest.NewRecorder()
	req404 := httptest.NewRequest(http.MethodPost, "/api/scans/"+sess.ID+"/candidates/missing/skip", nil)
	req404.SetPathValue("id", sess.ID)
	req404.SetPathValue("cid", "missing-cid-r129")
	srv.handleSkipCandidate(rec404, req404)
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("missing candidate skip status=%d want 404", rec404.Code)
	}

	// Concurrent skip/reopen transitions serialized by per-session lock.
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/api/scans/"+sess.ID+"/candidates/"+cid, nil)
			req.SetPathValue("id", sess.ID)
			req.SetPathValue("cid", cid)
			if idx%2 == 0 {
				srv.handleSkipCandidate(rec, req)
			} else {
				srv.handleReopenCandidate(rec, req)
			}
			if rec.Code != http.StatusOK {
				t.Errorf("worker %d transition status=%d body=%s", idx, rec.Code, rec.Body.String())
			}
		}(i)
	}
	wg.Wait()
}

func TestAPIHardenR129_IDTokenRevocationOverflowAndBackupDB(t *testing.T) {
	store := openTestAPIStore(t)
	ctx := context.Background()
	dataDir := t.TempDir()
	srv := NewServer(config.Config{
		AuthMode:    "firebase",
		DataDir:     dataDir,
		VisionModel: "custom-vision-r129",
	}, store, nil, nil, nil)

	// isAllowedModel checks allowlist, configured custom model, and blanks.
	if srv.isAllowedModel("   ") || srv.isAllowedModel("unknown-model-r129") {
		t.Fatalf("unexpected model allowed")
	}
	if !srv.isAllowedModel("custom-vision-r129") || !srv.isAllowedModel("gemini-4-helium") {
		t.Fatalf("expected custom and allowlisted models to be accepted")
	}

	// isIDTokenRevoked edge cases including math.MaxInt64 (no overflow).
	uid := "uid-rev-r129"
	uCtx := verifiedUserCtx(uid, "rev-r129@example.test")
	if !srv.isIDTokenRevoked(uCtx, nil) || !srv.isIDTokenRevoked(uCtx, &auth.User{UID: ""}) {
		t.Fatalf("nil user or empty UID must fail closed")
	}
	watermark := time.Now().UnixNano()
	if err := store.SetSetting(uCtx, settingSessionRevokedAfter, fmt.Sprintf("%d", watermark)); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	srv.invalidateRevocationCache(uid)
	if !srv.isIDTokenRevoked(uCtx, &auth.User{UID: uid, IssuedAt: 0}) {
		t.Fatalf("IssuedAt=0 must be revoked when watermark > 0")
	}
	if srv.isIDTokenRevoked(uCtx, &auth.User{UID: uid, IssuedAt: math.MaxInt64}) {
		t.Fatalf("IssuedAt=math.MaxInt64 should not overflow into negative/revoked")
	}

	// BackupDB: rate limited -> 429, busy semaphore -> 503, success strips Gemini secrets.
	if err := store.SetSetting(ctx, settingGeminiKey, "enc-dummy-secret-r129"); err != nil {
		t.Fatalf("SetSetting gemini_api_key: %v", err)
	}
	if err := store.SetSetting(ctx, settingGeminiFingerprint, "fp-r129"); err != nil {
		t.Fatalf("SetSetting fp: %v", err)
	}
	if err := store.SetSetting(ctx, settingGeminiTier, "paid"); err != nil {
		t.Fatalf("SetSetting tier: %v", err)
	}
	if err := store.SetSetting(ctx, settingGeminiKeyStatus, "valid"); err != nil {
		t.Fatalf("SetSetting status: %v", err)
	}
	if _, err := store.CreateItem(ctx, db.ItemInput{Title: "Backup Book R129", ItemType: "book"}); err != nil {
		t.Fatalf("CreateItem: %v", err)
	}

	// Busy semaphore returns 503 when all slots are held.
	for i := 0; i < cap(srv.backupSem); i++ {
		srv.backupSem <- struct{}{}
	}
	recBusy := httptest.NewRecorder()
	reqBusy := httptest.NewRequest(http.MethodGet, "/api/backup", nil)
	srv.handleBackupDB(recBusy, reqBusy)
	for i := 0; i < cap(srv.backupSem); i++ {
		<-srv.backupSem
	}
	if recBusy.Code != http.StatusServiceUnavailable {
		t.Fatalf("busy backup status=%d want 503 bodyLen=%d", recBusy.Code, recBusy.Body.Len())
	}

	// Rate limited returns 429.
	srv.BackupLimiter = newUserRateLimiter(0, time.Minute)
	recRL := httptest.NewRecorder()
	srv.handleBackupDB(recRL, httptest.NewRequest(http.MethodGet, "/api/backup", nil))
	if recRL.Code != http.StatusTooManyRequests {
		t.Fatalf("rate-limited backup status=%d want 429", recRL.Code)
	}

	// Successful backup downloads valid SQLite file stripped of API key settings.
	srv.BackupLimiter = newUserRateLimiter(5, time.Minute)
	recOK := httptest.NewRecorder()
	srv.handleBackupDB(recOK, httptest.NewRequest(http.MethodGet, "/api/backup", nil))
	if recOK.Code != http.StatusOK {
		t.Fatalf("backup ok status=%d body=%s", recOK.Code, recOK.Body.String())
	}
	if gotCT := recOK.Header().Get("Content-Type"); gotCT != "application/x-sqlite3" {
		t.Fatalf("backup Content-Type=%q", gotCT)
	}
	if !bytes.HasPrefix(recOK.Body.Bytes(), []byte("SQLite format 3\x00")) {
		t.Fatalf("backup payload is not a valid SQLite file")
	}
	backupFile := filepath.Join(t.TempDir(), "downloaded.db")
	if err := os.WriteFile(backupFile, recOK.Body.Bytes(), 0o600); err != nil {
		t.Fatalf("write backup file: %v", err)
	}
	bakStore, err := db.Open(ctx, backupFile)
	if err != nil {
		t.Fatalf("open backup db: %v", err)
	}
	defer func() { _ = bakStore.Close() }()
	for _, k := range []string{settingGeminiKey, settingGeminiFingerprint, settingGeminiTier, settingGeminiKeyStatus} {
		v, err := bakStore.GetSetting(ctx, k)
		if err != nil || v != "" {
			t.Fatalf("backup leaked setting %q=%q err=%v", k, v, err)
		}
	}
	items, total, err := bakStore.ListItems(ctx, db.ItemFilter{Limit: 10})
	if err != nil || total != 1 || items[0].Title != "Backup Book R129" {
		t.Fatalf("backup items mismatch: total=%d items=%+v err=%v", total, items, err)
	}
}

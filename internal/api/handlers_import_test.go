package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/db"
)

func newBulkImportTestServer(t *testing.T) *Server {
	t.Helper()
	store, err := db.Open(context.Background(), filepath.Join(t.TempDir(), "shelfbox.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil)
}

func TestBulkImportEndpoints(t *testing.T) {
	srv := newBulkImportTestServer(t)
	h := srv.Handler()

	// 1. Happy path via text/csv with header matching export schema
	csvPayload := strings.Join([]string{
		"title,authors,series_name,volume_number,isbn13,published_year,reading_status,rating",
		"The Go Programming Language,Donovan & Kernighan,,,978-0-13-419044-0,2015,read,5",
		"Bad Year Book,,,,978-0-306-40615-7,notayear,unread,3",
		"Invalid ISBN Book,,,,978-0-306-40615-9,2020,unread,2",
		"",
		"Lanfeust de Troy,Arleston,Lanfeust,1,9782877642460,1994,read,5",
	}, "\n")

	req := httptest.NewRequest(http.MethodPost, "/api/items/import", strings.NewReader(csvPayload))
	req.Header.Set("Content-Type", "text/csv; charset=utf-8")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	var got db.BulkImportResult
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got.Summary.Total != 4 || got.Summary.Created != 2 || got.Summary.Invalid != 2 || got.Summary.DuplicateSkipped != 0 {
		t.Fatalf("unexpected CSV import result: %+v", got)
	}
	if got.Results[1].Line != 3 || got.Results[1].Reason != "invalid published_year" {
		t.Fatalf("expected line 3 invalid published_year, got %+v", got.Results[1])
	}
	if got.Results[2].Line != 4 || got.Results[2].Reason != "invalid ISBN-13" {
		t.Fatalf("expected line 4 invalid ISBN-13, got %+v", got.Results[2])
	}

	// 2. Retry same CSV -> both previously created rows must be duplicate_skipped
	req2 := httptest.NewRequest(http.MethodPost, "/api/items/import", strings.NewReader(csvPayload))
	req2.Header.Set("Content-Type", "text/csv")
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("retry expected 200, got %d body=%s", rec2.Code, rec2.Body.String())
	}
	var retry db.BulkImportResult
	if err := json.Unmarshal(rec2.Body.Bytes(), &retry); err != nil {
		t.Fatalf("decode retry: %v", err)
	}
	if retry.Summary.Created != 0 || retry.Summary.DuplicateSkipped != 2 || retry.Summary.Invalid != 2 {
		t.Fatalf("expected 2 duplicate_skipped on retry, got %+v", retry)
	}

	// 3. JSON {csv: ...} headerless ISBN list with defaults
	bodyJSON := `{"csv":"0-306-40615-2\n978-0-306-40615-7\n0-201-63361-2,Design Patterns","default_reading_status":"wishlist","default_item_type":"book"}`
	req3 := httptest.NewRequest(http.MethodPost, "/api/items/import", strings.NewReader(bodyJSON))
	req3.Header.Set("Content-Type", "application/json")
	rec3 := httptest.NewRecorder()
	h.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusOK {
		t.Fatalf("JSON csv expected 200, got %d body=%s", rec3.Code, rec3.Body.String())
	}
	var res3 db.BulkImportResult
	if err := json.Unmarshal(rec3.Body.Bytes(), &res3); err != nil {
		t.Fatalf("decode res3: %v", err)
	}
	if res3.Summary.Created != 2 || res3.Summary.DuplicateSkipped != 1 {
		t.Fatalf("unexpected JSON csv result: %+v", res3)
	}

	// 4. JSON {items: [...]} and {isbns: [...]}
	req4 := httptest.NewRequest(http.MethodPost, "/api/items/import", strings.NewReader(`{"isbns":["978-0-13-468599-1","978-0-13-419044-0"]}`))
	req4.Header.Set("Content-Type", "application/json")
	rec4 := httptest.NewRecorder()
	h.ServeHTTP(rec4, req4)
	if rec4.Code != http.StatusOK {
		t.Fatalf("JSON isbns expected 200, got %d body=%s", rec4.Code, rec4.Body.String())
	}
	var res4 db.BulkImportResult
	if err := json.Unmarshal(rec4.Body.Bytes(), &res4); err != nil {
		t.Fatalf("decode res4: %v", err)
	}
	if res4.Summary.Created != 1 || res4.Summary.DuplicateSkipped != 1 {
		t.Fatalf("unexpected JSON isbns result: %+v", res4)
	}
}

func TestBulkImportValidationLimitsAndAuth(t *testing.T) {
	srv := newBulkImportTestServer(t)
	h := srv.Handler()

	cases := []struct {
		name        string
		contentType string
		body        string
		wantCode    int
	}{
		{name: "empty body", contentType: "application/json", body: "", wantCode: http.StatusBadRequest},
		{name: "empty csv", contentType: "text/csv", body: "   \n  \n", wantCode: http.StatusBadRequest},
		{name: "invalid json", contentType: "application/json", body: "{not json", wantCode: http.StatusBadRequest},
		{name: "trailing json", contentType: "application/json", body: `{"isbns":["9780306406157"]} {}`, wantCode: http.StatusBadRequest},
		{name: "no rows json", contentType: "application/json", body: `{}`, wantCode: http.StatusBadRequest},
		{name: "invalid default location", contentType: "application/json", body: `{"default_location_id":"../bad","isbns":["9780306406157"]}`, wantCode: http.StatusBadRequest},
		{
			name:        "oversized payload 413",
			contentType: "text/csv",
			body:        strings.Repeat("a", maxBulkImportBodyBytes+64),
			wantCode:    http.StatusRequestEntityTooLarge,
		},
		{
			name:        "oversized batch 201 rows 400",
			contentType: "text/csv",
			body: func() string {
				var b strings.Builder
				for i := 0; i < db.MaxBulkImportRows+1; i++ {
					fmt.Fprintf(&b, "Book %d\n", i)
				}
				return b.String()
			}(),
			wantCode: http.StatusBadRequest,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/items/import", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", tc.contentType)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.wantCode {
				t.Fatalf("got status %d, want %d body=%s", rec.Code, tc.wantCode, rec.Body.String())
			}
		})
	}

	// Malformed quoted CSV row must report invalid without crashing or returning 500
	badQuoteReq := httptest.NewRequest(http.MethodPost, "/api/items/import", strings.NewReader("title,isbn13\n\"Unclosed quote,9780306406157\n"))
	badQuoteReq.Header.Set("Content-Type", "text/csv")
	badQuoteRec := httptest.NewRecorder()
	h.ServeHTTP(badQuoteRec, badQuoteReq)
	if badQuoteRec.Code != http.StatusOK {
		t.Fatalf("malformed quote expected 200 per-row invalid, got %d body=%s", badQuoteRec.Code, badQuoteRec.Body.String())
	}
	var badRes db.BulkImportResult
	if err := json.Unmarshal(badQuoteRec.Body.Bytes(), &badRes); err != nil {
		t.Fatalf("decode badRes: %v", err)
	}
	if badRes.Summary.Invalid != 1 || badRes.Summary.Created != 0 {
		t.Fatalf("expected 1 invalid row, got %+v", badRes)
	}

	// Auth parity: firebase mode without credentials must return 401
	authCfg := config.Config{
		AuthMode:            "firebase",
		FirebaseProjectID:   "test-project",
		StorageBackend:      "firestore",
		SessionSecret:       strings.Repeat("s", 32),
		KeyEncryptionSecret: strings.Repeat("k", 32),
		PublicBaseURL:       "https://shelfbox.example",
	}
	authSrv := NewServer(authCfg, srv.Store, nil, nil, nil)
	unauthReq := httptest.NewRequest(http.MethodPost, "/api/items/import", bytes.NewBufferString(`{"isbns":["9780306406157"]}`))
	unauthReq.Header.Set("Content-Type", "application/json")
	unauthReq.Header.Set("Origin", "https://shelfbox.example")
	unauthRec := httptest.NewRecorder()
	authSrv.Handler().ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauthorized, got %d body=%s", unauthRec.Code, unauthRec.Body.String())
	}

	// Rate limit returns 429
	srv.ImportLimiter = newUserRateLimiter(1, time.Hour)
	r1 := httptest.NewRequest(http.MethodPost, "/api/items/import", strings.NewReader(`{"items":[{"title":"One"}]}`))
	r1.Header.Set("Content-Type", "application/json")
	w1 := httptest.NewRecorder()
	h.ServeHTTP(w1, r1)
	if w1.Code != http.StatusOK {
		t.Fatalf("first limited request expected 200, got %d", w1.Code)
	}
	r2 := httptest.NewRequest(http.MethodPost, "/api/items/import", strings.NewReader(`{"items":[{"title":"Two"}]}`))
	r2.Header.Set("Content-Type", "application/json")
	w2 := httptest.NewRecorder()
	h.ServeHTTP(w2, r2)
	if w2.Code != http.StatusTooManyRequests {
		t.Fatalf("second limited request expected 429, got %d", w2.Code)
	}
}

func TestBulkImportConcurrentIdempotency(t *testing.T) {
	srv := newBulkImportTestServer(t)
	h := srv.Handler()

	payload := `{"isbns":["978-0-306-40615-7"]}`
	var wg sync.WaitGroup
	var mu sync.Mutex
	totalCreated := 0
	totalSkipped := 0

	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/api/items/import", strings.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Forwarded-For", fmt.Sprintf("198.51.100.%d", idx+20))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Errorf("concurrent import expected 200, got %d body=%s", rec.Code, rec.Body.String())
				return
			}
			var res db.BulkImportResult
			if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
				t.Errorf("decode: %v", err)
				return
			}
			mu.Lock()
			totalCreated += res.Summary.Created
			totalSkipped += res.Summary.DuplicateSkipped
			mu.Unlock()
		}(i)
	}
	wg.Wait()
	if totalCreated != 1 || totalSkipped != 5 {
		t.Fatalf("expected 1 created and 5 skipped under concurrent retry, got created=%d skipped=%d", totalCreated, totalSkipped)
	}
}

func TestBulkImportScalarUTF8AndCSVCaps(t *testing.T) {
	srv := newBulkImportTestServer(t)
	h := srv.Handler()

	// JSON items[] must reject out-of-range published_year, page_count, rating, and NUL/invalid UTF-8.
	badJSON := `{"items":[
		{"title":"NegYear","published_year":-10},
		{"title":"BigPages","page_count":200000},
		{"title":"BadRating","rating":9},
		{"title":"NulTitle\u0000x"}
	]}`
	req := httptest.NewRequest(http.MethodPost, "/api/items/import", strings.NewReader(badJSON))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 with per-row invalids, got %d body=%s", rec.Code, rec.Body.String())
	}
	var res db.BulkImportResult
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if res.Summary.Invalid != 4 || res.Summary.Created != 0 {
		t.Fatalf("expected 4 invalid rows, got %+v", res)
	}

	// Raw invalid UTF-8 byte in CSV must be rejected per-row.
	reqUTF8 := httptest.NewRequest(http.MethodPost, "/api/items/import", bytes.NewReader([]byte("title\nBad\xffUTF8\nGood Book\n")))
	reqUTF8.Header.Set("Content-Type", "text/csv")
	recUTF8 := httptest.NewRecorder()
	h.ServeHTTP(recUTF8, reqUTF8)
	if recUTF8.Code != http.StatusOK {
		t.Fatalf("expected 200 for invalid UTF-8 row, got %d", recUTF8.Code)
	}
	var utf8Res db.BulkImportResult
	_ = json.Unmarshal(recUTF8.Body.Bytes(), &utf8Res)
	if utf8Res.Summary.Invalid != 1 || utf8Res.Summary.Created != 1 {
		t.Fatalf("expected 1 invalid / 1 created for invalid UTF-8 CSV, got %+v", utf8Res)
	}

	// > maxCSVColumns header row rejected safely.
	wideHeader := strings.Repeat("title,", maxCSVColumns+5) + "notes\n"
	reqWide := httptest.NewRequest(http.MethodPost, "/api/items/import", strings.NewReader(wideHeader))
	reqWide.Header.Set("Content-Type", "text/csv")
	recWide := httptest.NewRecorder()
	h.ServeHTTP(recWide, reqWide)
	if recWide.Code != http.StatusOK {
		t.Fatalf("expected 200 with invalid wide header, got %d body=%s", recWide.Code, recWide.Body.String())
	}
	var wideRes db.BulkImportResult
	_ = json.Unmarshal(recWide.Body.Bytes(), &wideRes)
	if wideRes.Summary.Invalid != 1 || wideRes.Summary.Created != 0 {
		t.Fatalf("expected 1 invalid row for wide header, got %+v", wideRes)
	}

	// Oversized default_reading_status rejected upfront with 400.
	reqDef := httptest.NewRequest(http.MethodPost, "/api/items/import", strings.NewReader(`{"default_reading_status":"`+strings.Repeat("x", maxItemShortFieldLen+1)+`","items":[{"title":"A"}]}`))
	reqDef.Header.Set("Content-Type", "application/json")
	recDef := httptest.NewRecorder()
	h.ServeHTTP(recDef, reqDef)
	if recDef.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for oversized default_reading_status, got %d body=%s", recDef.Code, recDef.Body.String())
	}
}

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/db"
)

func TestBulkImportConcurrentMixedBatchesAndReads(t *testing.T) {
	srv := newBulkImportTestServer(t)
	h := srv.Handler()

	// Pre-define 5 unique valid ISBN pairs (ISBN-10 / ISBN-13) sent concurrently across CSV, JSON items, and JSON isbns.
	payloads := []struct {
		contentType string
		body        string
	}{
		{
			contentType: "text/csv; charset=utf-8",
			body: strings.Join([]string{
				"\xef\xbb\xbfisbn,title,authors",
				"0-306-40615-2,Book One,Author A",
				"978-0-201-63361-0,Design Patterns,GoF",
				"978-0-13-419044-0,The Go Programming Language,Donovan & Kernighan",
			}, "\r\n"),
		},
		{
			contentType: "application/json",
			body:        `{"items":[{"isbn13":"978-0-306-40615-7","title":"Book One Alt"},{"isbn10":"0-201-63361-2","title":"Design Patterns Alt"},{"isbn":"978-0-13-468599-1","title":"Effective Java"}]}`,
		},
		{
			contentType: "application/json",
			body:        `{"isbns":["9780306406157","0-13-419044-0","978-0-13-468599-1","978-2-87764-246-0"]}`,
		},
		{
			contentType: "text/plain",
			body:        "978 0\u2013306\u201440615 7\n0201633612\n9782877642460\n",
		},
	}

	const rounds = 3
	totalWriters := len(payloads) * rounds
	var wg sync.WaitGroup
	var totalCreated, totalSkipped, totalInvalid atomic.Int64
	var readErrors atomic.Int64

	// Launch concurrent GET /api/items readers alongside bulk imports.
	stopReads := make(chan struct{})
	var readWG sync.WaitGroup
	for i := 0; i < 4; i++ {
		readWG.Add(1)
		go func() {
			defer readWG.Done()
			for {
				select {
				case <-stopReads:
					return
				default:
					req := httptest.NewRequest(http.MethodGet, "/api/items", nil)
					rec := httptest.NewRecorder()
					h.ServeHTTP(rec, req)
					if rec.Code != http.StatusOK {
						readErrors.Add(1)
					}
				}
			}
		}()
	}

	for w := 0; w < totalWriters; w++ {
		p := payloads[w%len(payloads)]
		wg.Add(1)
		go func(idx int, ct, body string) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/api/items/import", strings.NewReader(body))
			req.Header.Set("Content-Type", ct)
			req.Header.Set("X-Forwarded-For", fmt.Sprintf("198.51.100.%d", idx+1))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Errorf("concurrent import status=%d body=%s", rec.Code, rec.Body.String())
				return
			}
			var res db.BulkImportResult
			if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
				t.Errorf("decode BulkImportResult: %v", err)
				return
			}
			totalCreated.Add(int64(res.Summary.Created))
			totalSkipped.Add(int64(res.Summary.DuplicateSkipped))
			totalInvalid.Add(int64(res.Summary.Invalid))
		}(w, p.contentType, p.body)
	}
	wg.Wait()
	close(stopReads)
	readWG.Wait()

	if readErrors.Load() != 0 {
		t.Fatalf("expected 0 concurrent read errors, got %d", readErrors.Load())
	}
	// Total valid entries across all payloads: (3 + 3 + 4 + 3) * 3 = 39; unique valid ISBNs = 5.
	if got := totalCreated.Load(); got != 5 {
		t.Fatalf("expected exactly 5 created items, got %d", got)
	}
	if got := totalSkipped.Load(); got != 34 {
		t.Fatalf("expected 34 duplicate_skipped, got %d", got)
	}
	if got := totalInvalid.Load(); got != 0 {
		t.Fatalf("expected 0 invalid, got %d", got)
	}

	// Verify DB holds exactly 5 items with no duplicates.
	listed, _, err := srv.Store.ListItems(context.Background(), db.ItemFilter{Limit: 50})
	if err != nil {
		t.Fatalf("ListItems: %v", err)
	}
	if len(listed) != 5 {
		t.Fatalf("expected 5 persisted items, got %d", len(listed))
	}
}

func TestBulkImportConcurrentRateLimiter(t *testing.T) {
	srv := newBulkImportTestServer(t)
	const limit = 3
	srv.ImportLimiter = newUserRateLimiter(limit, time.Hour)
	h := srv.Handler()

	const total = 12
	var wg sync.WaitGroup
	var okCount, rlCount atomic.Int64

	for i := 0; i < total; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			body := fmt.Sprintf(`{"items":[{"title":"Limited Book %d"}]}`, idx)
			req := httptest.NewRequest(http.MethodPost, "/api/items/import", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			switch rec.Code {
			case http.StatusOK:
				okCount.Add(1)
			case http.StatusTooManyRequests:
				rlCount.Add(1)
			default:
				t.Errorf("unexpected status %d body=%s", rec.Code, rec.Body.String())
			}
		}(i)
	}
	wg.Wait()

	if okCount.Load() < 1 || okCount.Load() > limit || okCount.Load()+rlCount.Load() != total {
		t.Fatalf("concurrent per-user limiter mismatch: ok=%d rate_limited=%d (want 1<=ok<=%d, total=%d)",
			okCount.Load(), rlCount.Load(), limit, total)
	}

	// Sequential requests consume the remaining per-user ImportLimiter budget cleanly.
	srv.ImportLimiter = newUserRateLimiter(limit, time.Hour)
	seqOK, seqRL := 0, 0
	for i := 0; i < total; i++ {
		body := fmt.Sprintf(`{"items":[{"title":"Seq Limited Book %d"}]}`, i)
		req := httptest.NewRequest(http.MethodPost, "/api/items/import", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		switch rec.Code {
		case http.StatusOK:
			seqOK++
		case http.StatusTooManyRequests:
			seqRL++
		default:
			t.Errorf("unexpected sequential status %d body=%s", rec.Code, rec.Body.String())
		}
	}
	if seqOK != limit || seqRL != total-limit {
		t.Fatalf("rate limiter mismatch: ok=%d rate_limited=%d (want %d/%d)",
			seqOK, seqRL, limit, total-limit)
	}

	// Distinct X-Forwarded-For IP gets its own independent quota bucket.
	reqOther := httptest.NewRequest(http.MethodPost, "/api/items/import", strings.NewReader(`{"items":[{"title":"Other IP Book"}]}`))
	reqOther.Header.Set("Content-Type", "application/json")
	reqOther.Header.Set("X-Forwarded-For", "198.51.100.42")
	recOther := httptest.NewRecorder()
	h.ServeHTTP(recOther, reqOther)
	if recOther.Code != http.StatusOK {
		t.Fatalf("distinct IP expected 200, got %d body=%s", recOther.Code, recOther.Body.String())
	}
}

func TestBulkImportCSVEdgeCasesAndBounds(t *testing.T) {
	srv := newBulkImportTestServer(t)
	h := srv.Handler()

	t.Run("HeaderOnlyCSVReturns400", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/items/import", strings.NewReader("\xef\xbb\xbftitle,isbn13\r\n  ,  \r\n"))
		req.Header.Set("Content-Type", "text/csv")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for header-only CSV, got %d body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("InvalidNumericRowPreservesNormalizedISBN10", func(t *testing.T) {
		csvBody := strings.Join([]string{
			"title,isbn10,published_year,page_count,rating",
			"Bad Year,0-306-40615-2,99999,100,4",
			"Bad Pages,0-201-63361-2,2020,-5,3",
			"Bad Rating,0-8044-2957-x,2020,100,9",
		}, "\n")
		req := httptest.NewRequest(http.MethodPost, "/api/items/import", strings.NewReader(csvBody))
		req.Header.Set("Content-Type", "text/csv")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d body=%s", rec.Code, rec.Body.String())
		}
		var res db.BulkImportResult
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if res.Summary.Invalid != 3 || res.Summary.Created != 0 {
			t.Fatalf("expected 3 invalid rows, got %+v", res)
		}
		wantISBNs := []string{"0306406152", "0201633612", "080442957X"}
		wantReasons := []string{"invalid published_year", "invalid page_count", "invalid rating"}
		for i := range wantISBNs {
			if res.Results[i].ISBN != wantISBNs[i] || res.Results[i].Reason != wantReasons[i] {
				t.Errorf("row[%d] got isbn=%q reason=%q, want %q / %q",
					i, res.Results[i].ISBN, res.Results[i].Reason, wantISBNs[i], wantReasons[i])
			}
		}
	})

	t.Run("QuotedMultilineAndHeaderlessFiveCols", func(t *testing.T) {
		csvBody := "title,authors,notes,isbn\r\n" +
			"\"Book, With\nNewline\",\"Doe, Jane\",\"Line 1\nLine 2\",978-0-306-40615-7\r\n" +
			"\"Bad Loc\",\"Author\",\"\",,invalid-loc\r\n"
		req := httptest.NewRequest(http.MethodPost, "/api/items/import", strings.NewReader(csvBody))
		req.Header.Set("Content-Type", "text/csv")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d body=%s", rec.Code, rec.Body.String())
		}
		var res db.BulkImportResult
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if res.Summary.Created != 2 {
			t.Fatalf("expected 2 created, got %+v", res)
		}

		// Headerless 5-column row (ISBN, Title, Authors, Series, Volume) + swapped (Title, ISBN)
		hl := "0-201-63361-2,Design Patterns,Gamma et al.,Patterns,1\n" +
			"Clean Code,978-0-13-235088-4,Robert C. Martin\n"
		req2 := httptest.NewRequest(http.MethodPost, "/api/items/import", strings.NewReader(hl))
		req2.Header.Set("Content-Type", "text/plain")
		rec2 := httptest.NewRecorder()
		h.ServeHTTP(rec2, req2)
		if rec2.Code != http.StatusOK {
			t.Fatalf("headerless expected 200, got %d body=%s", rec2.Code, rec2.Body.String())
		}
		var res2 db.BulkImportResult
		if err := json.Unmarshal(rec2.Body.Bytes(), &res2); err != nil {
			t.Fatalf("decode res2: %v", err)
		}
		if res2.Summary.Created != 2 {
			t.Fatalf("expected 2 created from headerless CSV, got %+v", res2)
		}
	})

	t.Run("PerRowInvalidLocationIsolatedAndWhitespaceDefaultRejected", func(t *testing.T) {
		body := `{"items":[{"title":"Bad Loc","location_id":"../escape"},{"title":"Good Book"}]}`
		req := httptest.NewRequest(http.MethodPost, "/api/items/import", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d body=%s", rec.Code, rec.Body.String())
		}
		var res db.BulkImportResult
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if res.Summary.Invalid != 1 || res.Summary.Created != 1 {
			t.Fatalf("expected 1 invalid and 1 created, got %+v", res)
		}

		reqWS := httptest.NewRequest(http.MethodPost, "/api/items/import", strings.NewReader(`{"default_location_id":"   ","items":[{"title":"X"}]}`))
		reqWS.Header.Set("Content-Type", "application/json")
		recWS := httptest.NewRecorder()
		h.ServeHTTP(recWS, reqWS)
		if recWS.Code != http.StatusBadRequest {
			t.Fatalf("whitespace default_location_id expected 400, got %d body=%s", recWS.Code, recWS.Body.String())
		}
	})

	t.Run("ExactMaxBulkImportRowsSucceeds", func(t *testing.T) {
		var b strings.Builder
		for i := 0; i < db.MaxBulkImportRows; i++ {
			fmt.Fprintf(&b, "ExactLimit Book %d\n", i)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/items/import", strings.NewReader(b.String()))
		req.Header.Set("Content-Type", "text/csv")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("exact limit expected 200, got %d body=%s", rec.Code, rec.Body.String())
		}
		var res db.BulkImportResult
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if res.Summary.Created != db.MaxBulkImportRows || res.Summary.Total != db.MaxBulkImportRows {
			t.Fatalf("expected %d created, got %+v", db.MaxBulkImportRows, res.Summary)
		}
	})

	t.Run("CanceledRequestContextHandledCleanly", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		req := httptest.NewRequest(http.MethodPost, "/api/items/import", strings.NewReader(`{"items":[{"title":"Should Fail"}]}`)).WithContext(ctx)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code == http.StatusOK {
			t.Fatalf("expected non-200 for canceled context, got 200 body=%s", rec.Body.String())
		}
	})
}

type concurrencyTrackingStore struct {
	db.Store
	inFlight atomic.Int64
	peak     atomic.Int64
	gate     chan struct{}
}

func (c *concurrencyTrackingStore) BulkImportItems(ctx context.Context, rows []db.ImportItemRow) (db.BulkImportResult, error) {
	cur := c.inFlight.Add(1)
	defer c.inFlight.Add(-1)
	for {
		p := c.peak.Load()
		if cur <= p || c.peak.CompareAndSwap(p, cur) {
			break
		}
	}
	select {
	case <-c.gate:
	case <-ctx.Done():
		return db.BulkImportResult{}, ctx.Err()
	}
	return c.Store.BulkImportItems(ctx, rows)
}

func TestBulkImportConcurrencySemaphoreAndSlotRelease(t *testing.T) {
	srv := newBulkImportTestServer(t)
	srv.importSem = make(chan struct{}, 2)
	tracker := &concurrencyTrackingStore{
		Store: srv.Store,
		gate:  make(chan struct{}),
	}
	srv.Store = tracker
	h := srv.Handler()

	// Pre-canceled request while semaphore is full must return non-200 and not leak slots.
	srv.importSem <- struct{}{}
	srv.importSem <- struct{}{}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	reqC := httptest.NewRequest(http.MethodPost, "/api/items/import", strings.NewReader(`{"items":[{"title":"Canceled"}]}`)).WithContext(canceledCtx)
	reqC.Header.Set("Content-Type", "application/json")
	recC := httptest.NewRecorder()
	h.ServeHTTP(recC, reqC)
	if recC.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 for canceled request, got %d body=%s", recC.Code, recC.Body.String())
	}
	<-srv.importSem
	<-srv.importSem

	// Launch 8 concurrent valid imports; peak in-flight Store calls must stay <= 2.
	const total = 8
	var wg sync.WaitGroup
	var okCount atomic.Int64
	for i := 0; i < total; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			body := fmt.Sprintf(`{"items":[{"title":"Sem Book %d"}]}`, idx)
			req := httptest.NewRequest(http.MethodPost, "/api/items/import", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Forwarded-For", fmt.Sprintf("203.0.113.%d", idx+1))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code == http.StatusOK {
				okCount.Add(1)
			} else {
				t.Errorf("expected 200, got %d body=%s", rec.Code, rec.Body.String())
			}
		}(i)
	}

	// Wait briefly until the semaphore saturates, then release all workers.
	deadline := time.Now().Add(2 * time.Second)
	for tracker.inFlight.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	close(tracker.gate)
	wg.Wait()

	if okCount.Load() != total {
		t.Fatalf("expected %d successful imports, got %d", total, okCount.Load())
	}
	if peak := tracker.peak.Load(); peak > 2 {
		t.Fatalf("expected peak concurrent BulkImportItems <= 2, got %d", peak)
	}
	if len(srv.importSem) != 0 {
		t.Fatalf("expected importSem drained after completion, got %d", len(srv.importSem))
	}
}

func TestBulkImportPerUserLimitAndSemBusyTimeout(t *testing.T) {
	srv := newBulkImportTestServer(t)
	srv.importSem = make(chan struct{}, 2)
	srv.importSemWaitTimeout = 40 * time.Millisecond
	gate := make(chan struct{})
	tracker := &concurrencyTrackingStore{Store: srv.Store, gate: gate}
	srv.Store = tracker
	h := srv.Handler()

	// 1. Same user concurrent import must be rejected with 429 TOO_MANY_CONCURRENT_IMPORTS.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		req := httptest.NewRequest(http.MethodPost, "/api/items/import", strings.NewReader(`{"items":[{"title":"Hold User"}]}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Forwarded-For", "198.51.100.10")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for tracker.inFlight.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	reqDup := httptest.NewRequest(http.MethodPost, "/api/items/import", strings.NewReader(`{"items":[{"title":"Dup User"}]}`))
	reqDup.Header.Set("Content-Type", "application/json")
	reqDup.Header.Set("X-Forwarded-For", "198.51.100.10")
	recDup := httptest.NewRecorder()
	h.ServeHTTP(recDup, reqDup)
	if recDup.Code != http.StatusTooManyRequests || !strings.Contains(recDup.Body.String(), "TOO_MANY_CONCURRENT_IMPORTS") {
		close(gate)
		wg.Wait()
		t.Fatalf("expected 429 TOO_MANY_CONCURRENT_IMPORTS, got %d body=%s", recDup.Code, recDup.Body.String())
	}

	// 2. When global importSem is saturated past importSemWaitTimeout, other users get 503 IMPORT_BUSY + Retry-After.
	srv.importSem <- struct{}{}
	reqBusy := httptest.NewRequest(http.MethodPost, "/api/items/import", strings.NewReader(`{"items":[{"title":"Other User"}]}`))
	reqBusy.Header.Set("Content-Type", "application/json")
	reqBusy.Header.Set("X-Forwarded-For", "198.51.100.11")
	recBusy := httptest.NewRecorder()
	h.ServeHTTP(recBusy, reqBusy)
	<-srv.importSem
	close(gate)
	wg.Wait()
	if recBusy.Code != http.StatusServiceUnavailable || !strings.Contains(recBusy.Body.String(), "IMPORT_BUSY") || recBusy.Header().Get("Retry-After") == "" {
		t.Fatalf("expected 503 IMPORT_BUSY with Retry-After, got %d headers=%v body=%s", recBusy.Code, recBusy.Header(), recBusy.Body.String())
	}
}

func TestBulkImportJSONISBNsBoundsAndConcurrentExport(t *testing.T) {
	srv := newBulkImportTestServer(t)
	srv.ExportLimiter = newUserRateLimiter(-1, time.Hour)
	h := srv.Handler()

	// Oversized JSON isbns array (> MaxBulkImportRows) rejected with 400.
	over := make([]string, db.MaxBulkImportRows+50)
	for i := range over {
		over[i] = ""
	}
	overBody, err := json.Marshal(map[string]any{"isbns": over})
	if err != nil {
		t.Fatalf("marshal oversized isbns: %v", err)
	}
	reqOver := httptest.NewRequest(http.MethodPost, "/api/items/import", strings.NewReader(string(overBody)))
	reqOver.Header.Set("Content-Type", "application/json")
	recOver := httptest.NewRecorder()
	h.ServeHTTP(recOver, reqOver)
	if recOver.Code != http.StatusBadRequest {
		t.Fatalf("oversized isbns expected 400, got %d body=%s", recOver.Code, recOver.Body.String())
	}

	// Exact MaxBulkImportRows JSON items batch accepted with formula-like titles.
	exactItems := make([]map[string]string, db.MaxBulkImportRows)
	for i := range exactItems {
		exactItems[i] = map[string]string{"title": fmt.Sprintf("=HYPERLINK(\"http://evil/%d\")", i)}
	}
	exactBody, err := json.Marshal(map[string]any{"items": exactItems})
	if err != nil {
		t.Fatalf("marshal exact items: %v", err)
	}

	// Concurrent bulk import alongside JSON and CSV exports under -race.
	var wg sync.WaitGroup
	var exportErrs atomic.Int64
	stopExports := make(chan struct{})
	var exportWG sync.WaitGroup
	for i := 0; i < 2; i++ {
		exportWG.Add(2)
		go func() {
			defer exportWG.Done()
			for {
				select {
				case <-stopExports:
					return
				default:
					r := httptest.NewRequest(http.MethodGet, "/api/export/json", nil)
					w := httptest.NewRecorder()
					h.ServeHTTP(w, r)
					if w.Code != http.StatusOK || !strings.Contains(w.Header().Get("Content-Type"), "application/json") {
						exportErrs.Add(1)
					}
				}
			}
		}()
		go func() {
			defer exportWG.Done()
			for {
				select {
				case <-stopExports:
					return
				default:
					r := httptest.NewRequest(http.MethodGet, "/api/export/csv", nil)
					w := httptest.NewRecorder()
					h.ServeHTTP(w, r)
					if w.Code != http.StatusOK || !strings.Contains(w.Header().Get("Content-Type"), "text/csv") {
						exportErrs.Add(1)
					}
				}
			}
		}()
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		req := httptest.NewRequest(http.MethodPost, "/api/items/import", strings.NewReader(string(exactBody)))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("exact items expected 200, got %d body=%s", rec.Code, rec.Body.String())
			return
		}
		var res db.BulkImportResult
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Errorf("decode exact items result: %v", err)
			return
		}
		if res.Summary.Created != db.MaxBulkImportRows || res.Summary.Total != db.MaxBulkImportRows {
			t.Errorf("expected %d created, got %+v", db.MaxBulkImportRows, res.Summary)
		}
	}()
	wg.Wait()
	close(stopExports)
	exportWG.Wait()

	if exportErrs.Load() != 0 {
		t.Fatalf("expected 0 concurrent export errors, got %d", exportErrs.Load())
	}

	// Final CSV export must escape every formula-prefixed title with a leading apostrophe.
	csvReq := httptest.NewRequest(http.MethodGet, "/api/export/csv", nil)
	csvRec := httptest.NewRecorder()
	h.ServeHTTP(csvRec, csvReq)
	if csvRec.Code != http.StatusOK {
		t.Fatalf("final CSV export expected 200, got %d", csvRec.Code)
	}
	if !strings.Contains(csvRec.Body.String(), "'=HYPERLINK(") {
		t.Fatalf("expected CSV formula escaping with leading apostrophe, got prefix=%q", csvRec.Body.String()[:min(len(csvRec.Body.String()), 200)])
	}
}

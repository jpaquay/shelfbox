package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/db"
)

func TestHandleListItemsFilterNormalizationAndPaginationOverflow(t *testing.T) {
	store := openTestAPIStore(t)
	ctx := context.Background()
	srv := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil, nil)

	lbl, err := store.CreateLabel(ctx, "Classics", "#112233")
	if err != nil {
		t.Fatalf("CreateLabel: %v", err)
	}
	it1, err := store.CreateItem(ctx, db.ItemInput{
		Title:         "Alpha",
		ItemType:      "comic",
		ReadingStatus: "read",
		LabelIDs:      []string{lbl.ID},
	})
	if err != nil {
		t.Fatalf("CreateItem 1: %v", err)
	}
	if _, err := store.LoanItem(ctx, it1.ID, "Bob", "2027-01-01"); err != nil {
		t.Fatalf("LoanItem: %v", err)
	}
	if err := store.SetItemCover(ctx, it1.ID, "alpha.jpg", ""); err != nil {
		t.Fatalf("SetItemCover: %v", err)
	}
	if _, err := store.CreateItem(ctx, db.ItemInput{
		Title:         "Beta",
		ItemType:      "book",
		ReadingStatus: "unread",
	}); err != nil {
		t.Fatalf("CreateItem 2: %v", err)
	}

	decodeList := func(target string) ([]db.Item, int) {
		t.Helper()
		rec := httptest.NewRecorder()
		srv.handleListItems(rec, httptest.NewRequest(http.MethodGet, target, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d body=%s", target, rec.Code, rec.Body.String())
		}
		var out struct {
			Items []db.Item `json:"items"`
			Total int       `json:"total"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode %s: %v", target, err)
		}
		return out.Items, out.Total
	}

	// Mixed-case & whitespace-padded filter values + sort + loaned flag.
	items, total := decodeList("/api/items?item_type=%20COMIC%20&reading_status=%20READ%20&cover_status=WITH_COVER&loaned=%20TRUE%20&label_id=%20" + lbl.ID + "%20&sort=%20TITLE_ASC%20&limit=%205000%20")
	if total != 1 || len(items) != 1 || items[0].ID != it1.ID {
		t.Fatalf("mixed-case filters got total=%d items=%+v, want [%s]", total, items, it1.ID)
	}

	// loaned=FALSE normalized cleanly.
	items, total = decodeList("/api/items?loaned=FALSE")
	if total != 1 || len(items) != 1 || items[0].Title != "Beta" {
		t.Fatalf("loaned=FALSE got total=%d items=%+v, want [Beta]", total, items)
	}

	// Overflowing offset MUST return empty page with true total (not wrap back to offset 0).
	items, total = decodeList("/api/items?offset=99999999999999999999999999")
	if total != 2 || len(items) != 0 || items == nil {
		t.Fatalf("offset overflow got total=%d len=%d nil=%v, want total=2 empty slice", total, len(items), items == nil)
	}

	// Overflowing limit clamps to MaxListItemsLimit and returns all matching rows.
	items, total = decodeList("/api/items?limit=99999999999999999999999999")
	if total != 2 || len(items) != 2 {
		t.Fatalf("limit overflow got total=%d len=%d, want 2/2", total, len(items))
	}

	// Concurrent requests under -race.
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	queries := []string{
		"/api/items?item_type=BOOK&sort=TITLE_ASC",
		"/api/items?item_type=COMIC&loaned=TRUE",
		"/api/items?offset=99999999999999999999999999",
		"/api/items?limit=99999999999999999999999999&offset=-3",
	}
	for g := 0; g < 8; g++ {
		wg.Add(1)
		q := queries[g%len(queries)]
		go func(target string) {
			defer wg.Done()
			rec := httptest.NewRecorder()
			srv.handleListItems(rec, httptest.NewRequest(http.MethodGet, target, nil))
			if rec.Code != http.StatusOK {
				errs <- fmt.Errorf("%s -> %d", target, rec.Code)
			}
		}(q)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestHandleConfirmBatchCrossFormatISBNDeduplication(t *testing.T) {
	store := openTestAPIStore(t)
	ctx := context.Background()
	srv := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil, nil)

	// Existing book 1 stored only with ISBN-13.
	if _, err := store.CreateItem(ctx, db.ItemInput{
		Title:  "Physics Vol A",
		ISBN13: "978-0-306-40615-7",
	}); err != nil {
		t.Fatalf("CreateItem 1: %v", err)
	}
	// Existing book 2 stored only with ISBN-10.
	if _, err := store.CreateItem(ctx, db.ItemInput{
		Title:  "Design Patterns",
		ISBN10: "0-201-63361-2",
	}); err != nil {
		t.Fatalf("CreateItem 2: %v", err)
	}

	sess, err := store.CreateScanSession(ctx, "scan.jpg", "image/jpeg", 100, 100, "", "test-model")
	if err != nil {
		t.Fatalf("CreateScanSession: %v", err)
	}
	if _, err := store.SaveScanResults(ctx, sess.ID, "reviewing", "", []db.ScanCandidateInput{
		// Candidate matches existing ISBN-13 using ISBN-10.
		{Title: "Physics Different Title", ISBN: "0-306-40615-2", Confidence: "high"},
		// Candidate matches existing ISBN-10 using ISBN-13.
		{Title: "GoF Alternate Title", ISBN: "978-0-201-63361-0", Confidence: "high"},
		// Truly new book.
		{Title: "Effective Java", ISBN: "978-0-13-468599-1", Confidence: "high"},
	}); err != nil {
		t.Fatalf("SaveScanResults: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/scans/"+sess.ID+"/confirm-batch", strings.NewReader(`{"min_confidence":"all","skip_duplicates":true}`))
	req.SetPathValue("id", sess.ID)
	rec := httptest.NewRecorder()
	srv.handleConfirmBatch(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("handleConfirmBatch = %d body=%s", rec.Code, rec.Body.String())
	}

	var out struct {
		ConfirmedCount    int       `json:"confirmed_count"`
		SkippedDuplicates int       `json:"skipped_duplicates"`
		Items             []db.Item `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out.SkippedDuplicates != 2 || out.ConfirmedCount != 1 || len(out.Items) != 1 || out.Items[0].Title != "Effective Java" {
		t.Fatalf("unexpected batch confirm result: %+v", out)
	}

	// Verify helper handles swapped and invalid-ISBN13-with-valid-ISBN10 signatures without double counting.
	keys := itemDuplicateMatchKeys("", "", "Book", "Author", "0-306-40615-2", "not-an-isbn")
	isbnKeyCount := 0
	for _, k := range keys {
		if strings.HasPrefix(k, "isbn:") {
			isbnKeyCount++
			if k != "isbn:9780306406157" {
				t.Fatalf("unexpected canonical isbn key %q", k)
			}
		}
	}
	if isbnKeyCount != 1 {
		t.Fatalf("expected 1 canonical isbn key, got %d (%v)", isbnKeyCount, keys)
	}
}

func TestHandleLabelBoundaryValidation(t *testing.T) {
	store := openTestAPIStore(t)
	srv := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil, nil)

	// Oversized label name or color rejected with 400.
	rec := httptest.NewRecorder()
	srv.handleCreateLabel(rec, httptest.NewRequest(http.MethodPost, "/api/labels",
		strings.NewReader(fmt.Sprintf(`{"name":"%s","color":"#112233"}`, strings.Repeat("x", maxResourceIDLen+1)))))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("oversized create label = %d, want 400", rec.Code)
	}

	rec = httptest.NewRecorder()
	srv.handleCreateLabel(rec, httptest.NewRequest(http.MethodPost, "/api/labels",
		strings.NewReader(fmt.Sprintf(`{"name":"Ok","color":"%s"}`, strings.Repeat("1", maxItemCodeLen+1)))))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("oversized create label color = %d, want 400", rec.Code)
	}

	// Invalid IDs on update/delete rejected with 400.
	uReq := httptest.NewRequest(http.MethodPut, "/api/labels/bad", strings.NewReader(`{"name":"Renamed","color":"#112233"}`))
	uReq.SetPathValue("id", "../escape")
	uRec := httptest.NewRecorder()
	srv.handleUpdateLabel(uRec, uReq)
	if uRec.Code != http.StatusBadRequest {
		t.Fatalf("invalid update label id = %d, want 400", uRec.Code)
	}

	dReq := httptest.NewRequest(http.MethodDelete, "/api/labels/bad", nil)
	dReq.SetPathValue("id", "../escape")
	dRec := httptest.NewRecorder()
	srv.handleDeleteLabel(dRec, dReq)
	if dRec.Code != http.StatusBadRequest {
		t.Fatalf("invalid delete label id = %d, want 400", dRec.Code)
	}
}

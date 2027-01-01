package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/db"
)

type barrierScanStoreR100 struct {
	db.Store
	itemCreates atomic.Int32
	hookSess    func()
	hookCand    func()
}

func (s *barrierScanStoreR100) GetScanSession(ctx context.Context, id string) (*db.ScanSession, error) {
	sess, err := s.Store.GetScanSession(ctx, id)
	if err == nil && s.hookSess != nil {
		s.hookSess()
	}
	return sess, err
}

func (s *barrierScanStoreR100) GetScanCandidate(ctx context.Context, sessionID, candidateID string) (*db.ScanCandidate, error) {
	cand, err := s.Store.GetScanCandidate(ctx, sessionID, candidateID)
	if err == nil && s.hookCand != nil {
		s.hookCand()
	}
	return cand, err
}

func (s *barrierScanStoreR100) CreateItem(ctx context.Context, in db.ItemInput) (*db.Item, error) {
	s.itemCreates.Add(1)
	return s.Store.CreateItem(ctx, in)
}

func seedScanSessionR100(t *testing.T, store db.Store, titles []string) *db.ScanSession {
	t.Helper()
	ctx := context.Background()
	sess, err := store.CreateScanSession(ctx, "scan-r100.jpg", "image/jpeg", 800, 600, "", "gemini-4-helium")
	if err != nil {
		t.Fatalf("CreateScanSession: %v", err)
	}
	cands := make([]db.ScanCandidateInput, 0, len(titles))
	for i, title := range titles {
		cands = append(cands, db.ScanCandidateInput{
			Position:   i + 1,
			Title:      title,
			Authors:    "Sample Author",
			Confidence: "high",
		})
	}
	updated, err := store.SaveScanResults(ctx, sess.ID, "reviewing", "", cands)
	if err != nil {
		t.Fatalf("SaveScanResults: %v", err)
	}
	return updated
}

func TestConcurrentConfirmCandidateNoOrphanDuplicateR100(t *testing.T) {
	base := openTestAPIStore(t)
	sess := seedScanSessionR100(t, base, []string{"Catalog Entry Alpha"})
	if len(sess.Candidates) != 1 {
		t.Fatalf("expected 1 candidate, got %d", len(sess.Candidates))
	}
	candID := sess.Candidates[0].ID

	var entered atomic.Int32
	store := &barrierScanStoreR100{
		Store: base,
		hookCand: func() {
			// Yield briefly on the first caller so concurrent callers overlap if unlocked.
			if entered.Add(1) == 1 {
				for i := 0; i < 1000; i++ {
					// busy wait kept minimal without sleeping
				}
			}
		},
	}
	srv := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil)

	const workers = 6
	var wg sync.WaitGroup
	statuses := make([]int, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			payload, _ := json.Marshal(map[string]any{
				"title":   "Catalog Entry Alpha",
				"authors": "Sample Author",
			})
			req := httptest.NewRequest(http.MethodPost, "/api/scans/"+sess.ID+"/candidates/"+candID+"/confirm", bytes.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			req.SetPathValue("id", sess.ID)
			req.SetPathValue("cid", candID)
			rec := httptest.NewRecorder()
			srv.handleConfirmCandidate(rec, req)
			statuses[idx] = rec.Code
		}(i)
	}
	wg.Wait()

	for i, code := range statuses {
		if code != http.StatusOK {
			t.Fatalf("worker %d status = %d, want 200", i, code)
		}
	}
	if got := store.itemCreates.Load(); got != 1 {
		t.Fatalf("CreateItem called %d times for one pending candidate, want 1 (orphan leak)", got)
	}
	items, total, err := base.ListItems(context.Background(), db.ItemFilter{})
	if err != nil {
		t.Fatalf("ListItems: %v", err)
	}
	if total != 1 || len(items) != 1 {
		t.Fatalf("expected exactly 1 item in store, got total=%d len=%d", total, len(items))
	}
}

func TestConcurrentConfirmBatchNoDuplicateItemsR100(t *testing.T) {
	base := openTestAPIStore(t)
	titles := []string{"Batch Volume One", "Batch Volume Two", "Batch Volume Three"}
	sess := seedScanSessionR100(t, base, titles)

	var entered atomic.Int32
	store := &barrierScanStoreR100{
		Store: base,
		hookSess: func() {
			if entered.Add(1) == 1 {
				for i := 0; i < 1000; i++ {
				}
			}
		},
	}
	srv := NewServer(config.Config{AuthMode: "none"}, store, nil, nil, nil)

	const workers = 6
	var wg sync.WaitGroup
	confirmedSum := atomic.Int32{}
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/api/scans/"+sess.ID+"/confirm-batch", bytes.NewReader([]byte(`{"min_confidence":"all","skip_duplicates":false}`)))
			req.Header.Set("Content-Type", "application/json")
			req.SetPathValue("id", sess.ID)
			rec := httptest.NewRecorder()
			srv.handleConfirmBatch(rec, req)
			if rec.Code != http.StatusOK {
				t.Errorf("worker %d status = %d, want 200 (body=%s)", idx, rec.Code, rec.Body.String())
				return
			}
			var out struct {
				ConfirmedCount int `json:"confirmed_count"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Errorf("worker %d decode error: %v", idx, err)
				return
			}
			confirmedSum.Add(int32(out.ConfirmedCount))
		}(i)
	}
	wg.Wait()

	if got := int(confirmedSum.Load()); got != len(titles) {
		t.Fatalf("total confirmed_count across concurrent batch confirms = %d, want %d", got, len(titles))
	}
	if got := int(store.itemCreates.Load()); got != len(titles) {
		t.Fatalf("CreateItem called %d times, want %d", got, len(titles))
	}
	_, total, err := base.ListItems(context.Background(), db.ItemFilter{})
	if err != nil {
		t.Fatalf("ListItems: %v", err)
	}
	if total != len(titles) {
		t.Fatalf("expected %d items in store, got %d", len(titles), total)
	}
}

func TestConcurrentConfirmSkipDeleteScanLinearizableR100(t *testing.T) {
	base := openTestAPIStore(t)
	sess := seedScanSessionR100(t, base, []string{"Race Volume One", "Race Volume Two"})
	srv := NewServer(config.Config{AuthMode: "none"}, base, nil, nil, nil)

	var wg sync.WaitGroup
	// Run confirm-batch, skip-batch, reopen, and confirm concurrently; verify no race and bounded status codes.
	wg.Add(4)
	go func() {
		defer wg.Done()
		req := httptest.NewRequest(http.MethodPost, "/api/scans/"+sess.ID+"/confirm-batch", bytes.NewReader([]byte(`{"min_confidence":"all","skip_duplicates":false}`)))
		req.SetPathValue("id", sess.ID)
		rec := httptest.NewRecorder()
		srv.handleConfirmBatch(rec, req)
		if rec.Code != http.StatusOK && rec.Code != http.StatusNotFound {
			t.Errorf("confirm-batch status = %d", rec.Code)
		}
	}()
	go func() {
		defer wg.Done()
		req := httptest.NewRequest(http.MethodPost, "/api/scans/"+sess.ID+"/skip-batch", bytes.NewReader([]byte(`{}`)))
		req.SetPathValue("id", sess.ID)
		rec := httptest.NewRecorder()
		srv.handleSkipBatch(rec, req)
		if rec.Code != http.StatusOK && rec.Code != http.StatusNotFound {
			t.Errorf("skip-batch status = %d", rec.Code)
		}
	}()
	go func() {
		defer wg.Done()
		cid := sess.Candidates[0].ID
		req := httptest.NewRequest(http.MethodPost, "/api/scans/"+sess.ID+"/candidates/"+cid+"/skip", nil)
		req.SetPathValue("id", sess.ID)
		req.SetPathValue("cid", cid)
		rec := httptest.NewRecorder()
		srv.handleSkipCandidate(rec, req)
		if rec.Code != http.StatusOK && rec.Code != http.StatusNotFound {
			t.Errorf("skip status = %d", rec.Code)
		}
	}()
	go func() {
		defer wg.Done()
		cid := sess.Candidates[1].ID
		req := httptest.NewRequest(http.MethodPost, "/api/scans/"+sess.ID+"/candidates/"+cid+"/reopen", nil)
		req.SetPathValue("id", sess.ID)
		req.SetPathValue("cid", cid)
		rec := httptest.NewRecorder()
		srv.handleReopenCandidate(rec, req)
		if rec.Code != http.StatusOK && rec.Code != http.StatusNotFound {
			t.Errorf("reopen status = %d", rec.Code)
		}
	}()
	wg.Wait()

	// Also verify concurrent delete vs confirm does not race or crash.
	sess2 := seedScanSessionR100(t, base, []string{"Delete Race Book"})
	cid2 := sess2.Candidates[0].ID
	var wg2 sync.WaitGroup
	wg2.Add(2)
	go func() {
		defer wg2.Done()
		req := httptest.NewRequest(http.MethodDelete, "/api/scans/"+sess2.ID, nil)
		req.SetPathValue("id", sess2.ID)
		rec := httptest.NewRecorder()
		srv.handleDeleteScan(rec, req)
		if rec.Code != http.StatusOK && rec.Code != http.StatusNotFound {
			t.Errorf("delete status = %d", rec.Code)
		}
	}()
	go func() {
		defer wg2.Done()
		req := httptest.NewRequest(http.MethodPost, "/api/scans/"+sess2.ID+"/candidates/"+cid2+"/confirm", bytes.NewReader([]byte(`{"title":"Delete Race Book"}`)))
		req.SetPathValue("id", sess2.ID)
		req.SetPathValue("cid", cid2)
		rec := httptest.NewRecorder()
		srv.handleConfirmCandidate(rec, req)
		if rec.Code != http.StatusOK && rec.Code != http.StatusNotFound {
			t.Errorf("confirm during delete status = %d", rec.Code)
		}
	}()
	wg2.Wait()
}

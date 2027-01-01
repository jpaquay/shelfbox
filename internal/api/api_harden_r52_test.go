package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jpaquay/shelfbox/internal/blob"
	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/db"
	"github.com/jpaquay/shelfbox/internal/enrich"
)

type r52BlobStore struct {
	mu      sync.Mutex
	files   map[string][]byte
	mimes   map[string]string
	delLog  []string
	delLive []bool
}

func newR52BlobStore() *r52BlobStore {
	return &r52BlobStore{
		files: make(map[string][]byte),
		mimes: make(map[string]string),
	}
}

func (b *r52BlobStore) key(kind, name string) string { return kind + ":" + name }

func (b *r52BlobStore) Put(_ context.Context, kind, name string, data []byte, mime string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	cp := make([]byte, len(data))
	copy(cp, data)
	b.files[b.key(kind, name)] = cp
	b.mimes[b.key(kind, name)] = mime
	return nil
}

func (b *r52BlobStore) Get(_ context.Context, kind, name string) ([]byte, string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	k := b.key(kind, name)
	data, ok := b.files[k]
	if !ok {
		return nil, "", errors.New("not found")
	}
	cp := make([]byte, len(data))
	copy(cp, data)
	return cp, b.mimes[k], nil
}

func (b *r52BlobStore) Exists(_ context.Context, kind, name string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, ok := b.files[b.key(kind, name)]
	return ok
}

func (b *r52BlobStore) Delete(ctx context.Context, kind, name string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	k := b.key(kind, name)
	delete(b.files, k)
	delete(b.mimes, k)
	b.delLog = append(b.delLog, k)
	b.delLive = append(b.delLive, ctx != nil && ctx.Err() == nil)
	return nil
}

func (b *r52BlobStore) Close() error { return nil }

func (b *r52BlobStore) deletedWithLiveCtx(kind, name string) (found, live bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	target := b.key(kind, name)
	for i, k := range b.delLog {
		if k == target {
			return true, b.delLive[i]
		}
	}
	return false, false
}

type r52FaultStore struct {
	db.Store
	cancelFn               func()
	failSetItemCover       error
	failClearItemCover     error
	failConfirmCandidate   error
	cancelOnDeleteItem     bool
	cancelOnClearItemCover bool
	cancelOnSetItemCover   bool
	cancelOnDeleteScan     bool
	cancelOnListLabels     bool
	cancelOnListItems      bool
	deleteItemCalls        atomic.Int32
	deleteItemCtxLive      atomic.Bool
	returnNilItems         bool
	listItemsLimitSeen     atomic.Int32
	enrichLimitSeen        atomic.Int32
	runawayTotal           int
	enrichIDs              []string
}

func (s *r52FaultStore) ListItems(ctx context.Context, f db.ItemFilter) ([]db.Item, int, error) {
	s.listItemsLimitSeen.Store(int32(f.Limit))
	if s.returnNilItems {
		return nil, 0, nil
	}
	if s.runawayTotal > 0 {
		page := make([]db.Item, 1000)
		for i := range page {
			page[i] = db.Item{ID: "item-" + strconv.Itoa(f.Offset+i), Title: "Title R52"}
		}
		return page, s.runawayTotal, nil
	}
	items, total, err := s.Store.ListItems(ctx, f)
	if s.cancelOnListItems && s.cancelFn != nil {
		s.cancelFn()
	}
	return items, total, err
}

func (s *r52FaultStore) ListLabels(ctx context.Context) ([]db.Label, error) {
	labels, err := s.Store.ListLabels(ctx)
	if s.cancelOnListLabels && s.cancelFn != nil {
		s.cancelFn()
	}
	return labels, err
}

func (s *r52FaultStore) SetItemCover(ctx context.Context, id, coverPath, sourceURL string) error {
	if s.failSetItemCover != nil {
		if s.cancelFn != nil {
			s.cancelFn()
		}
		return s.failSetItemCover
	}
	err := s.Store.SetItemCover(ctx, id, coverPath, sourceURL)
	if err == nil && s.cancelOnSetItemCover && s.cancelFn != nil {
		s.cancelFn()
	}
	return err
}

func (s *r52FaultStore) ClearItemCover(ctx context.Context, id string) error {
	if s.failClearItemCover != nil {
		return s.failClearItemCover
	}
	err := s.Store.ClearItemCover(ctx, id)
	if err == nil && s.cancelOnClearItemCover && s.cancelFn != nil {
		s.cancelFn()
	}
	return err
}

func (s *r52FaultStore) DeleteItem(ctx context.Context, id string) error {
	s.deleteItemCalls.Add(1)
	if ctx != nil && ctx.Err() == nil {
		s.deleteItemCtxLive.Store(true)
	}
	err := s.Store.DeleteItem(ctx, id)
	if err == nil && s.cancelOnDeleteItem && s.cancelFn != nil {
		s.cancelFn()
	}
	return err
}

func (s *r52FaultStore) DeleteScanSession(ctx context.Context, id string) (string, error) {
	imgPath, err := s.Store.DeleteScanSession(ctx, id)
	if err == nil && s.cancelOnDeleteScan && s.cancelFn != nil {
		s.cancelFn()
	}
	return imgPath, err
}

func (s *r52FaultStore) ConfirmScanCandidate(ctx context.Context, sessionID, candidateID, itemID string, edited db.ItemInput) error {
	if s.failConfirmCandidate != nil {
		if s.cancelFn != nil {
			s.cancelFn()
		}
		return s.failConfirmCandidate
	}
	return s.Store.ConfirmScanCandidate(ctx, sessionID, candidateID, itemID, edited)
}

func (s *r52FaultStore) ListItemsNeedingEnrichment(_ context.Context, limit int) ([]string, error) {
	s.enrichLimitSeen.Store(int32(limit))
	return s.enrichIDs, nil
}

func TestUploadItemCoverPreservesOldBlobOnSetFailureAndCleansUpOnCancelR52(t *testing.T) {
	pngBytes := makeTinyPNG(t)

	t.Run("set_cover_failure_preserves_old_blob_and_deletes_new_orphan", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		base := openTestAPIStore(t)
		blobs := newR52BlobStore()
		item, err := base.CreateItem(context.Background(), db.ItemInput{Title: "Book R52"})
		if err != nil {
			t.Fatalf("CreateItem: %v", err)
		}
		oldName := item.ID + ".jpg"
		_ = blobs.Put(context.Background(), blob.KindCovers, oldName, []byte("old-jpg"), "image/jpeg")
		if err := base.SetItemCover(context.Background(), item.ID, oldName, ""); err != nil {
			t.Fatalf("SetItemCover: %v", err)
		}

		st := &r52FaultStore{Store: base, cancelFn: cancel, failSetItemCover: errors.New("set cover failed")}
		srv := NewServer(config.Config{AuthMode: "none", MaxUploadMB: 5}, st, nil, nil, nil, blobs)
		req := newCoverUploadRequest(t, item.ID, "cover", "new.png", pngBytes).WithContext(ctx)
		rec := httptest.NewRecorder()
		srv.handleUploadItemCover(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500 body=%s", rec.Code, rec.Body.String())
		}
		if !blobs.Exists(context.Background(), blob.KindCovers, oldName) {
			t.Fatalf("expected old cover %s to be preserved when SetItemCover fails", oldName)
		}
		newName := item.ID + ".png"
		if blobs.Exists(context.Background(), blob.KindCovers, newName) {
			t.Fatalf("expected orphaned new cover %s to be deleted when SetItemCover fails", newName)
		}
		if found, live := blobs.deletedWithLiveCtx(blob.KindCovers, newName); !found || !live {
			t.Fatalf("expected orphan delete with live ctx (found=%v live=%v)", found, live)
		}
	})

	t.Run("same_filename_failure_does_not_delete_live_reference", func(t *testing.T) {
		base := openTestAPIStore(t)
		blobs := newR52BlobStore()
		item, err := base.CreateItem(context.Background(), db.ItemInput{Title: "Book Same Ext"})
		if err != nil {
			t.Fatalf("CreateItem: %v", err)
		}
		name := item.ID + ".png"
		_ = blobs.Put(context.Background(), blob.KindCovers, name, pngBytes, "image/png")
		if err := base.SetItemCover(context.Background(), item.ID, name, ""); err != nil {
			t.Fatalf("SetItemCover: %v", err)
		}

		st := &r52FaultStore{Store: base, failSetItemCover: errors.New("set cover failed")}
		srv := NewServer(config.Config{AuthMode: "none", MaxUploadMB: 5}, st, nil, nil, nil, blobs)
		rec := httptest.NewRecorder()
		srv.handleUploadItemCover(rec, newCoverUploadRequest(t, item.ID, "cover", "new.png", pngBytes))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}
		if !blobs.Exists(context.Background(), blob.KindCovers, name) {
			t.Fatalf("expected same-name cover %s not to be deleted on SetItemCover failure", name)
		}
	})

	t.Run("set_cover_success_then_cancel_deletes_old_blob_with_live_ctx", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		base := openTestAPIStore(t)
		blobs := newR52BlobStore()
		item, err := base.CreateItem(context.Background(), db.ItemInput{Title: "Book Replace"})
		if err != nil {
			t.Fatalf("CreateItem: %v", err)
		}
		oldName := item.ID + ".jpg"
		_ = blobs.Put(context.Background(), blob.KindCovers, oldName, []byte("old-jpg"), "image/jpeg")
		if err := base.SetItemCover(context.Background(), item.ID, oldName, ""); err != nil {
			t.Fatalf("SetItemCover: %v", err)
		}

		st := &r52FaultStore{Store: base, cancelFn: cancel, cancelOnSetItemCover: true}
		srv := NewServer(config.Config{AuthMode: "none", MaxUploadMB: 5}, st, nil, nil, nil, blobs)
		req := newCoverUploadRequest(t, item.ID, "cover", "new.png", pngBytes).WithContext(ctx)
		rec := httptest.NewRecorder()
		srv.handleUploadItemCover(rec, req)

		if found, live := blobs.deletedWithLiveCtx(blob.KindCovers, oldName); !found || !live {
			t.Fatalf("expected old cover %s deleted with live ctx after commit (found=%v live=%v)", oldName, found, live)
		}
	})
}

func TestDeleteItemAndCoverAndScanBlobCleanupOnCancelR52(t *testing.T) {
	t.Run("delete_item_cleans_cover_with_live_ctx", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		base := openTestAPIStore(t)
		blobs := newR52BlobStore()
		item, err := base.CreateItem(context.Background(), db.ItemInput{Title: "Del Item R52"})
		if err != nil {
			t.Fatalf("CreateItem: %v", err)
		}
		name := item.ID + ".png"
		_ = blobs.Put(context.Background(), blob.KindCovers, name, makeTinyPNG(t), "image/png")
		_ = base.SetItemCover(context.Background(), item.ID, name, "")

		st := &r52FaultStore{Store: base, cancelFn: cancel, cancelOnDeleteItem: true}
		srv := NewServer(config.Config{AuthMode: "none"}, st, nil, nil, nil, blobs)
		req := httptest.NewRequest(http.MethodDelete, "/api/items/"+item.ID, nil).WithContext(ctx)
		req.SetPathValue("id", item.ID)
		rec := httptest.NewRecorder()
		srv.handleDeleteItem(rec, req)

		if found, live := blobs.deletedWithLiveCtx(blob.KindCovers, name); !found || !live {
			t.Fatalf("expected cover %s deleted with live ctx (found=%v live=%v)", name, found, live)
		}
	})

	t.Run("delete_item_cover_preserves_blob_on_store_failure_and_cleans_on_cancel", func(t *testing.T) {
		base := openTestAPIStore(t)
		blobs := newR52BlobStore()
		item, err := base.CreateItem(context.Background(), db.ItemInput{Title: "Del Cover R52"})
		if err != nil {
			t.Fatalf("CreateItem: %v", err)
		}
		name := item.ID + ".png"
		_ = blobs.Put(context.Background(), blob.KindCovers, name, makeTinyPNG(t), "image/png")
		_ = base.SetItemCover(context.Background(), item.ID, name, "")

		stFail := &r52FaultStore{Store: base, failClearItemCover: errors.New("clear failed")}
		srvFail := NewServer(config.Config{AuthMode: "none"}, stFail, nil, nil, nil, blobs)
		req1 := httptest.NewRequest(http.MethodDelete, "/api/items/"+item.ID+"/cover", nil)
		req1.SetPathValue("id", item.ID)
		rec1 := httptest.NewRecorder()
		srvFail.handleDeleteItemCover(rec1, req1)
		if rec1.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec1.Code)
		}
		if !blobs.Exists(context.Background(), blob.KindCovers, name) {
			t.Fatalf("expected cover %s to remain intact when ClearItemCover fails", name)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		stCancel := &r52FaultStore{Store: base, cancelFn: cancel, cancelOnClearItemCover: true}
		srvCancel := NewServer(config.Config{AuthMode: "none"}, stCancel, nil, nil, nil, blobs)
		req2 := httptest.NewRequest(http.MethodDelete, "/api/items/"+item.ID+"/cover", nil).WithContext(ctx)
		req2.SetPathValue("id", item.ID)
		rec2 := httptest.NewRecorder()
		srvCancel.handleDeleteItemCover(rec2, req2)
		if found, live := blobs.deletedWithLiveCtx(blob.KindCovers, name); !found || !live {
			t.Fatalf("expected cover %s deleted with live ctx after ClearItemCover (found=%v live=%v)", name, found, live)
		}
	})

	t.Run("delete_scan_cleans_blob_with_live_ctx", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		base := openTestAPIStore(t)
		blobs := newR52BlobStore()
		sess, err := base.CreateScanSession(context.Background(), "scan.png", "image/png", 10, 10, "", "model-r52")
		if err != nil {
			t.Fatalf("CreateScanSession: %v", err)
		}
		_ = blobs.Put(context.Background(), blob.KindScans, "scan.png", makeTinyPNG(t), "image/png")

		st := &r52FaultStore{Store: base, cancelFn: cancel, cancelOnDeleteScan: true}
		srv := NewServer(config.Config{AuthMode: "none"}, st, nil, nil, nil, blobs)
		req := httptest.NewRequest(http.MethodDelete, "/api/scans/"+sess.ID, nil).WithContext(ctx)
		req.SetPathValue("id", sess.ID)
		rec := httptest.NewRecorder()
		srv.handleDeleteScan(rec, req)

		if found, live := blobs.deletedWithLiveCtx(blob.KindScans, "scan.png"); !found || !live {
			t.Fatalf("expected scan blob deleted with live ctx (found=%v live=%v)", found, live)
		}
	})
}

func TestHandleConfirmCandidateRollbackOnCancelR52(t *testing.T) {
	t.Run("new_item_rolled_back_on_confirm_failure", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		base := openTestAPIStore(t)
		sess, err := base.CreateScanSession(context.Background(), "s.png", "image/png", 10, 10, "", "model-r52")
		if err != nil {
			t.Fatalf("CreateScanSession: %v", err)
		}
		sess, err = base.SaveScanResults(context.Background(), sess.ID, "reviewing", "", []db.ScanCandidateInput{
			{Position: 1, Title: "Candidate R52", Confidence: "high"},
		})
		if err != nil {
			t.Fatalf("SaveScanResults: %v", err)
		}
		cid := sess.Candidates[0].ID

		st := &r52FaultStore{Store: base, cancelFn: cancel, failConfirmCandidate: context.Canceled}
		srv := NewServer(config.Config{AuthMode: "none"}, st, nil, nil, nil)
		req := httptest.NewRequest(http.MethodPost, "/api/scans/"+sess.ID+"/candidates/"+cid+"/confirm",
			strings.NewReader(`{"title":"Candidate R52"}`)).WithContext(ctx)
		req.SetPathValue("id", sess.ID)
		req.SetPathValue("cid", cid)
		rec := httptest.NewRecorder()
		srv.handleConfirmCandidate(rec, req)

		if st.deleteItemCalls.Load() != 1 || !st.deleteItemCtxLive.Load() {
			t.Fatalf("expected rollback DeleteItem with live ctx (calls=%d live=%v)",
				st.deleteItemCalls.Load(), st.deleteItemCtxLive.Load())
		}
		items, total, err := base.ListItems(context.Background(), db.ItemFilter{Limit: 10})
		if err != nil || total != 0 || len(items) != 0 {
			t.Fatalf("expected 0 orphaned items, got total=%d err=%v", total, err)
		}
	})

	t.Run("existing_confirmed_item_not_deleted_on_confirm_failure", func(t *testing.T) {
		base := openTestAPIStore(t)
		existing, err := base.CreateItem(context.Background(), db.ItemInput{Title: "Existing Item R52"})
		if err != nil {
			t.Fatalf("CreateItem: %v", err)
		}
		sess, err := base.CreateScanSession(context.Background(), "s2.png", "image/png", 10, 10, "", "model-r52")
		if err != nil {
			t.Fatalf("CreateScanSession: %v", err)
		}
		sess, err = base.SaveScanResults(context.Background(), sess.ID, "reviewing", "", []db.ScanCandidateInput{
			{Position: 1, Title: "Existing Item R52", Confidence: "high"},
		})
		if err != nil {
			t.Fatalf("SaveScanResults: %v", err)
		}
		cid := sess.Candidates[0].ID
		if err := base.ConfirmScanCandidate(context.Background(), sess.ID, cid, existing.ID, db.ItemInput{Title: existing.Title}); err != nil {
			t.Fatalf("ConfirmScanCandidate seed: %v", err)
		}

		st := &r52FaultStore{Store: base, failConfirmCandidate: errors.New("confirm update failed")}
		srv := NewServer(config.Config{AuthMode: "none"}, st, nil, nil, nil)
		req := httptest.NewRequest(http.MethodPost, "/api/scans/"+sess.ID+"/candidates/"+cid+"/confirm",
			strings.NewReader(`{"title":"Updated Title R52"}`))
		req.SetPathValue("id", sess.ID)
		req.SetPathValue("cid", cid)
		rec := httptest.NewRecorder()
		srv.handleConfirmCandidate(rec, req)

		if st.deleteItemCalls.Load() != 0 {
			t.Fatalf("expected existing item not to be deleted, calls=%d", st.deleteItemCalls.Load())
		}
		got, err := base.GetItem(context.Background(), existing.ID)
		if err != nil || got == nil {
			t.Fatalf("expected existing item to remain, err=%v", err)
		}
	})
}

func TestItemLocationLabelSeriesBoundsAndNULGuardsR52(t *testing.T) {
	base := openTestAPIStore(t)
	srv := NewServer(config.Config{AuthMode: "none"}, base, nil, nil, nil)

	negYear := -1
	bigYear := 10000
	negPages := -5
	bigPages := 100001
	for _, tc := range []struct {
		name string
		in   db.ItemInput
	}{
		{"negative year", db.ItemInput{Title: "OK", PublishedYear: &negYear}},
		{"oversized year", db.ItemInput{Title: "OK", PublishedYear: &bigYear}},
		{"negative pages", db.ItemInput{Title: "OK", PageCount: &negPages}},
		{"oversized pages", db.ItemInput{Title: "OK", PageCount: &bigPages}},
		{"negative rating", db.ItemInput{Title: "OK", Rating: -1}},
		{"oversized rating", db.ItemInput{Title: "OK", Rating: 6}},
		{"NUL in title", db.ItemInput{Title: "Bad\x00Title"}},
		{"invalid UTF-8 in notes", db.ItemInput{Title: "OK", Notes: string([]byte{0xff, 0xfe})}},
		{"NUL in loaned_to", db.ItemInput{Title: "OK", LoanedTo: "User\x00X"}},
		{"NUL in enrich_status", db.ItemInput{Title: "OK", EnrichStatus: "ok\x00"}},
		{"NUL in loan_due_at", db.ItemInput{Title: "OK", LoanDueAt: "2027\x00"}},
		{"NUL in scan_candidate_id", db.ItemInput{Title: "OK", ScanCandidateID: "c\x001"}},
		{"NUL in label_id", db.ItemInput{Title: "OK", LabelIDs: []string{"l\x001"}}},
		{"NUL in cover_source_url", db.ItemInput{Title: "OK", CoverSourceURL: "https://example.com/\x00.png"}},
	} {
		if err := validateItemInputBounds(&tc.in); err == nil {
			t.Errorf("validateItemInputBounds(%s) succeeded, want error", tc.name)
		}
	}

	item, err := base.CreateItem(context.Background(), db.ItemInput{Title: "Valid R52", SeriesName: "Series R52"})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}

	checks := []struct {
		name string
		call func() *httptest.ResponseRecorder
	}{
		{"create item bad rating", func() *httptest.ResponseRecorder {
			rec := httptest.NewRecorder()
			srv.handleCreateItem(rec, httptest.NewRequest(http.MethodPost, "/api/items", strings.NewReader(`{"title":"Book","rating":9}`)))
			return rec
		}},
		{"update item NUL", func() *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodPut, "/api/items/"+item.ID, strings.NewReader(`{"title":"Book\u0000X"}`))
			req.SetPathValue("id", item.ID)
			rec := httptest.NewRecorder()
			srv.handleUpdateItem(rec, req)
			return rec
		}},
		{"loan item NUL", func() *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodPost, "/api/items/"+item.ID+"/loan", strings.NewReader(`{"loaned_to":"User\u00001"}`))
			req.SetPathValue("id", item.ID)
			rec := httptest.NewRecorder()
			srv.handleLoanItem(rec, req)
			return rec
		}},
		{"update series NUL", func() *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodPut, "/api/series/"+item.SeriesID, strings.NewReader(`{"notes":"bad\u0000note"}`))
			req.SetPathValue("id", item.SeriesID)
			rec := httptest.NewRecorder()
			srv.handleUpdateSeries(rec, req)
			return rec
		}},
		{"wishlist missing NUL", func() *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodPost, "/api/series/"+item.SeriesID+"/wishlist-missing", strings.NewReader(`{"volume":2,"title":"Vol\u00002"}`))
			req.SetPathValue("id", item.SeriesID)
			rec := httptest.NewRecorder()
			srv.handleWishlistMissing(rec, req)
			return rec
		}},
		{"create location NUL", func() *httptest.ResponseRecorder {
			rec := httptest.NewRecorder()
			srv.handleCreateLocation(rec, httptest.NewRequest(http.MethodPost, "/api/locations", strings.NewReader(`{"name":"Shelf\u0000A"}`)))
			return rec
		}},
		{"update location NUL", func() *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodPut, "/api/locations/loc1", strings.NewReader(`{"name":"Shelf","description":"d\u0000"}`))
			req.SetPathValue("id", "loc1")
			rec := httptest.NewRecorder()
			srv.handleUpdateLocation(rec, req)
			return rec
		}},
		{"create label NUL", func() *httptest.ResponseRecorder {
			rec := httptest.NewRecorder()
			srv.handleCreateLabel(rec, httptest.NewRequest(http.MethodPost, "/api/labels", strings.NewReader(`{"name":"Tag\u00001"}`)))
			return rec
		}},
		{"update label NUL", func() *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodPut, "/api/labels/lbl1", strings.NewReader(`{"name":"Tag","color":"#00\u0000"}`))
			req.SetPathValue("id", "lbl1")
			rec := httptest.NewRecorder()
			srv.handleUpdateLabel(rec, req)
			return rec
		}},
	}
	for _, tc := range checks {
		if rec := tc.call(); rec.Code != http.StatusBadRequest {
			t.Errorf("%s status = %d, want 400 (body=%s)", tc.name, rec.Code, rec.Body.String())
		}
	}

	// handleListItems normalizes nil slice from store to empty JSON array [].
	nilListSrv := NewServer(config.Config{AuthMode: "none"}, &r52FaultStore{Store: base, returnNilItems: true}, nil, nil, nil)
	rec := httptest.NewRecorder()
	nilListSrv.handleListItems(rec, httptest.NewRequest(http.MethodGet, "/api/items", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("handleListItems status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"items":[]`) {
		t.Fatalf("expected non-nil empty items array, got %s", rec.Body.String())
	}
}

func TestEnrichMissingClampAndExportBoundsCancelRaceR52(t *testing.T) {
	base := openTestAPIStore(t)

	// EnrichMissingBatchLimit > db.MaxListItemsLimit must be clamped so capped stays accurate.
	ids := make([]string, db.MaxListItemsLimit)
	for i := range ids {
		ids[i] = "item-" + strconv.Itoa(i)
	}
	enrichSt := &r52FaultStore{Store: base, enrichIDs: ids}
	enrichSrv := NewServer(config.Config{
		AuthMode:                "none",
		EnrichMissingBatchLimit: db.MaxListItemsLimit + 1500,
		ServerDailyEnrichCap:    -1,
	}, enrichSt, nil, &enrich.Service{}, nil)
	eRec := httptest.NewRecorder()
	enrichSrv.handleEnrichMissing(eRec, httptest.NewRequest(http.MethodPost, "/api/enrich/missing", nil))
	if eRec.Code != http.StatusAccepted {
		t.Fatalf("handleEnrichMissing status = %d body=%s", eRec.Code, eRec.Body.String())
	}
	if got := int(enrichSt.enrichLimitSeen.Load()); got != db.MaxListItemsLimit {
		t.Fatalf("ListItemsNeedingEnrichment limit = %d, want %d", got, db.MaxListItemsLimit)
	}
	var eOut struct {
		Queued int  `json:"queued"`
		Capped bool `json:"capped"`
	}
	if err := json.Unmarshal(eRec.Body.Bytes(), &eOut); err != nil {
		t.Fatalf("decode enrich response: %v", err)
	}
	if eOut.Queued != db.MaxListItemsLimit || !eOut.Capped {
		t.Fatalf("expected queued=%d capped=true, got %+v", db.MaxListItemsLimit, eOut)
	}

	// Runaway export pagination aborts cleanly with ErrInvalid instead of OOM.
	runawaySrv := NewServer(config.Config{AuthMode: "none"}, &r52FaultStore{Store: base, runawayTotal: maxExportItems + 5000}, nil, nil, nil)
	if _, err := runawaySrv.listAllItemsForExport(context.Background()); !errors.Is(err, db.ErrInvalid) {
		t.Fatalf("expected db.ErrInvalid for runaway export, got %v", err)
	}

	// Export JSON canceled right after final store read returns 503 REQUEST_CANCELED.
	ctxJ, cancelJ := context.WithCancel(context.Background())
	defer cancelJ()
	jSrv := NewServer(config.Config{AuthMode: "none"}, &r52FaultStore{Store: base, cancelFn: cancelJ, cancelOnListLabels: true}, nil, nil, nil)
	jRec := httptest.NewRecorder()
	jSrv.handleExportJSON(jRec, httptest.NewRequest(http.MethodGet, "/api/export/json", nil).WithContext(ctxJ))
	if jRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("canceled handleExportJSON status = %d, want 503 body=%s", jRec.Code, jRec.Body.String())
	}

	// Export CSV canceled right after ListItems returns 503 REQUEST_CANCELED.
	ctxC, cancelC := context.WithCancel(context.Background())
	defer cancelC()
	cSrv := NewServer(config.Config{AuthMode: "none"}, &r52FaultStore{Store: base, cancelFn: cancelC, cancelOnListItems: true}, nil, nil, nil)
	cRec := httptest.NewRecorder()
	cSrv.handleExportCSV(cRec, httptest.NewRequest(http.MethodGet, "/api/export/csv", nil).WithContext(ctxC))
	if cRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("canceled handleExportCSV status = %d, want 503 body=%s", cRec.Code, cRec.Body.String())
	}

	// Concurrent reads/exports/imports under -race.
	if _, err := base.CreateItem(context.Background(), db.ItemInput{Title: "Race Book R52"}); err != nil {
		t.Fatalf("CreateItem: %v", err)
	}
	raceSrv := NewServer(config.Config{AuthMode: "none"}, base, nil, nil, nil)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				rec := httptest.NewRecorder()
				switch (idx + j) % 3 {
				case 0:
					raceSrv.handleListItems(rec, httptest.NewRequest(http.MethodGet, "/api/items?limit=10", nil))
				case 1:
					raceSrv.handleExportJSON(rec, httptest.NewRequest(http.MethodGet, "/api/export/json", nil))
				case 2:
					raceSrv.handleExportCSV(rec, httptest.NewRequest(http.MethodGet, "/api/export/csv", nil))
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestBulkImportWideCSVRowCapAndCorruptISBNR52(t *testing.T) {
	// Header + (MaxBulkImportRows + 40) wide rows (> maxCSVColumns) must stop at MaxBulkImportRows+1.
	var sb strings.Builder
	sb.WriteString("title,authors\n")
	wideRow := strings.Repeat("a,", maxCSVColumns+1) + "end\n"
	for i := 0; i < db.MaxBulkImportRows+40; i++ {
		sb.WriteString(wideRow)
	}
	batch := parseImportCSV(sb.String(), bulkImportDefaults{})
	if batch.totalCount != db.MaxBulkImportRows+1 {
		t.Fatalf("batch.totalCount = %d, want %d", batch.totalCount, db.MaxBulkImportRows+1)
	}
	if len(batch.invalid) != db.MaxBulkImportRows {
		t.Fatalf("len(batch.invalid) = %d, want %d", len(batch.invalid), db.MaxBulkImportRows)
	}

	base := openTestAPIStore(t)
	srv := NewServer(config.Config{AuthMode: "none"}, base, nil, nil, nil)
	req := httptest.NewRequest(http.MethodPost, "/api/items/import", bytes.NewBufferString(sb.String()))
	req.Header.Set("Content-Type", "text/csv")
	rec := httptest.NewRecorder()
	srv.handleBulkImportItems(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("wide CSV flood status = %d, want 400 body=%s", rec.Code, rec.Body.String())
	}

	// Corrupt ISBN field must be rejected even when isbn10 and isbn13 are both populated.
	entries := []bulkImportEntry{{
		Title:  "Dual ISBN Book",
		ISBN10: "0306406152",
		ISBN13: "9780306406157",
		ISBN:   "978\x00bad",
	}}
	p := parseImportEntries(entries, bulkImportDefaults{})
	if len(p.rows) != 0 || len(p.invalid) != 1 {
		t.Fatalf("expected corrupt ISBN entry rejected, got rows=%d invalid=%d", len(p.rows), len(p.invalid))
	}
}

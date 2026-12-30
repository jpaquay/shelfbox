package db

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSQLiteBulkImportConcurrentCrossFormatAndReads(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "race.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// 4 distinct valid books sent in both ISBN-10 and ISBN-13 formats concurrently.
	batches := [][]ImportItemRow{
		{
			{Line: 1, Input: ItemInput{Title: "Book A10", ISBN10: "0-306-40615-2"}},
			{Line: 2, Input: ItemInput{Title: "Book B13", ISBN13: "978-0-201-63361-0"}},
			{Line: 3, Input: ItemInput{Title: "Book C10", ISBN10: "0-8044-2957-x"}},
		},
		{
			{Line: 1, Input: ItemInput{Title: "Book A13", ISBN13: "978 0\u2013306\u201440615 7"}},
			{Line: 2, Input: ItemInput{Title: "Book B10", ISBN10: "0-201-63361-2"}},
			{Line: 3, Input: ItemInput{Title: "Book D13", ISBN13: "978-0-13-468599-1"}},
		},
		{
			{Line: 1, Input: ItemInput{Title: "Book C13", ISBN13: "978-0-8044-2957-3"}},
			{Line: 2, Input: ItemInput{Title: "Book D10", ISBN10: "0-13-468599-7"}},
			{Line: 3, Input: ItemInput{Title: "Invalid", ISBN13: "978-0-306-40615-9"}},
		},
	}

	stopReads := make(chan struct{})
	var readWG sync.WaitGroup
	var readErrs atomic.Int64
	for r := 0; r < 4; r++ {
		readWG.Add(1)
		go func() {
			defer readWG.Done()
			for {
				select {
				case <-stopReads:
					return
				default:
					if _, _, err := st.ListItems(ctx, ItemFilter{Limit: 50}); err != nil {
						readErrs.Add(1)
					}
				}
			}
		}()
	}

	var wg sync.WaitGroup
	var created, skipped, invalid atomic.Int64
	for round := 0; round < 3; round++ {
		for _, batch := range batches {
			wg.Add(1)
			go func(rows []ImportItemRow) {
				defer wg.Done()
				res, err := st.BulkImportItems(ctx, rows)
				if err != nil {
					t.Errorf("concurrent BulkImportItems err: %v", err)
					return
				}
				created.Add(int64(res.Summary.Created))
				skipped.Add(int64(res.Summary.DuplicateSkipped))
				invalid.Add(int64(res.Summary.Invalid))
			}(batch)
		}
	}
	wg.Wait()
	close(stopReads)
	readWG.Wait()

	if readErrs.Load() != 0 {
		t.Fatalf("expected 0 concurrent read errors, got %d", readErrs.Load())
	}
	if created.Load() != 4 || skipped.Load() != 20 || invalid.Load() != 3 {
		t.Fatalf("unexpected totals: created=%d skipped=%d invalid=%d (want 4/20/3)",
			created.Load(), skipped.Load(), invalid.Load())
	}

	// Verify unknown location_id/label_id rows are marked invalid instead of aborting the batch.
	fkRes, err := st.BulkImportItems(ctx, []ImportItemRow{
		{Line: 1, Input: ItemInput{Title: "Valid With ISBN", ISBN13: "978-2-87764-246-0"}},
		{Line: 2, Input: ItemInput{Title: "Bad Loc FK", LocationID: "nonexistent-loc-id"}},
		{Line: 3, Input: ItemInput{Title: "Bad Label FK", LabelIDs: []string{"nonexistent-lbl-id"}}},
		{Line: 4, Input: ItemInput{Title: "Bad Cover URL", CoverSourceURL: "javascript:alert(1)"}},
	})
	if err != nil {
		t.Fatalf("expected per-row invalid classification rather than batch abort, got %v", err)
	}
	if fkRes.Summary.Created != 1 || fkRes.Summary.Invalid != 3 {
		t.Fatalf("expected 1 created / 3 invalid, got %+v", fkRes)
	}
	items, _, err := st.ListItems(ctx, ItemFilter{Limit: 50})
	if err != nil {
		t.Fatalf("ListItems after FK validation batch: %v", err)
	}
	if len(items) != 5 {
		t.Fatalf("expected 5 items after creating valid row, got %d", len(items))
	}

	// Pre-canceled context fails cleanly without mutating DB.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := st.BulkImportItems(canceledCtx, []ImportItemRow{{Line: 1, Input: ItemInput{Title: "Canceled"}}}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestFirestoreBulkImportPartialFailureInvalidatesCache(t *testing.T) {
	var mu sync.Mutex
	docs := make(map[string]fsItemDoc)
	writeCount := 0
	injectedErr := errors.New("rpc deadline exceeded")

	fsStore := &FirestoreStore{
		cache: make(map[string]*fsUserSnapshot),
		snapshotLoader: func(_ context.Context, _ string) (*fsUserSnapshot, error) {
			mu.Lock()
			defer mu.Unlock()
			items := make([]fsItemDoc, 0, len(docs))
			for _, d := range docs {
				items = append(items, d)
			}
			return &fsUserSnapshot{items: items, fetchedAt: time.Now()}, nil
		},
		bulkImportWriter: func(_ context.Context, _ string, doc fsItemDoc) error {
			mu.Lock()
			defer mu.Unlock()
			writeCount++
			if writeCount == 2 {
				return injectedErr
			}
			docs[doc.ID] = doc
			return nil
		},
	}

	ctx := WithUserID(context.Background(), "user-partial")
	// Warm the cache before the partial-failure import.
	if _, err := fsStore.getUserSnapshot(ctx); err != nil {
		t.Fatalf("warm cache: %v", err)
	}
	fsStore.cacheMu.RLock()
	_, hadCached := fsStore.cache["user-partial"]
	genBefore := fsStore.cacheGen["user-partial"]
	fsStore.cacheMu.RUnlock()
	if !hadCached {
		t.Fatal("expected user-partial snapshot to be cached")
	}

	// Row 1 persists (createdAny = true), row 2 fails with transient RPC error.
	_, err := fsStore.BulkImportItems(ctx, []ImportItemRow{
		{Line: 1, Input: ItemInput{Title: "First Item", ISBN13: "978-0-306-40615-7"}},
		{Line: 2, Input: ItemInput{Title: "Second Item", ISBN13: "978-0-201-63361-0"}},
	})
	if !errors.Is(err, injectedErr) {
		t.Fatalf("expected injected error, got %v", err)
	}

	// Cache must be invalidated despite the error because row 1 was persisted.
	fsStore.cacheMu.RLock()
	_, stillCached := fsStore.cache["user-partial"]
	genAfter := fsStore.cacheGen["user-partial"]
	fsStore.cacheMu.RUnlock()
	if stillCached {
		t.Fatal("expected stale snapshot to be evicted after partial failure")
	}
	if genAfter <= genBefore {
		t.Fatalf("expected cacheGen to increment on partial failure, got before=%d after=%d", genBefore, genAfter)
	}

	// Next read must reflect row 1.
	snap, err := fsStore.getUserSnapshot(ctx)
	if err != nil {
		t.Fatalf("reload snapshot: %v", err)
	}
	if len(snap.items) != 1 || snap.items[0].ISBN13 != "9780306406157" {
		t.Fatalf("expected reloaded snapshot to contain row 1, got %+v", snap.items)
	}
}

func TestFirestoreBulkImportConcurrentTenantsAndCacheInvalidation(t *testing.T) {
	var mu sync.Mutex
	perTenant := make(map[string]map[string]fsItemDoc)

	fsStore := &FirestoreStore{
		cache: make(map[string]*fsUserSnapshot),
		snapshotLoader: func(_ context.Context, uid string) (*fsUserSnapshot, error) {
			mu.Lock()
			defer mu.Unlock()
			tDocs := perTenant[uid]
			items := make([]fsItemDoc, 0, len(tDocs))
			for _, d := range tDocs {
				items = append(items, d)
			}
			return &fsUserSnapshot{items: items, fetchedAt: time.Now()}, nil
		},
		bulkImportWriter: func(_ context.Context, uid string, doc fsItemDoc) error {
			mu.Lock()
			defer mu.Unlock()
			if perTenant[uid] == nil {
				perTenant[uid] = make(map[string]fsItemDoc)
			}
			if _, exists := perTenant[uid][doc.ID]; exists {
				return ErrConflict
			}
			perTenant[uid][doc.ID] = doc
			return nil
		},
	}

	const tenants = 3
	const workersPerTenant = 4
	var wg sync.WaitGroup
	var countsMu sync.Mutex
	createdByTenant := make(map[string]int)
	skippedByTenant := make(map[string]int)

	for ti := 0; ti < tenants; ti++ {
		uid := fmt.Sprintf("tenant-%d", ti)
		for w := 0; w < workersPerTenant; w++ {
			wg.Add(1)
			go func(tenantID string, worker int) {
				defer wg.Done()
				ctx := WithUserID(context.Background(), tenantID)
				// Interleave reads and writes against the same tenant cache.
				_, _ = fsStore.getUserSnapshot(ctx)
				row := ImportItemRow{Line: 1, Input: ItemInput{Title: "Shared ISBN", ISBN13: "978-0-13-419044-0"}}
				if worker%2 == 1 {
					row = ImportItemRow{Line: 1, Input: ItemInput{Title: "Shared ISBN-10", ISBN10: "0-13-419044-0"}}
				}
				res, err := fsStore.BulkImportItems(ctx, []ImportItemRow{row})
				if err != nil {
					t.Errorf("tenant %s worker %d err: %v", tenantID, worker, err)
					return
				}
				_, _ = fsStore.getUserSnapshot(ctx)
				countsMu.Lock()
				createdByTenant[tenantID] += res.Summary.Created
				skippedByTenant[tenantID] += res.Summary.DuplicateSkipped
				countsMu.Unlock()
			}(uid, w)
		}
	}
	wg.Wait()

	for ti := 0; ti < tenants; ti++ {
		uid := fmt.Sprintf("tenant-%d", ti)
		if createdByTenant[uid] != 1 || skippedByTenant[uid] != workersPerTenant-1 {
			t.Fatalf("tenant %s expected 1 created / %d skipped, got %d / %d",
				uid, workersPerTenant-1, createdByTenant[uid], skippedByTenant[uid])
		}
	}
}

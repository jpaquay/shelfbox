package db

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

func TestDBHardenR96_SQLiteMultiHandleReadThenWriteTransactionsRace(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "multi-handle-tx-r96.db")

	const handles = 8
	stores := make([]*SQLiteStore, handles)
	for i := 0; i < handles; i++ {
		st, err := Open(ctx, dbPath)
		if err != nil {
			t.Fatalf("handle %d Open: %v", i, err)
		}
		stores[i] = st
	}
	defer func() {
		for _, st := range stores {
			if st != nil {
				_ = st.Close()
			}
		}
	}()

	// Pre-seed a root location and a scan session so all handles contend on the same rows/tables.
	rootLoc, err := stores[0].CreateLocation(ctx, "Room R96", "", "")
	if err != nil {
		t.Fatalf("CreateLocation root: %v", err)
	}
	sess, err := stores[0].CreateScanSession(ctx, "scan-r96.jpg", "image/jpeg", 800, 600, rootLoc.ID, "model-r96")
	if err != nil {
		t.Fatalf("CreateScanSession: %v", err)
	}

	const opsPerHandle = 4
	var (
		createdItems atomic.Int32
		importedRows atomic.Int32
		createdLocs  atomic.Int32
		createdCands atomic.Int32
		wg           sync.WaitGroup
		start        = make(chan struct{})
	)

	for i, st := range stores {
		wg.Add(1)
		go func(id int, store *SQLiteStore) {
			defer wg.Done()
			<-start
			for j := 0; j < opsPerHandle; j++ {
				// 1. CreateItem + ensureSeriesTx (SELECT -> INSERT)
				item, err := store.CreateItem(ctx, ItemInput{
					Title:        fmt.Sprintf("Item %d-%d", id, j),
					SeriesName:   "Shared Series R96",
					VolumeNumber: fmt.Sprintf("%d", id*opsPerHandle+j+1),
					Publisher:    "Pub R96",
					LocationID:   rootLoc.ID,
				})
				if err != nil {
					t.Errorf("handle %d op %d CreateItem: %v", id, j, err)
					return
				}
				createdItems.Add(1)

				// 2. UpdateItem + ensureSeriesTx (SELECT -> UPDATE)
				if _, err := store.UpdateItem(ctx, item.ID, ItemInput{
					Title:        fmt.Sprintf("Item %d-%d Updated", id, j),
					SeriesName:   "Shared Series R96",
					VolumeNumber: fmt.Sprintf("%d", id*opsPerHandle+j+1),
					Publisher:    "Pub R96",
					LocationID:   rootLoc.ID,
				}); err != nil {
					t.Errorf("handle %d op %d UpdateItem: %v", id, j, err)
					return
				}

				// 3. BulkImportItems (SELECT items/locations/labels/series -> INSERT)
				res, err := store.BulkImportItems(ctx, []ImportItemRow{
					{
						Line: 1,
						Input: ItemInput{
							Title:      fmt.Sprintf("Bulk %d-%d", id, j),
							SeriesName: "Shared Series R96",
							LocationID: rootLoc.ID,
						},
					},
				})
				if err != nil {
					t.Errorf("handle %d op %d BulkImportItems: %v", id, j, err)
					return
				}
				importedRows.Add(int32(res.Summary.Created))

				// 4. CreateLocation + UpdateLocation (SELECT parent/subtree -> INSERT/UPDATE)
				loc, err := store.CreateLocation(ctx, fmt.Sprintf("Shelf %d-%d", id, j), "", rootLoc.ID)
				if err != nil {
					t.Errorf("handle %d op %d CreateLocation: %v", id, j, err)
					return
				}
				if _, err := store.UpdateLocation(ctx, loc.ID, fmt.Sprintf("Shelf %d-%d v2", id, j), "updated", rootLoc.ID); err != nil {
					t.Errorf("handle %d op %d UpdateLocation: %v", id, j, err)
					return
				}
				createdLocs.Add(1)

				// 5. AddScanCandidate + ConfirmScanCandidatesBatch / SetScanCandidateStatus
				cand, err := store.AddScanCandidate(ctx, sess.ID, ScanCandidateInput{
					Title: fmt.Sprintf("Cand %d-%d", id, j),
				})
				if err != nil {
					t.Errorf("handle %d op %d AddScanCandidate: %v", id, j, err)
					return
				}
				if err := store.ConfirmScanCandidatesBatch(ctx, sess.ID, []ScanCandidateConfirm{
					{
						CandidateID: cand.ID,
						ItemID:      item.ID,
						Edited: ItemInput{
							Title:    item.Title,
							ItemType: "book",
						},
					},
				}); err != nil {
					t.Errorf("handle %d op %d ConfirmScanCandidatesBatch: %v", id, j, err)
					return
				}
				createdCands.Add(1)
			}
		}(i, st)
	}
	close(start)
	wg.Wait()

	want := int32(handles * opsPerHandle)
	if createdItems.Load() != want {
		t.Fatalf("createdItems = %d, want %d", createdItems.Load(), want)
	}
	if importedRows.Load() != want {
		t.Fatalf("importedRows = %d, want %d", importedRows.Load(), want)
	}
	if createdLocs.Load() != want {
		t.Fatalf("createdLocs = %d, want %d", createdLocs.Load(), want)
	}
	if createdCands.Load() != want {
		t.Fatalf("createdCands = %d, want %d", createdCands.Load(), want)
	}

	gotSess, err := stores[0].GetScanSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetScanSession: %v", err)
	}
	if gotSess.Status != "completed" || gotSess.ConfirmedCount != int(want) || gotSess.PendingCount != 0 {
		t.Fatalf("final scan session = (status=%q confirmed=%d pending=%d), want (completed, %d, 0)",
			gotSess.Status, gotSess.ConfirmedCount, gotSess.PendingCount, want)
	}
}

func TestDBHardenR96_SQLiteMultiHandleScanSaveAndDeleteRace(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "multi-handle-scans-r96.db")

	const handles = 6
	stores := make([]*SQLiteStore, handles)
	for i := 0; i < handles; i++ {
		st, err := Open(ctx, dbPath)
		if err != nil {
			t.Fatalf("handle %d Open: %v", i, err)
		}
		stores[i] = st
	}
	defer func() {
		for _, st := range stores {
			if st != nil {
				_ = st.Close()
			}
		}
	}()

	var wg sync.WaitGroup
	start := make(chan struct{})
	for i, st := range stores {
		wg.Add(1)
		go func(id int, store *SQLiteStore) {
			defer wg.Done()
			<-start
			for j := 0; j < 4; j++ {
				sess, err := store.CreateScanSession(ctx, fmt.Sprintf("img-%d-%d.jpg", id, j), "image/jpeg", 640, 480, "", "model-r96")
				if err != nil {
					t.Errorf("handle %d op %d CreateScanSession: %v", id, j, err)
					return
				}
				saved, err := store.SaveScanResults(ctx, sess.ID, "reviewing", "", []ScanCandidateInput{
					{Title: fmt.Sprintf("Spine %d-%d", id, j)},
				})
				if err != nil {
					t.Errorf("handle %d op %d SaveScanResults: %v", id, j, err)
					return
				}
				if len(saved.Candidates) != 1 {
					t.Errorf("handle %d op %d SaveScanResults len=%d, want 1", id, j, len(saved.Candidates))
					return
				}
				if err := store.SetScanCandidateStatus(ctx, sess.ID, saved.Candidates[0].ID, "skipped"); err != nil {
					t.Errorf("handle %d op %d SetScanCandidateStatus: %v", id, j, err)
					return
				}
				item, err := store.CreateItem(ctx, ItemInput{Title: fmt.Sprintf("Confirmed %d-%d", id, j), ItemType: "book"})
				if err != nil {
					t.Errorf("handle %d op %d CreateItem: %v", id, j, err)
					return
				}
				if err := store.ConfirmScanCandidate(ctx, sess.ID, saved.Candidates[0].ID, item.ID, ItemInput{Title: item.Title, ItemType: "book"}); err != nil {
					t.Errorf("handle %d op %d ConfirmScanCandidate: %v", id, j, err)
					return
				}
				if _, err := store.DeleteScanSession(ctx, sess.ID); err != nil {
					t.Errorf("handle %d op %d DeleteScanSession: %v", id, j, err)
					return
				}
			}
		}(i, st)
	}
	close(start)
	wg.Wait()
}

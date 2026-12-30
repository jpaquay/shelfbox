package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
)

func TestLocationsCRUDAndHierarchy(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	// Empty store
	empty, err := st.ListLocations(ctx)
	if err != nil {
		t.Fatalf("ListLocations empty: %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("expected 0 locations initially, got %d", len(empty))
	}

	// Create root, child, grandchild, and sibling branch
	root, err := st.CreateLocation(ctx, "  Study  ", "  Second floor  ", "   ")
	if err != nil {
		t.Fatalf("CreateLocation root: %v", err)
	}
	if root.Name != "Study" || root.Description != "Second floor" || root.ParentID != "" {
		t.Fatalf("unexpected root: %+v", root)
	}
	if root.Path != "Study" || root.DirectCount != 0 || root.TotalCount != 0 {
		t.Fatalf("unexpected root metadata: %+v", root)
	}
	if root.CreatedAt == "" || root.UpdatedAt == "" {
		t.Fatalf("expected timestamps on root: %+v", root)
	}

	attic, err := st.CreateLocation(ctx, "attic", "Boxes", "")
	if err != nil {
		t.Fatalf("CreateLocation attic: %v", err)
	}
	caseA, err := st.CreateLocation(ctx, "Case A", "", root.ID)
	if err != nil {
		t.Fatalf("CreateLocation caseA: %v", err)
	}
	shelfTop, err := st.CreateLocation(ctx, "Top Shelf", "Favorites", caseA.ID)
	if err != nil {
		t.Fatalf("CreateLocation shelfTop: %v", err)
	}

	// Attach items at root, middle, and leaf to verify DirectCount vs TotalCount
	if _, err := st.CreateItem(ctx, ItemInput{Title: "Root Book", LocationID: root.ID}); err != nil {
		t.Fatalf("CreateItem root: %v", err)
	}
	if _, err := st.CreateItem(ctx, ItemInput{Title: "Case Book", LocationID: caseA.ID}); err != nil {
		t.Fatalf("CreateItem caseA: %v", err)
	}
	if _, err := st.CreateItem(ctx, ItemInput{Title: "Shelf Book 1", LocationID: shelfTop.ID}); err != nil {
		t.Fatalf("CreateItem shelf1: %v", err)
	}
	if _, err := st.CreateItem(ctx, ItemInput{Title: "Shelf Book 2", LocationID: shelfTop.ID}); err != nil {
		t.Fatalf("CreateItem shelf2: %v", err)
	}

	// ListLocations sorted case-insensitively by Path
	locs, err := st.ListLocations(ctx)
	if err != nil {
		t.Fatalf("ListLocations: %v", err)
	}
	wantPaths := []string{
		"attic",
		"Study",
		"Study › Case A",
		"Study › Case A › Top Shelf",
	}
	if len(locs) != len(wantPaths) {
		t.Fatalf("len(locs) = %d, want %d", len(locs), len(wantPaths))
	}
	for i, want := range wantPaths {
		if locs[i].Path != want {
			t.Errorf("locs[%d].Path = %q, want %q", i, locs[i].Path, want)
		}
	}

	gotRoot, err := st.GetLocation(ctx, root.ID)
	if err != nil {
		t.Fatalf("GetLocation root: %v", err)
	}
	if gotRoot.DirectCount != 1 || gotRoot.TotalCount != 4 {
		t.Errorf("root counts direct=%d total=%d, want 1/4", gotRoot.DirectCount, gotRoot.TotalCount)
	}

	gotCase, err := st.GetLocation(ctx, caseA.ID)
	if err != nil {
		t.Fatalf("GetLocation caseA: %v", err)
	}
	if gotCase.DirectCount != 1 || gotCase.TotalCount != 3 {
		t.Errorf("caseA counts direct=%d total=%d, want 1/3", gotCase.DirectCount, gotCase.TotalCount)
	}

	// Reparent caseA under attic and rename
	moved, err := st.UpdateLocation(ctx, caseA.ID, "  Crate A  ", "  Moved  ", attic.ID)
	if err != nil {
		t.Fatalf("UpdateLocation reparent: %v", err)
	}
	if moved.Name != "Crate A" || moved.Description != "Moved" || moved.ParentID != attic.ID {
		t.Fatalf("unexpected moved location: %+v", moved)
	}
	if moved.Path != "attic › Crate A" {
		t.Errorf("moved.Path = %q, want %q", moved.Path, "attic › Crate A")
	}

	afterRoot, err := st.GetLocation(ctx, root.ID)
	if err != nil {
		t.Fatalf("GetLocation root after move: %v", err)
	}
	if afterRoot.DirectCount != 1 || afterRoot.TotalCount != 1 {
		t.Errorf("root counts after move direct=%d total=%d, want 1/1", afterRoot.DirectCount, afterRoot.TotalCount)
	}
	afterAttic, err := st.GetLocation(ctx, attic.ID)
	if err != nil {
		t.Fatalf("GetLocation attic after move: %v", err)
	}
	if afterAttic.DirectCount != 0 || afterAttic.TotalCount != 3 {
		t.Errorf("attic counts after move direct=%d total=%d, want 0/3", afterAttic.DirectCount, afterAttic.TotalCount)
	}

	// Promote caseA back to a root location by clearing parentID
	promoted, err := st.UpdateLocation(ctx, caseA.ID, "Crate A", "Root now", "")
	if err != nil {
		t.Fatalf("UpdateLocation promote: %v", err)
	}
	if promoted.ParentID != "" || promoted.Path != "Crate A" {
		t.Errorf("promoted got parent=%q path=%q, want ''/'Crate A'", promoted.ParentID, promoted.Path)
	}

	// Helpers: locationPathsMap and locationSubtreeIDs
	paths, err := st.locationPathsMap(ctx)
	if err != nil {
		t.Fatalf("locationPathsMap: %v", err)
	}
	if paths[shelfTop.ID] != "Crate A › Top Shelf" {
		t.Errorf("paths[shelfTop] = %q, want %q", paths[shelfTop.ID], "Crate A › Top Shelf")
	}
	sub, err := st.locationSubtreeIDs(ctx, caseA.ID)
	if err != nil {
		t.Fatalf("locationSubtreeIDs: %v", err)
	}
	wantSub := []string{caseA.ID, shelfTop.ID}
	if !reflect.DeepEqual(sub, wantSub) {
		t.Errorf("locationSubtreeIDs = %v, want %v", sub, wantSub)
	}
	if _, err := st.locationSubtreeIDs(ctx, "no-such-loc"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("locationSubtreeIDs missing expected sql.ErrNoRows, got %v", err)
	}
}

func TestLocationsValidationAndErrors(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	// Empty / whitespace name rejected
	for _, bad := range []string{"", "   ", "\t\n"} {
		if _, err := st.CreateLocation(ctx, bad, "desc", ""); !errors.Is(err, ErrInvalid) {
			t.Errorf("CreateLocation(%q) expected ErrInvalid, got %v", bad, err)
		}
	}

	// Non-existent parent on create -> ErrInvalid
	if _, err := st.CreateLocation(ctx, "Orphan", "", "missing-parent"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("CreateLocation missing parent expected ErrInvalid, got %v", err)
	}

	// Missing/empty ID on GetLocation, UpdateLocation, DeleteLocation
	for _, badID := range []string{"", "missing-location-id"} {
		if _, err := st.GetLocation(ctx, badID); !errors.Is(err, ErrNotFound) {
			t.Errorf("GetLocation(%q) expected ErrNotFound, got %v", badID, err)
		}
		if err := st.DeleteLocation(ctx, badID); !errors.Is(err, ErrNotFound) {
			t.Errorf("DeleteLocation(%q) expected ErrNotFound, got %v", badID, err)
		}
		if _, err := st.UpdateLocation(ctx, badID, "Valid", "", "some-parent"); !errors.Is(err, ErrNotFound) {
			t.Errorf("UpdateLocation(%q, with parent) expected ErrNotFound, got %v", badID, err)
		}
	}
	if _, err := st.UpdateLocation(ctx, "missing-location-id", "Valid", "", ""); !errors.Is(err, ErrNotFound) {
		t.Errorf("UpdateLocation(missing, no parent) expected ErrNotFound, got %v", err)
	}
	// Note: empty id with empty parentID triggers the parentID == id guard before DB lookup.
	if _, err := st.UpdateLocation(ctx, "", "Valid", "", ""); !errors.Is(err, ErrInvalid) {
		t.Errorf("UpdateLocation('', '') expected ErrInvalid, got %v", err)
	}

	parent, err := st.CreateLocation(ctx, "Parent", "", "")
	if err != nil {
		t.Fatalf("CreateLocation parent: %v", err)
	}
	child, err := st.CreateLocation(ctx, "Child", "", parent.ID)
	if err != nil {
		t.Fatalf("CreateLocation child: %v", err)
	}
	grandchild, err := st.CreateLocation(ctx, "Grandchild", "", child.ID)
	if err != nil {
		t.Fatalf("CreateLocation grandchild: %v", err)
	}

	// Empty name on update -> ErrInvalid
	if _, err := st.UpdateLocation(ctx, parent.ID, "   ", "", ""); !errors.Is(err, ErrInvalid) {
		t.Errorf("UpdateLocation blank name expected ErrInvalid, got %v", err)
	}
	// Self-parent -> ErrInvalid
	if _, err := st.UpdateLocation(ctx, parent.ID, "Parent", "", parent.ID); !errors.Is(err, ErrInvalid) {
		t.Errorf("UpdateLocation self-parent expected ErrInvalid, got %v", err)
	}
	// Circular parent (direct child and grandchild) -> ErrInvalid
	if _, err := st.UpdateLocation(ctx, parent.ID, "Parent", "", child.ID); !errors.Is(err, ErrInvalid) {
		t.Errorf("UpdateLocation child as parent expected ErrInvalid, got %v", err)
	}
	if _, err := st.UpdateLocation(ctx, parent.ID, "Parent", "", grandchild.ID); !errors.Is(err, ErrInvalid) {
		t.Errorf("UpdateLocation grandchild as parent expected ErrInvalid, got %v", err)
	}
	// Non-existent parentID on update -> ErrInvalid
	if _, err := st.UpdateLocation(ctx, child.ID, "Child", "", "no-such-parent"); !errors.Is(err, ErrInvalid) {
		t.Errorf("UpdateLocation missing parent expected ErrInvalid, got %v", err)
	}
}

func TestLocationsDeleteNullifiesChildrenAndItems(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	room, err := st.CreateLocation(ctx, "Bedroom", "", "")
	if err != nil {
		t.Fatalf("CreateLocation room: %v", err)
	}
	shelf, err := st.CreateLocation(ctx, "Nightstand", "", room.ID)
	if err != nil {
		t.Fatalf("CreateLocation shelf: %v", err)
	}
	it, err := st.CreateItem(ctx, ItemInput{Title: "Bedside Novel", LocationID: room.ID})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}

	if err := st.DeleteLocation(ctx, room.ID); err != nil {
		t.Fatalf("DeleteLocation room: %v", err)
	}
	// Second delete returns ErrNotFound
	if err := st.DeleteLocation(ctx, room.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second DeleteLocation expected ErrNotFound, got %v", err)
	}

	// Child survives with parent_id cleared
	gotShelf, err := st.GetLocation(ctx, shelf.ID)
	if err != nil {
		t.Fatalf("GetLocation shelf after parent delete: %v", err)
	}
	if gotShelf.ParentID != "" || gotShelf.Path != "Nightstand" {
		t.Errorf("shelf after parent delete: parent=%q path=%q, want ''/'Nightstand'", gotShelf.ParentID, gotShelf.Path)
	}

	// Item survives with location_id and location_path cleared
	gotItem, err := st.GetItem(ctx, it.ID)
	if err != nil {
		t.Fatalf("GetItem after location delete: %v", err)
	}
	if gotItem.LocationID != "" || gotItem.LocationPath != "" {
		t.Errorf("item after location delete: location_id=%q path=%q, want empty", gotItem.LocationID, gotItem.LocationPath)
	}
}

func TestLocationsConcurrentAccess(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	root, err := st.CreateLocation(ctx, "Library", "", "")
	if err != nil {
		t.Fatalf("CreateLocation root: %v", err)
	}

	const workers = 12
	var wg sync.WaitGroup
	errCh := make(chan error, workers*5)
	idsCh := make(chan string, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			loc, err := st.CreateLocation(ctx, fmt.Sprintf("Shelf-%02d", n), "desc", root.ID)
			if err != nil {
				errCh <- fmt.Errorf("create %d: %w", n, err)
				return
			}
			idsCh <- loc.ID
			if _, err := st.ListLocations(ctx); err != nil {
				errCh <- fmt.Errorf("list %d: %w", n, err)
			}
			if _, err := st.GetLocation(ctx, loc.ID); err != nil {
				errCh <- fmt.Errorf("get %d: %w", n, err)
			}
		}(i)
	}
	wg.Wait()
	close(idsCh)

	var ids []string
	for id := range idsCh {
		ids = append(ids, id)
	}

	for i, id := range ids {
		wg.Add(2)
		go func(idx int, lid string) {
			defer wg.Done()
			_, err := st.UpdateLocation(ctx, lid, fmt.Sprintf("Shelf-Updated-%02d", idx), "new", root.ID)
			if err != nil && !errors.Is(err, ErrNotFound) {
				errCh <- fmt.Errorf("update %s: %w", lid, err)
			}
		}(i, id)
		go func(lid string) {
			defer wg.Done()
			if err := st.DeleteLocation(ctx, lid); err != nil && !errors.Is(err, ErrNotFound) {
				errCh <- fmt.Errorf("delete %s: %w", lid, err)
			}
		}(id)
	}
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Error(err)
	}
}

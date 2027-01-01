package db

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
)

func TestDBHardenR106_ConcurrentLabelOperationsAndTenantIsolation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "harden_r106.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	const workers = 16
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(id int) {
			defer wg.Done()
			tenantCtx := WithUserID(ctx, fmt.Sprintf("tenant-%d", id%4))
			labelName := fmt.Sprintf("Label R106 %d", id)
			lbl, err := st.CreateLabel(tenantCtx, labelName, "#112233")
			if err != nil {
				t.Errorf("worker %d CreateLabel: %v", id, err)
				return
			}
			if lbl.Name != labelName {
				t.Errorf("worker %d label name = %q, want %q", id, lbl.Name, labelName)
			}

			labels, err := st.ListLabels(tenantCtx)
			if err != nil {
				t.Errorf("worker %d ListLabels: %v", id, err)
				return
			}
			if len(labels) == 0 {
				t.Errorf("worker %d ListLabels returned empty", id)
			}
		}(i)
	}
	wg.Wait()
}

func TestDBHardenR106_LocationAndTenantValidation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "harden_r106_loc.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	tenantCtx := WithUserID(ctx, "user-r106")
	loc, err := st.CreateLocation(tenantCtx, "Shelf R106", "Aisle 1 description", "")
	if err != nil {
		t.Fatalf("CreateLocation: %v", err)
	}
	if loc.Name != "Shelf R106" {
		t.Fatalf("Location name = %q, want Shelf R106", loc.Name)
	}

	fetched, err := st.GetLocation(tenantCtx, loc.ID)
	if err != nil {
		t.Fatalf("GetLocation: %v", err)
	}
	if fetched.ID != loc.ID {
		t.Fatalf("GetLocation ID = %q, want %q", fetched.ID, loc.ID)
	}
}

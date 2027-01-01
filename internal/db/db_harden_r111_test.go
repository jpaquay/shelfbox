package db

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
)

func TestDBHardenR111_ConcurrentBulkImportAndSearchRace(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "harden_r111.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	const workers = 8
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(id int) {
			defer wg.Done()
			tenantCtx := WithUserID(ctx, fmt.Sprintf("tenant-%d", id%2))
			rows := []ImportItemRow{
				{
					Line: 1,
					Input: ItemInput{
						Title:         fmt.Sprintf("Item R111 %d-1", id),
						Authors:       fmt.Sprintf("Author %d", id),
						ItemType:      "book",
						ReadingStatus: "owned",
					},
				},
				{
					Line: 2,
					Input: ItemInput{
						Title:         fmt.Sprintf("Item R111 %d-2", id),
						Authors:       fmt.Sprintf("Author %d", id),
						ItemType:      "book",
						ReadingStatus: "wanted",
					},
				},
			}
			res, err := st.BulkImportItems(tenantCtx, rows)
			if err != nil {
				t.Errorf("worker %d BulkImportItems: %v", id, err)
				return
			}
			if res.Summary.Created == 0 {
				t.Errorf("worker %d BulkImportItems created 0 items", id)
			}

			items, _, err := st.ListItems(tenantCtx, ItemFilter{Limit: 10})
			if err != nil {
				t.Errorf("worker %d ListItems: %v", id, err)
				return
			}
			if len(items) == 0 {
				t.Errorf("worker %d ListItems returned empty", id)
			}
		}(i)
	}
	wg.Wait()
}

func TestDBHardenR111_SettingsAndCatalogCacheNoop(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "harden_r111_cache.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	if err := st.SetSetting(ctx, "r111_key", "value-111"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	val, err := st.GetSetting(ctx, "r111_key")
	if err != nil || val != "value-111" {
		t.Fatalf("GetSetting = %q, %v, want %q, nil", val, err, "value-111")
	}

	// SQLite GetCatalogCache is a no-op returning nil, nil
	ent, err := st.GetCatalogCache(ctx, "9780132350884", "en")
	if err != nil {
		t.Fatalf("GetCatalogCache error: %v", err)
	}
	if ent != nil {
		t.Fatalf("GetCatalogCache = %+v, want nil", ent)
	}
}

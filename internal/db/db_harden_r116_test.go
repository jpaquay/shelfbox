package db

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
)

func TestDBHardenR116_ConcurrentMultiTenantOpsAndSettingsRace(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "harden_r116.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	const workers = 12
	var wg sync.WaitGroup
	wg.Add(workers)

	for i := 0; i < workers; i++ {
		go func(id int) {
			defer wg.Done()
			tenantCtx := WithUserID(ctx, fmt.Sprintf("tenant-r116-%d", id%3))

			// Set settings concurrently
			settingKey := fmt.Sprintf("setting-r116-%d", id)
			settingVal := fmt.Sprintf("val-%d", id)
			if err := st.SetSetting(tenantCtx, settingKey, settingVal); err != nil {
				t.Errorf("worker %d SetSetting: %v", id, err)
				return
			}

			val, err := st.GetSetting(tenantCtx, settingKey)
			if err != nil || val != settingVal {
				t.Errorf("worker %d GetSetting = %q, %v, want %q, nil", id, val, err, settingVal)
				return
			}

			// Bulk import items
			rows := []ImportItemRow{
				{
					Line: 1,
					Input: ItemInput{
						Title:         fmt.Sprintf("Item R116 %d-1", id),
						Authors:       fmt.Sprintf("Author R116 %d", id),
						ItemType:      "book",
						ReadingStatus: "owned",
					},
				},
				{
					Line: 2,
					Input: ItemInput{
						Title:         fmt.Sprintf("Item R116 %d-2", id),
						Authors:       fmt.Sprintf("Author R116 %d", id),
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
				return
			}

			items, _, err := st.ListItems(tenantCtx, ItemFilter{Limit: 10})
			if err != nil {
				t.Errorf("worker %d ListItems: %v", id, err)
				return
			}
			if len(items) == 0 {
				t.Errorf("worker %d ListItems returned empty", id)
				return
			}
		}(i)
	}

	wg.Wait()
}

func TestDBHardenR116_CatalogCacheAndTenantEdgeCases(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "harden_r116_cache.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	tenantCtx := WithUserID(ctx, "tenant-r116-edge")
	ent, err := st.GetCatalogCache(tenantCtx, "9780132350884", "en")
	if err != nil {
		t.Fatalf("GetCatalogCache: %v", err)
	}
	if ent != nil {
		t.Fatalf("GetCatalogCache = %+v, want nil", ent)
	}
}

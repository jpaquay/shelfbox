package db

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestDBHardenR76_SeriesSingleflightKeyNoCrossTenantCollision(t *testing.T) {
	t.Parallel()

	// Auth0-style UIDs containing '|' must never collide with another tenant's series name.
	k1 := seriesSingleflightKey("auth0", "12345|series", "pub")
	k2 := seriesSingleflightKey("auth0|12345", "series", "pub")
	if k1 == k2 {
		t.Fatalf("cross-tenant singleflight key collision on '|': %q == %q", k1, k2)
	}

	// Embedded ':' or '\x00' delimiters must also remain injective.
	k3 := seriesSingleflightKey("tenant", "a\x00b", "pub")
	k4 := seriesSingleflightKey("tenant\x00a", "b", "pub")
	if k3 == k4 {
		t.Fatalf("cross-tenant singleflight key collision on NUL: %q == %q", k3, k4)
	}

	k5 := seriesSingleflightKey("t1", "s1", "p1\x00p2")
	k6 := seriesSingleflightKey("t1", "s1\x00p1", "p2")
	if k5 == k6 {
		t.Fatalf("singleflight key collision between series name and publisher: %q == %q", k5, k6)
	}

	// Both Auth0-style UIDs must still pass tenant validation.
	if !isValidTenantUID("auth0|12345") {
		t.Fatal("expected auth0|12345 to be a valid tenant UID")
	}
}

func TestDBHardenR76_StripSettingTruncatesWALSidecar(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "wal-strip-r76.db")

	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	const secret = "dummy-wal-token-r76-xyz987654321"
	if err := st.SetSetting(ctx, "api_token_r76", secret); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	if err := st.SetSetting(ctx, "keep_r76", "visible-value"); err != nil {
		t.Fatalf("SetSetting keep: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if err := StripSettingFromSQLiteFile(ctx, dbPath, "api_token_r76"); err != nil {
		t.Fatalf("StripSettingFromSQLiteFile: %v", err)
	}

	for _, p := range []string{dbPath, dbPath + "-wal"} {
		data, rErr := os.ReadFile(p)
		if errors.Is(rErr, os.ErrNotExist) {
			continue
		}
		if rErr != nil {
			t.Fatalf("ReadFile(%s): %v", p, rErr)
		}
		if bytes.Contains(data, []byte(secret)) {
			t.Fatalf("stripped secret still present in %s", p)
		}
	}

	reopened, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open reopened: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	if got, err := reopened.GetSetting(ctx, "api_token_r76"); err != nil || got != "" {
		t.Fatalf("expected stripped setting empty, got (%q, %v)", got, err)
	}
	if got, err := reopened.GetSetting(ctx, "keep_r76"); err != nil || got != "visible-value" {
		t.Fatalf("expected keep_r76 preserved, got (%q, %v)", got, err)
	}
}

func TestDBHardenR76_SQLiteNilContextGuardsOnSettingAndStats(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "nilctx-r76.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	//nolint:staticcheck // intentionally testing nil context guard
	if err := st.SetSetting(nil, "k_r76", "v_r76"); err != nil {
		t.Fatalf("SetSetting(nil): %v", err)
	}
	//nolint:staticcheck // intentionally testing nil context guard
	if got, err := st.GetSetting(nil, "k_r76"); err != nil || got != "v_r76" {
		t.Fatalf("GetSetting(nil) = (%q, %v), want (v_r76, nil)", got, err)
	}
	//nolint:staticcheck // intentionally testing nil context guard
	if _, err := st.GetStats(nil); err != nil {
		t.Fatalf("GetStats(nil): %v", err)
	}
}

func TestDBHardenR76_SQLiteListItemsAndSeriesSnapshotConsistencyRace(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "snapshot-r76.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	var done atomic.Bool
	var wg sync.WaitGroup
	errCh := make(chan error, 32)

	// Writer goroutine adds items with series continuously while readers run WAL snapshot queries.
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer done.Store(true)
		for i := 1; i <= 40; i++ {
			if _, err := st.CreateItem(ctx, ItemInput{
				Title:        fmt.Sprintf("Book %d", i),
				SeriesName:   fmt.Sprintf("Series %d", i%5),
				VolumeNumber: fmt.Sprintf("%d", i),
			}); err != nil {
				errCh <- fmt.Errorf("CreateItem %d: %w", i, err)
				return
			}
		}
	}()

	for r := 0; r < 6; r++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for !done.Load() {
				items, total, err := st.ListItems(ctx, ItemFilter{Limit: 200, Offset: 0})
				if err != nil {
					errCh <- fmt.Errorf("reader %d ListItems: %w", id, err)
					return
				}
				if total != len(items) {
					errCh <- fmt.Errorf("reader %d snapshot skew: total=%d len(items)=%d", id, total, len(items))
					return
				}
				seriesList, err := st.ListSeries(ctx)
				if err != nil {
					errCh <- fmt.Errorf("reader %d ListSeries: %w", id, err)
					return
				}
				for _, sr := range seriesList {
					if sr.OwnedCount < 0 {
						errCh <- fmt.Errorf("reader %d negative OwnedCount for %s", id, sr.ID)
						return
					}
				}
			}
		}(r)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}

	// Final sanity check: all 40 items committed and visible.
	items, total, err := st.ListItems(ctx, ItemFilter{Limit: 200})
	if err != nil || total != 40 || len(items) != 40 {
		t.Fatalf("final ListItems = (len=%d total=%d err=%v), want 40", len(items), total, err)
	}
}

func TestDBHardenR76_FirestoreDocKeyValidationAndCatalogCacheBounds(t *testing.T) {
	t.Parallel()

	badKeys := []string{"", ".", "..", "a/b", `a\b`, "a\x00b", "a\nb", strings.Repeat("k", 257)}
	for _, k := range badKeys {
		if isValidFirestoreDocKey(k) {
			t.Errorf("isValidFirestoreDocKey(%q) = true, want false", k)
		}
	}
	for _, k := range []string{"global:scan", "r76_quota", "daily-cap-2027"} {
		if !isValidFirestoreDocKey(k) {
			t.Errorf("isValidFirestoreDocKey(%q) = false, want true", k)
		}
	}

	// Oversized ISBN strings must not produce Firestore doc IDs exceeding bounds.
	longISBN := "978" + strings.Repeat("1", 50)
	if got := catalogCacheDocID(longISBN, "en"); got != "" {
		t.Fatalf("catalogCacheDocID(long) = %q, want empty", got)
	}
	if got := catalogCacheDocID("978-2-0000-0001-2", "en"); got != "9782000000012_en" {
		t.Fatalf("catalogCacheDocID(valid) = %q, want 9782000000012_en", got)
	}

	// Nil context and nil client guards on CatalogCache methods.
	var nilFS *FirestoreStore
	//nolint:staticcheck // intentionally testing nil context guard
	if ent, err := nilFS.GetCatalogCache(nil, "9782000000012", "en"); err != nil || ent != nil {
		t.Fatalf("nil GetCatalogCache(nil) = (%v, %v), want (nil, nil)", ent, err)
	}
	//nolint:staticcheck // intentionally testing nil context guard
	if err := nilFS.PutCatalogCache(nil, CatalogCacheEntry{ISBN13: "9782000000012"}); err != nil {
		t.Fatalf("nil PutCatalogCache(nil) = %v, want nil", err)
	}

	// Quota/daily-cap keys reject invalid Firestore document paths with ErrInvalid.
	emptyFS := &FirestoreStore{cache: make(map[string]*fsUserSnapshot)}
	if _, _, err := emptyFS.IncrementQuotaIfUnderLimit(context.Background(), "bad/key", 5); !errors.Is(err, ErrInvalid) {
		t.Fatalf("IncrementQuotaIfUnderLimit(bad/key) err = %v, want ErrInvalid", err)
	}
	if _, err := emptyFS.ReserveGlobalDailyCap(context.Background(), "bad/key", "2027-01-01", 5); !errors.Is(err, ErrInvalid) {
		t.Fatalf("ReserveGlobalDailyCap(bad/key) err = %v, want ErrInvalid", err)
	}
	if _, _, err := emptyFS.IncrementQuotaIfUnderLimit(context.Background(), "..", 5); !errors.Is(err, ErrInvalid) {
		t.Fatalf("IncrementQuotaIfUnderLimit(..) err = %v, want ErrInvalid", err)
	}
	if _, err := emptyFS.ReserveGlobalDailyCap(context.Background(), "", "2027-01-01", 5); !errors.Is(err, ErrInvalid) {
		t.Fatalf("ReserveGlobalDailyCap(empty) err = %v, want ErrInvalid", err)
	}
}

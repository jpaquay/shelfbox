package db

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

func TestWithUserIDNilContextR46(t *testing.T) {
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			uid := fmt.Sprintf("  uid-r46-%d  ", id)
			ctx := WithUserID(nil, uid) //nolint:staticcheck
			want := fmt.Sprintf("uid-r46-%d", id)
			if got := UserIDFromContext(ctx); got != want {
				t.Errorf("UserIDFromContext = %q, want %q", got, want)
			}
		}(i)
	}
	wg.Wait()
}

func TestFirestoreEnsureSeriesNilAndCancelGuardsR46(t *testing.T) {
	var nilFS *FirestoreStore
	if _, err := nilFS.ensureSeries(context.Background(), "Series R46", "book", "Pub"); err == nil {
		t.Fatal("expected error from nil FirestoreStore.ensureSeries")
	}

	emptyFS := &FirestoreStore{}
	if _, err := emptyFS.ensureSeries(context.Background(), "Series R46", "book", "Pub"); err == nil {
		t.Fatal("expected error from empty FirestoreStore.ensureSeries")
	}

	canceledCtx, cancel := context.WithCancel(WithUserID(context.Background(), "uid-r46"))
	cancel()
	if !errors.Is(canceledCtx.Err(), context.Canceled) {
		t.Fatal("expected canceled context")
	}
	if _, err := emptyFS.ensureSeries(canceledCtx, "Series R46", "book", "Pub"); err == nil {
		t.Fatal("expected error for canceled context")
	}
}

func TestSQLiteConcurrentQuotaAndDailyCapR46(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "r46-wal.db")
	store, err := Open(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = store.Close() }()

	const (
		workers    = 12
		quotaLimit = 5
		dailyLimit = 7
		day        = "2027-01-01"
	)

	var (
		quotaAllowed atomic.Int32
		dailyAllowed atomic.Int32
		wg           sync.WaitGroup
	)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			ctx := context.Background()
			if _, ok, qErr := store.IncrementQuotaIfUnderLimit(ctx, "starter_r46", quotaLimit); qErr != nil {
				t.Errorf("IncrementQuotaIfUnderLimit: %v", qErr)
			} else if ok {
				quotaAllowed.Add(1)
			}
			if ok, dErr := store.ReserveGlobalDailyCap(ctx, "daily_r46", day, dailyLimit); dErr != nil {
				t.Errorf("ReserveGlobalDailyCap: %v", dErr)
			} else if ok {
				dailyAllowed.Add(1)
			}
			_, _ = store.GetSetting(ctx, "starter_r46")
			_ = store.SetSetting(ctx, fmt.Sprintf("setting_r46_%d", id), "ok")
		}(i)
	}
	wg.Wait()

	if got := quotaAllowed.Load(); got != quotaLimit {
		t.Fatalf("quotaAllowed = %d, want %d", got, quotaLimit)
	}
	if got := dailyAllowed.Load(); got != dailyLimit {
		t.Fatalf("dailyAllowed = %d, want %d", got, dailyLimit)
	}
}

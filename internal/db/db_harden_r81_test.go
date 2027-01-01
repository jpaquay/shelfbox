package db

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestDBHardenR81_SQLiteGetStatsSnapshotConsistencyRace(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "stats-r81.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	var done atomic.Bool
	var wg sync.WaitGroup
	errCh := make(chan error, 32)

	// Writer creates each item together with a brand-new unique series inside one write tx.
	// With GetStats wrapped in a single read-only tx, SeriesCount must never exceed TotalItems.
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer done.Store(true)
		for i := 1; i <= 40; i++ {
			if _, err := st.CreateItem(ctx, ItemInput{
				Title:        fmt.Sprintf("Item %d", i),
				SeriesName:   fmt.Sprintf("UniqueSeries %d", i),
				VolumeNumber: "1",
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
				stats, err := st.GetStats(ctx)
				if err != nil {
					errCh <- fmt.Errorf("reader %d GetStats: %w", id, err)
					return
				}
				if stats.SeriesCount != stats.TotalItems {
					errCh <- fmt.Errorf("reader %d snapshot skew: SeriesCount=%d TotalItems=%d", id, stats.SeriesCount, stats.TotalItems)
					return
				}
			}
		}(r)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}

	finalStats, err := st.GetStats(ctx)
	if err != nil {
		t.Fatalf("final GetStats: %v", err)
	}
	if finalStats.TotalItems != 40 || finalStats.SeriesCount != 40 {
		t.Fatalf("final stats = (items=%d series=%d), want (40, 40)", finalStats.TotalItems, finalStats.SeriesCount)
	}
}

func TestDBHardenR81_SQLiteGetSeriesSnapshotConsistencyRace(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "series-r81.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	first, err := st.CreateItem(ctx, ItemInput{
		Title:        "Vol 1",
		SeriesName:   "Series R81",
		VolumeNumber: "1",
	})
	if err != nil {
		t.Fatalf("CreateItem seed: %v", err)
	}
	seriesID := first.SeriesID

	var done atomic.Bool
	var wg sync.WaitGroup
	errCh := make(chan error, 32)

	wg.Add(1)
	go func() {
		defer wg.Done()
		defer done.Store(true)
		for i := 2; i <= 35; i++ {
			if _, err := st.CreateItem(ctx, ItemInput{
				Title:        fmt.Sprintf("Vol %d", i),
				SeriesName:   "Series R81",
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
				sr, err := st.GetSeries(ctx, seriesID)
				if err != nil {
					errCh <- fmt.Errorf("reader %d GetSeries: %w", id, err)
					return
				}
				if sr.OwnedCount != len(sr.Items) {
					errCh <- fmt.Errorf("reader %d skew: OwnedCount=%d len(Items)=%d", id, sr.OwnedCount, len(sr.Items))
					return
				}
			}
		}(r)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}

	finalSR, err := st.GetSeries(ctx, seriesID)
	if err != nil {
		t.Fatalf("final GetSeries: %v", err)
	}
	if finalSR.OwnedCount != 35 || len(finalSR.Items) != 35 {
		t.Fatalf("final series = (owned=%d len=%d), want 35", finalSR.OwnedCount, len(finalSR.Items))
	}
}

func TestDBHardenR81_SQLiteGetScanSessionSnapshotConsistencyRace(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "scan-r81.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	sess, err := st.CreateScanSession(ctx, "scan-r81.jpg", "image/jpeg", 800, 600, "", "model-r81")
	if err != nil {
		t.Fatalf("CreateScanSession: %v", err)
	}
	cand1, err := st.AddScanCandidate(ctx, sess.ID, ScanCandidateInput{Title: "Seed Book"})
	if err != nil {
		t.Fatalf("AddScanCandidate seed: %v", err)
	}
	if err := st.SetScanCandidateStatus(ctx, sess.ID, cand1.ID, "skipped"); err != nil {
		t.Fatalf("SetScanCandidateStatus: %v", err)
	}

	var done atomic.Bool
	var wg sync.WaitGroup
	errCh := make(chan error, 32)

	// AddScanCandidate inserts a pending candidate and transitions the session back to "reviewing"
	// inside the same write tx. A single read-only tx in GetScanSession guarantees a completed
	// session is never observed with pending candidates.
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer done.Store(true)
		for i := 1; i <= 25; i++ {
			c, err := st.AddScanCandidate(ctx, sess.ID, ScanCandidateInput{Title: fmt.Sprintf("Cand %d", i)})
			if err != nil {
				errCh <- fmt.Errorf("AddScanCandidate %d: %w", i, err)
				return
			}
			if err := st.SetScanCandidateStatus(ctx, sess.ID, c.ID, "skipped"); err != nil {
				errCh <- fmt.Errorf("SetScanCandidateStatus %d: %w", i, err)
				return
			}
		}
	}()

	for r := 0; r < 6; r++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for !done.Load() {
				got, err := st.GetScanSession(ctx, sess.ID)
				if err != nil {
					errCh <- fmt.Errorf("reader %d GetScanSession: %w", id, err)
					return
				}
				if got.Status == "completed" && got.PendingCount > 0 {
					errCh <- fmt.Errorf("reader %d skew: status=completed with pending=%d", id, got.PendingCount)
					return
				}
				if got.Status == "reviewing" && got.TotalCandidates > 0 && got.PendingCount == 0 {
					errCh <- fmt.Errorf("reader %d skew: status=reviewing with pending=0 total=%d", id, got.TotalCandidates)
					return
				}
			}
		}(r)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}

func TestDBHardenR81_SQLiteConcurrentOpenBusyTimeout(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "concurrent-open-r81.db")

	// Seed DB first so concurrent opens race on WAL pragmas/migrations.
	seed, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("seed Open: %v", err)
	}
	if err := seed.Close(); err != nil {
		t.Fatalf("seed Close: %v", err)
	}

	const workers = 10
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(id int) {
			defer wg.Done()
			st, err := Open(ctx, dbPath)
			if err != nil {
				t.Errorf("worker %d Open: %v", id, err)
				return
			}
			defer func() { _ = st.Close() }()
			if err := st.Ping(ctx); err != nil {
				t.Errorf("worker %d Ping: %v", id, err)
			}
		}(i)
	}
	wg.Wait()
}

func TestDBHardenR81_FirestoreSettingAndBatchConfirmDocKeyGuards(t *testing.T) {
	t.Parallel()

	emptyFS := &FirestoreStore{cache: make(map[string]*fsUserSnapshot)}
	unauthCtx := context.Background()
	badTenantCtx := WithUserID(context.Background(), "bad/tenant")
	tenantCtx := WithUserID(context.Background(), "tenant-r81")

	// Unauthenticated callers always receive ErrUnauthorized even on malformed keys.
	if _, err := emptyFS.GetSetting(unauthCtx, "bad/key"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("unauth GetSetting err = %v, want ErrUnauthorized", err)
	}
	if err := emptyFS.SetSetting(unauthCtx, "bad/key", "v"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("unauth SetSetting err = %v, want ErrUnauthorized", err)
	}
	if err := emptyFS.ConfirmScanCandidatesBatch(unauthCtx, "bad/sess", []ScanCandidateConfirm{{CandidateID: "c1"}}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("unauth ConfirmScanCandidatesBatch err = %v, want ErrUnauthorized", err)
	}

	// Invalid tenant UID returns ErrInvalid.
	if _, err := emptyFS.GetSetting(badTenantCtx, "ok_key"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad tenant GetSetting err = %v, want ErrInvalid", err)
	}
	if err := emptyFS.SetSetting(badTenantCtx, "ok_key", "v"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad tenant SetSetting err = %v, want ErrInvalid", err)
	}

	// Valid tenant with invalid document keys returns ErrInvalid before touching client.
	badKeys := []string{"", ".", "..", "a/b", `a\b`, "a\x00b", "a\nb", strings.Repeat("k", 257)}
	for _, k := range badKeys {
		if _, err := emptyFS.GetSetting(tenantCtx, k); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "invalid setting key") {
			t.Errorf("GetSetting(%q) err = %v, want invalid setting key", k, err)
		}
		if err := emptyFS.SetSetting(tenantCtx, k, "v"); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "invalid setting key") {
			t.Errorf("SetSetting(%q) err = %v, want invalid setting key", k, err)
		}
		if err := emptyFS.ConfirmScanCandidatesBatch(tenantCtx, k, []ScanCandidateConfirm{{CandidateID: "c1"}}); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "invalid scan session ID") {
			t.Errorf("ConfirmScanCandidatesBatch(session=%q) err = %v, want invalid scan session ID", k, err)
		}
		if err := emptyFS.ConfirmScanCandidatesBatch(tenantCtx, "sess-ok", []ScanCandidateConfirm{{CandidateID: k}}); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "invalid scan candidate ID") {
			t.Errorf("ConfirmScanCandidatesBatch(cand=%q) err = %v, want invalid scan candidate ID", k, err)
		}
	}
}

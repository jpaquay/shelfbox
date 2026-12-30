package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBoundedSearchTermsInvalidUTF8AndTruncation(t *testing.T) {
	// Invalid UTF-8 bytes early in a long query must be replaced, not wipe subsequent valid tokens.
	input := "tintin\xff\xfe milou " + strings.Repeat("a", 220)
	terms := boundedSearchTerms(input)
	if len(terms) < 2 || terms[0] != "tintin" || terms[1] != "milou" {
		t.Fatalf("expected [tintin milou ...], got %v", terms)
	}

	// Trailing multi-byte rune split at maxSearchQueryBytes must remain valid UTF-8.
	longUTF8 := strings.Repeat("é", maxSearchQueryBytes)
	q := sanitizeFTSQuery(longUTF8)
	if !strings.HasPrefix(q, `"`) || !strings.HasSuffix(q, `"*`) {
		t.Fatalf("expected valid quoted FTS term, got %q", q)
	}
	for i, r := range q {
		if r == '\ufffd' {
			t.Fatalf("unexpected replacement rune at byte %d in %q", i, q)
		}
	}
}

func TestFirestoreScanJSONGuardsCancelAndSeriesOrder(t *testing.T) {
	ctx := WithUserID(context.Background(), "tenant-harden")
	fsStore := &FirestoreStore{cache: make(map[string]*fsUserSnapshot)}

	// Malformed triage/progress JSON must be rejected before touching Firestore client.
	if err := fsStore.SetScanTriage(ctx, "sess-1", "{bad json"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for malformed triage JSON, got %v", err)
	}
	if err := fsStore.SetScanProgress(ctx, "sess-1", "[unterminated"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for malformed progress JSON, got %v", err)
	}

	// Malformed stored JSON must be dropped on read so ScanSession marshals cleanly.
	ss := fsSessionDocToScanSession(fsScanSessionDoc{
		ID:           "sess-bad",
		Status:       "reviewing",
		TriageJSON:   `{"broken":`,
		ProgressJSON: `not-json`,
	})
	if len(ss.Triage) != 0 || len(ss.Progress) != 0 {
		t.Fatalf("expected malformed raw JSON dropped, got triage=%q progress=%q", ss.Triage, ss.Progress)
	}
	if _, err := json.Marshal(ss); err != nil {
		t.Fatalf("expected ScanSession marshal to succeed: %v", err)
	}

	valid := fsSessionDocToScanSession(fsScanSessionDoc{
		ID:           "sess-ok",
		Status:       "reviewing",
		TriageJSON:   ` {"route":"fast"} `,
		ProgressJSON: ` {"stage":"reading"} `,
	})
	if string(valid.Triage) != `{"route":"fast"}` || string(valid.Progress) != `{"stage":"reading"}` {
		t.Fatalf("expected trimmed valid JSON kept, got triage=%q progress=%q", valid.Triage, valid.Progress)
	}

	// Invalid tenant UID and pre-canceled context must fail before invoking snapshotLoader.
	var loads atomic.Int32
	fsStore.snapshotLoader = func(_ context.Context, _ string) (*fsUserSnapshot, error) {
		loads.Add(1)
		return &fsUserSnapshot{}, nil
	}
	if _, err := fsStore.getUserSnapshot(WithUserID(context.Background(), "../escape")); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for traversal UID, got %v", err)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := fsStore.getUserSnapshot(canceledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if loads.Load() != 0 {
		t.Fatalf("expected snapshotLoader not invoked, got %d calls", loads.Load())
	}

	// Refreshing an existing cached tenant must still enforce defaultMaxCachedItemsTotal by evicting other tenants.
	now := time.Now()
	fsStore.setCachedSnapshot("u-other", &fsUserSnapshot{
		items:     make([]fsItemDoc, 15000),
		fetchedAt: now.Add(-10 * time.Second),
	})
	fsStore.setCachedSnapshot("u-hot", &fsUserSnapshot{
		items:     make([]fsItemDoc, 100),
		fetchedAt: now.Add(-5 * time.Second),
	})
	fsStore.setCachedSnapshot("u-hot", &fsUserSnapshot{
		items:     make([]fsItemDoc, 15000),
		fetchedAt: now,
	})
	fsStore.cacheMu.RLock()
	_, otherPresent := fsStore.cache["u-other"]
	_, hotPresent := fsStore.cache["u-hot"]
	fsStore.cacheMu.RUnlock()
	if otherPresent || !hotPresent {
		t.Fatalf("expected u-other evicted on u-hot refresh under item cap (other=%v hot=%v)", otherPresent, hotPresent)
	}

	// ListSeries must return deterministically sorted series by case-insensitive name then ID.
	fsStore.setCachedSnapshot("tenant-harden", &fsUserSnapshot{
		series: []fsSeriesDoc{
			{ID: "s3", Name: "Thorgal"},
			{ID: "s2", Name: "blacksad"},
			{ID: "s1", Name: "Astérix"},
			{ID: "s0", Name: "blacksad"},
		},
		fetchedAt: now,
	})
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := fsStore.ListSeries(ctx)
			if err != nil {
				t.Errorf("ListSeries err: %v", err)
				return
			}
			wantIDs := []string{"s1", "s0", "s2", "s3"}
			if len(got) != len(wantIDs) {
				t.Errorf("len(ListSeries)=%d, want %d", len(got), len(wantIDs))
				return
			}
			for j, want := range wantIDs {
				if got[j].ID != want {
					t.Errorf("ListSeries[%d].ID=%q, want %q", j, got[j].ID, want)
				}
			}
		}()
	}
	wg.Wait()
}

func TestFirestoreBulkImportMidBatchCancelInvalidatesCache(t *testing.T) {
	ctx, cancel := context.WithCancel(WithUserID(context.Background(), "tenant-cancel"))
	defer cancel()

	var writes atomic.Int32
	fsStore := &FirestoreStore{
		cache: make(map[string]*fsUserSnapshot),
		snapshotLoader: func(_ context.Context, _ string) (*fsUserSnapshot, error) {
			return &fsUserSnapshot{fetchedAt: time.Now()}, nil
		},
		bulkImportWriter: func(_ context.Context, _ string, _ fsItemDoc) error {
			if writes.Add(1) == 1 {
				cancel()
			}
			return nil
		},
	}

	_, err := fsStore.BulkImportItems(ctx, []ImportItemRow{
		{Line: 1, Input: ItemInput{Title: "First"}},
		{Line: 2, Input: ItemInput{Title: "Second"}},
		{Line: 3, Input: ItemInput{Title: "Third"}},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on mid-batch cancellation, got %v", err)
	}
	if writes.Load() != 1 {
		t.Fatalf("expected import to halt after 1 write, got %d", writes.Load())
	}
	fsStore.cacheMu.RLock()
	_, stillCached := fsStore.cache["tenant-cancel"]
	fsStore.cacheMu.RUnlock()
	if stillCached {
		t.Fatal("expected cache invalidated after partial canceled import")
	}
}

func TestSQLiteScanJSONAndPaginationBoundsRace(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "bounds.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	sess, err := st.CreateScanSession(ctx, "shelf.jpg", "image/jpeg", 800, 600, "", "gemini-4-helium")
	if err != nil {
		t.Fatalf("CreateScanSession: %v", err)
	}
	for i := 0; i < 5; i++ {
		if _, err := st.CreateItem(ctx, ItemInput{Title: fmt.Sprintf("Book %d", i)}); err != nil {
			t.Fatalf("CreateItem %d: %v", i, err)
		}
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if err := st.SetScanTriage(ctx, sess.ID, "{bad"); !errors.Is(err, ErrInvalid) {
				t.Errorf("expected ErrInvalid triage: %v", err)
			}
			if err := st.SetScanProgress(ctx, sess.ID, fmt.Sprintf(`{"step":%d}`, idx)); err != nil {
				t.Errorf("SetScanProgress valid: %v", err)
			}
			if items, total, err := st.ListItems(ctx, ItemFilter{Limit: 999999, Offset: -10}); err != nil || total != 5 || len(items) != 5 {
				t.Errorf("ListItems bounds: len=%d total=%d err=%v", len(items), total, err)
			}
			if items, total, err := st.ListItems(ctx, ItemFilter{Limit: 10, Offset: math.MaxInt}); err != nil || total != 5 || len(items) != 0 {
				t.Errorf("ListItems max offset: len=%d total=%d err=%v", len(items), total, err)
			}
			if sessions, err := st.ListScanSessions(ctx, 999999); err != nil || len(sessions) != 1 {
				t.Errorf("ListScanSessions bounds: len=%d err=%v", len(sessions), err)
			}
		}(i)
	}
	wg.Wait()
}

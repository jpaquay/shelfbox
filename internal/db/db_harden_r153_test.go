package db

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestDBHardenR153_ItemEnrichmentCoverAndLoanInvariants(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "r153-items.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	yrOld := 2001
	pgOld := 120
	yrNew := 2024
	pgNew := 340

	it, err := st.CreateItem(ctx, ItemInput{
		Title:         "Sample Book R153",
		ItemType:      "book",
		Summary:       "Existing summary",
		ISBN10:        "0306406152",
		Publisher:     "Orig Press",
		PublishedYear: &yrOld,
		PageCount:     &pgOld,
	})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}

	// SetItemEnrichment fills empty fields (isbn13, cover) without overwriting non-empty user fields.
	if err := st.SetItemEnrichment(
		ctx, it.ID,
		"shared:abcdef123456.jpg", "https://example.test/cover.jpg",
		"New summary should not overwrite", "0134685997", "9780306406157",
		"New Press", &yrNew, &pgNew, "done", "",
	); err != nil {
		t.Fatalf("SetItemEnrichment: %v", err)
	}
	got, err := st.GetItem(ctx, it.ID)
	if err != nil {
		t.Fatalf("GetItem: %v", err)
	}
	if got.Summary != "Existing summary" || got.ISBN10 != "0306406152" || got.Publisher != "Orig Press" {
		t.Fatalf("SetItemEnrichment overwrote non-empty fields: %+v", got)
	}
	if got.PublishedYear == nil || *got.PublishedYear != yrOld || got.PageCount == nil || *got.PageCount != pgOld {
		t.Fatalf("SetItemEnrichment overwrote year/pages: %+v", got)
	}
	if got.ISBN13 != "9780306406157" || got.CoverPath != "shared:abcdef123456.jpg" || got.CoverSourceURL != "https://example.test/cover.jpg" {
		t.Fatalf("SetItemEnrichment failed to fill empty fields: %+v", got)
	}

	// SetItemCover preserves cover_source_url when empty sourceURL is passed; ClearItemCover clears both.
	if err := st.SetItemCover(ctx, it.ID, "shared:fedcba654321.jpg", ""); err != nil {
		t.Fatalf("SetItemCover: %v", err)
	}
	got, _ = st.GetItem(ctx, it.ID)
	if got.CoverPath != "shared:fedcba654321.jpg" || got.CoverSourceURL != "https://example.test/cover.jpg" {
		t.Fatalf("SetItemCover did not preserve source URL: %+v", got)
	}
	if err := st.ClearItemCover(ctx, it.ID); err != nil {
		t.Fatalf("ClearItemCover: %v", err)
	}
	got, _ = st.GetItem(ctx, it.ID)
	if got.CoverPath != "" || got.CoverSourceURL != "" {
		t.Fatalf("ClearItemCover left fields populated: %+v", got)
	}

	// LoanItem validation, truncation, and ReturnItem.
	if _, err := st.LoanItem(ctx, it.ID, "   ", ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("LoanItem blank err = %v, want ErrInvalid", err)
	}
	longBorrower := strings.Repeat("b", maxItemMetaRunes+50)
	loaned, err := st.LoanItem(ctx, it.ID, longBorrower, " 2027-02-01 ")
	if err != nil {
		t.Fatalf("LoanItem: %v", err)
	}
	if len([]rune(loaned.LoanedTo)) != maxItemMetaRunes || loaned.LoanDueAt != "2027-02-01" || loaned.LoanedAt == "" {
		t.Fatalf("unexpected loaned item: len=%d due=%q at=%q", len([]rune(loaned.LoanedTo)), loaned.LoanDueAt, loaned.LoanedAt)
	}
	loanedOnly := true
	notLoaned := false
	itemsLoaned, totLoaned, err := st.ListItems(ctx, ItemFilter{Loaned: &loanedOnly, CoverStatus: "missing_cover", Limit: 999999, Offset: -5})
	if err != nil || totLoaned != 1 || len(itemsLoaned) != 1 {
		t.Fatalf("ListItems loaned=true missing_cover = (%d, %d, %v)", totLoaned, len(itemsLoaned), err)
	}
	if _, totUnloaned, err := st.ListItems(ctx, ItemFilter{Loaned: &notLoaned}); err != nil || totUnloaned != 0 {
		t.Fatalf("ListItems loaned=false = (%d, %v)", totUnloaned, err)
	}
	returned, err := st.ReturnItem(ctx, it.ID)
	if err != nil {
		t.Fatalf("ReturnItem: %v", err)
	}
	if returned.LoanedTo != "" || returned.LoanedAt != "" || returned.LoanDueAt != "" {
		t.Fatalf("ReturnItem left loan fields set: %+v", returned)
	}

	// ErrNotFound across mutators for missing IDs.
	const missing = "missing-item-r153"
	if err := st.SetItemEnrichment(ctx, missing, "", "", "", "", "", "", nil, nil, "done", ""); !errors.Is(err, ErrNotFound) {
		t.Errorf("SetItemEnrichment missing err = %v", err)
	}
	if err := st.SetItemCover(ctx, missing, "p", "u"); !errors.Is(err, ErrNotFound) {
		t.Errorf("SetItemCover missing err = %v", err)
	}
	if err := st.ClearItemCover(ctx, missing); !errors.Is(err, ErrNotFound) {
		t.Errorf("ClearItemCover missing err = %v", err)
	}
	if _, err := st.LoanItem(ctx, missing, "reader", ""); !errors.Is(err, ErrNotFound) {
		t.Errorf("LoanItem missing err = %v", err)
	}
	if _, err := st.ReturnItem(ctx, missing); !errors.Is(err, ErrNotFound) {
		t.Errorf("ReturnItem missing err = %v", err)
	}
	if err := st.DeleteItem(ctx, missing); !errors.Is(err, ErrNotFound) {
		t.Errorf("DeleteItem missing err = %v", err)
	}
}

func TestDBHardenR153_BulkImportScanCandidateAndSeriesBackfill(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "r153-import.db")
	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// Empty batch and over-limit batch.
	if res, err := st.BulkImportItems(ctx, nil); err != nil || res.Summary.Created != 0 {
		t.Fatalf("empty BulkImportItems = (%+v, %v)", res, err)
	}
	tooMany := make([]ImportItemRow, MaxBulkImportRows+1)
	if _, err := st.BulkImportItems(ctx, tooMany); !errors.Is(err, ErrInvalid) {
		t.Fatalf("oversized BulkImportItems err = %v, want ErrInvalid", err)
	}

	// Create valid scan session + candidate for FK check.
	sess, err := st.CreateScanSession(ctx, "scan.jpg", "image/jpeg", 100, 100, "", "dummy-model")
	if err != nil {
		t.Fatalf("CreateScanSession: %v", err)
	}
	cand, err := st.AddScanCandidate(ctx, sess.ID, ScanCandidateInput{Title: "Cand R153", Confidence: "high"})
	if err != nil {
		t.Fatalf("AddScanCandidate: %v", err)
	}

	// Existing item with ISBN-10 equivalent of 9780306406157.
	if _, err := st.CreateItem(ctx, ItemInput{Title: "Preexisting", ISBN10: "0306406152", ItemType: "book"}); err != nil {
		t.Fatalf("CreateItem preexisting: %v", err)
	}

	res, err := st.BulkImportItems(ctx, []ImportItemRow{
		{
			Line:  1,
			Input: ItemInput{Title: "Bad Scan Ref", ItemType: "book", ScanCandidateID: "no-such-cand-r153"},
		},
		{
			Line:  2,
			Input: ItemInput{Title: "Dup Existing", ItemType: "book", ISBN13: "9780306406157"},
		},
		{
			Line:  3,
			Input: ItemInput{Title: "Series Vol 1", ItemType: "comic", SeriesName: "Cycle R153", VolumeNumber: "1", ScanCandidateID: cand.ID, ISBN13: "9780134685991"},
		},
		{
			Line:  4,
			Input: ItemInput{Title: "Series Vol 2", ItemType: "comic", SeriesName: "cycle r153", VolumeNumber: "2", Publisher: "Backfilled Press"},
		},
		{
			Line:  5,
			Input: ItemInput{Title: "Series Vol 3", ItemType: "comic", SeriesName: "Cycle R153", VolumeNumber: "3", Publisher: "Later Press Should Not Overwrite"},
		},
		{
			Line:  6,
			Input: ItemInput{Title: "Dup In Batch", ItemType: "book", ISBN10: "0134685997"},
		},
	})
	if err != nil {
		t.Fatalf("BulkImportItems: %v", err)
	}
	if res.Summary.Created != 3 || res.Summary.Invalid != 1 || res.Summary.DuplicateSkipped != 2 {
		t.Fatalf("unexpected BulkImportItems summary: %+v", res.Summary)
	}

	seriesList, err := st.ListSeries(ctx)
	if err != nil || len(seriesList) != 1 {
		t.Fatalf("ListSeries = (%d, %v)", len(seriesList), err)
	}
	if seriesList[0].Publisher != "Backfilled Press" {
		t.Fatalf("series publisher = %q, want %q", seriesList[0].Publisher, "Backfilled Press")
	}

	// StripSettingFromSQLiteFile with zero keys is a no-op even on canceled context & invalid path.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := StripSettingFromSQLiteFile(canceled, "../bad/path.db"); err != nil {
		t.Fatalf("StripSettingFromSQLiteFile zero keys err = %v, want nil", err)
	}

	// WAL-mode backup strip removes existing key and ignores nonexistent keys cleanly.
	if err := st.SetSetting(ctx, "secret_r153", "dummy-value-to-strip"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	backupPath := filepath.Join(t.TempDir(), "backup-r153.db")
	if err := st.BackupTo(ctx, backupPath); err != nil {
		t.Fatalf("BackupTo: %v", err)
	}
	if err := StripSettingFromSQLiteFile(ctx, backupPath, "secret_r153", "nonexistent_r153"); err != nil {
		t.Fatalf("StripSettingFromSQLiteFile: %v", err)
	}
	bStore, err := Open(ctx, backupPath)
	if err != nil {
		t.Fatalf("Open backup: %v", err)
	}
	defer bStore.Close()
	if val, err := bStore.GetSetting(ctx, "secret_r153"); err != nil || val != "" {
		t.Fatalf("stripped setting = (%q, %v), want empty", val, err)
	}
}

func TestDBHardenR153_SeriesMetricsAndConcurrentStoreRace(t *testing.T) {
	t.Parallel()

	f := func(v float64) *float64 { return &v }
	expTotal := 6
	sr := Series{Name: "Metric Series", ExpectedTotal: &expTotal}
	items := []Item{
		{ID: "i1", SeriesName: "Metric Series", VolumeNumSort: f(1), ReadingStatus: "read", CoverPath: "shared:1234567890ab.jpg", CoverURL: "/api/items/i1/cover?v=1234567890ab"},
		{ID: "i2", SeriesName: "Metric Series", VolumeNumSort: f(3), ReadingStatus: "wishlist"},
		{ID: "i3", SeriesName: "Metric Series", VolumeNumSort: f(2.5), ReadingStatus: "owned"},
		{ID: "i4", SeriesName: "Metric Series", VolumeNumSort: f(0), ReadingStatus: "owned"},
		{ID: "i5", SeriesName: "Metric Series", VolumeNumSort: f(-1), ReadingStatus: "owned"},
		{ID: "i6", SeriesName: "Metric Series", VolumeNumSort: f(math.NaN()), ReadingStatus: "owned"},
		{ID: "i7", SeriesName: "Metric Series", VolumeNumSort: f(math.Inf(1)), ReadingStatus: "owned"},
	}
	computeSeriesMetrics(&sr, items, false)
	if sr.OwnedCount != 6 || sr.WishlistCount != 1 || sr.MaxVolume != 3 {
		t.Fatalf("unexpected counts/max: %+v", sr)
	}
	if sr.CoverItemID != "i1" || sr.Items != nil {
		t.Fatalf("expected cover from i1 and Items nil when includeItems=false: %+v", sr)
	}
	if len(sr.MissingVolumes) != 5 { // 2, 3, 4, 5, 6 (vol 3 is wishlist only)
		t.Fatalf("MissingVolumes = %v, want [2 3 4 5 6]", sr.MissingVolumes)
	}

	// upper > 500 skips generating MissingVolumes slice.
	huge := 501
	srHuge := Series{Name: "Huge", ExpectedTotal: &huge}
	computeSeriesMetrics(&srHuge, nil, true)
	if len(srHuge.MissingVolumes) != 0 {
		t.Fatalf("expected empty MissingVolumes when expectedTotal > 500, got %d", len(srHuge.MissingVolumes))
	}

	// Filename with '#' skips separate read-only pool (readDB == db) and closes cleanly.
	ctx := context.Background()
	hashPath := filepath.Join(t.TempDir(), "shelf#153.db")
	stHash, err := Open(ctx, hashPath)
	if err != nil {
		t.Fatalf("Open hash path: %v", err)
	}
	if stHash.readDB != stHash.db {
		t.Fatal("expected single pool when dbPath contains '#'")
	}
	if err := stHash.Ping(ctx); err != nil {
		t.Fatalf("Ping hash path: %v", err)
	}
	if err := stHash.Close(); err != nil {
		t.Fatalf("Close hash path: %v", err)
	}

	// Concurrent -race stress across item mutations, stats, quotas, and daily cap rollover.
	st, err := Open(ctx, filepath.Join(t.TempDir(), "r153-race.db"))
	if err != nil {
		t.Fatalf("Open race db: %v", err)
	}
	defer st.Close()

	if allowed, err := st.ReserveGlobalDailyCap(ctx, "cap_r153", "2027-01-01", 0); err != nil || allowed {
		t.Fatalf("capLimit=0 = (%v, %v), want (false, nil)", allowed, err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 32)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 6; i++ {
				it, err := st.CreateItem(ctx, ItemInput{Title: fmt.Sprintf("Race-%d-%d", id, i), ItemType: "book"})
				if err != nil {
					errCh <- err
					return
				}
				if _, err := st.LoanItem(ctx, it.ID, fmt.Sprintf("reader-%d", id), "2027-03-01"); err != nil {
					errCh <- err
					return
				}
				if err := st.SetItemCover(ctx, it.ID, "shared:112233445566.jpg", "https://example.test/c.jpg"); err != nil {
					errCh <- err
					return
				}
				if _, err := st.ReturnItem(ctx, it.ID); err != nil {
					errCh <- err
					return
				}
				if _, _, err := st.ListItems(ctx, ItemFilter{Sort: "series_asc", Limit: 10}); err != nil {
					errCh <- err
					return
				}
				if _, err := st.GetStats(ctx); err != nil {
					errCh <- err
					return
				}
				if _, _, err := st.IncrementQuotaIfUnderLimit(ctx, "q_r153", 20); err != nil {
					errCh <- err
					return
				}
				day := "2027-01-01"
				if i >= 3 {
					day = "2027-01-02"
				}
				if _, err := st.ReserveGlobalDailyCap(ctx, "cap_r153", day, 100); err != nil {
					errCh <- err
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

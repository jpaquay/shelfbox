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

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestDBHardenR150_LabelLocationSeriesAndScanBatchRollbackRace(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "r150.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// Label validation, color normalization, conflict, and delete edges.
	if err := ValidateLabelName("   "); !errors.Is(err, ErrInvalid) {
		t.Fatalf("blank label name err = %v, want ErrInvalid", err)
	}
	if err := ValidateLabelName(strings.Repeat("é", maxLabelNameRunes+1)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("overlong UTF-8 label name err = %v, want ErrInvalid", err)
	}
	if got := normalizeHexColor("#AABBCC"); got != "#aabbcc" {
		t.Fatalf("normalizeHexColor uppercase = %q", got)
	}
	for _, badColor := range []string{"", "#abc", "#zzzzzz", "#1234567", "red"} {
		if got := normalizeHexColor(badColor); got != "#4f6d7a" {
			t.Errorf("normalizeHexColor(%q) = %q, want #4f6d7a", badColor, got)
		}
	}
	lblA, err := st.CreateLabel(ctx, strings.Repeat("é", maxLabelNameRunes), "#112233")
	if err != nil {
		t.Fatalf("CreateLabel 100-rune: %v", err)
	}
	if _, err := st.CreateLabel(ctx, lblA.Name, "#445566"); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate CreateLabel err = %v, want ErrConflict", err)
	}
	lblB, err := st.CreateLabel(ctx, "Second-R150", "#445566")
	if err != nil {
		t.Fatalf("CreateLabel B: %v", err)
	}
	if _, err := st.UpdateLabel(ctx, lblB.ID, lblA.Name, "#778899"); !errors.Is(err, ErrConflict) {
		t.Fatalf("UpdateLabel conflict err = %v, want ErrConflict", err)
	}
	if err := st.DeleteLabel(ctx, "missing-label-r150"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DeleteLabel missing err = %v, want ErrNotFound", err)
	}

	// Location 3-hop circular parent guard and delete cascade.
	loc1, err := st.CreateLocation(ctx, "Room", "", "")
	if err != nil {
		t.Fatalf("CreateLocation 1: %v", err)
	}
	loc2, err := st.CreateLocation(ctx, "Case", "", loc1.ID)
	if err != nil {
		t.Fatalf("CreateLocation 2: %v", err)
	}
	loc3, err := st.CreateLocation(ctx, "Shelf", "", loc2.ID)
	if err != nil {
		t.Fatalf("CreateLocation 3: %v", err)
	}
	if _, err := st.UpdateLocation(ctx, loc1.ID, "Room", "", loc3.ID); !errors.Is(err, ErrInvalid) {
		t.Fatalf("3-hop cycle UpdateLocation err = %v, want ErrInvalid", err)
	}
	if _, err := st.UpdateLocation(ctx, loc1.ID, "Room", "", loc1.ID); !errors.Is(err, ErrInvalid) {
		t.Fatalf("self-parent UpdateLocation err = %v, want ErrInvalid", err)
	}
	if _, err := st.UpdateLocation(ctx, loc1.ID, "Room", "", "nonexistent-parent"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("missing parent UpdateLocation err = %v, want ErrInvalid", err)
	}

	// UpdateItem preserves labels when LabelIDs == nil and clears them when LabelIDs == []string{}.
	item, err := st.CreateItem(ctx, ItemInput{
		Title:      "Label Lifecycle R150",
		LocationID: loc3.ID,
		LabelIDs:   []string{lblA.ID, lblB.ID, lblA.ID},
	})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}
	if len(item.Labels) != 2 {
		t.Fatalf("expected 2 deduped labels, got %d", len(item.Labels))
	}
	item, err = st.UpdateItem(ctx, item.ID, ItemInput{Title: "Label Lifecycle R150", LocationID: loc3.ID, LabelIDs: nil})
	if err != nil || len(item.Labels) != 2 {
		t.Fatalf("UpdateItem nil LabelIDs should preserve 2 labels: len=%d err=%v", len(item.Labels), err)
	}
	item, err = st.UpdateItem(ctx, item.ID, ItemInput{Title: "Label Lifecycle R150", LocationID: loc3.ID, LabelIDs: []string{}})
	if err != nil || len(item.Labels) != 0 {
		t.Fatalf("UpdateItem empty LabelIDs should clear labels: len=%d err=%v", len(item.Labels), err)
	}

	// Deleting parent clears child ParentID and deleting leaf clears item LocationID.
	if err := st.DeleteLocation(ctx, loc1.ID); err != nil {
		t.Fatalf("DeleteLocation loc1: %v", err)
	}
	loc2After, err := st.GetLocation(ctx, loc2.ID)
	if err != nil || loc2After.ParentID != "" {
		t.Fatalf("loc2 after parent delete = (%+v, %v)", loc2After, err)
	}
	if err := st.DeleteLocation(ctx, loc3.ID); err != nil {
		t.Fatalf("DeleteLocation loc3: %v", err)
	}
	itemAfter, err := st.GetItem(ctx, item.ID)
	if err != nil || itemAfter.LocationID != "" {
		t.Fatalf("item after location delete = (%q, %v)", itemAfter.LocationID, err)
	}

	// computeSeriesMetrics edge cases: NaN/Inf/0/-1/fractional/1_000_000/1_000_001/ExpectedTotal=501.
	fPtr := func(v float64) *float64 { return &v }
	exp501 := 501
	sr := Series{ExpectedTotal: &exp501}
	computeSeriesMetrics(&sr, []Item{
		{ID: "1", ReadingStatus: "unread", VolumeNumSort: fPtr(1)},
		{ID: "2", ReadingStatus: "wishlist", VolumeNumSort: fPtr(2)},
		{ID: "3", ReadingStatus: "read", VolumeNumSort: fPtr(3)},
		{ID: "nan", ReadingStatus: "unread", VolumeNumSort: fPtr(math.NaN())},
		{ID: "pinf", ReadingStatus: "unread", VolumeNumSort: fPtr(math.Inf(1))},
		{ID: "ninf", ReadingStatus: "unread", VolumeNumSort: fPtr(math.Inf(-1))},
		{ID: "zero", ReadingStatus: "unread", VolumeNumSort: fPtr(0)},
		{ID: "neg", ReadingStatus: "unread", VolumeNumSort: fPtr(-1)},
		{ID: "frac", ReadingStatus: "unread", VolumeNumSort: fPtr(1.5)},
		{ID: "over", ReadingStatus: "unread", VolumeNumSort: fPtr(1_000_001)},
		{ID: "cap", ReadingStatus: "unread", VolumeNumSort: fPtr(1_000_000)},
	}, false)
	if sr.OwnedCount != 10 || sr.WishlistCount != 1 || sr.MaxVolume != 1_000_000 {
		t.Fatalf("unexpected series counts: owned=%d wish=%d max=%d", sr.OwnedCount, sr.WishlistCount, sr.MaxVolume)
	}
	if len(sr.MissingVolumes) != 0 {
		t.Fatalf("expected MissingVolumes capped empty when upper>500, got %v", sr.MissingVolumes)
	}
	srCap := Series{ExpectedTotal: &exp501}
	computeSeriesMetrics(&srCap, []Item{
		{ID: "1", ReadingStatus: "unread", VolumeNumSort: fPtr(1)},
		{ID: "2", ReadingStatus: "wishlist", VolumeNumSort: fPtr(2)},
	}, false)
	if len(srCap.MissingVolumes) != 0 {
		t.Fatalf("expected ExpectedTotal=501 to suppress MissingVolumes, got %d", len(srCap.MissingVolumes))
	}
	srGap := Series{}
	computeSeriesMetrics(&srGap, []Item{
		{ID: "1", ReadingStatus: "unread", VolumeNumSort: fPtr(1)},
		{ID: "2", ReadingStatus: "wishlist", VolumeNumSort: fPtr(2)},
		{ID: "3", ReadingStatus: "read", VolumeNumSort: fPtr(3)},
	}, false)
	if len(srGap.MissingVolumes) != 1 || srGap.MissingVolumes[0] != 2 {
		t.Fatalf("wishlist volume must remain missing: %v", srGap.MissingVolumes)
	}

	// ConfirmScanCandidatesBatch atomic rollback on missing or cross-session candidate ID.
	sessA, err := st.CreateScanSession(ctx, "a.jpg", "image/jpeg", 100, 100, "", "model-r150")
	if err != nil {
		t.Fatalf("CreateScanSession A: %v", err)
	}
	sessA, err = st.SaveScanResults(ctx, sessA.ID, "reviewing", "", []ScanCandidateInput{
		{Title: "Cand A1"},
		{Title: "Cand A2"},
	})
	if err != nil {
		t.Fatalf("SaveScanResults A: %v", err)
	}
	sessB, err := st.CreateScanSession(ctx, "b.jpg", "image/jpeg", 100, 100, "", "model-r150")
	if err != nil {
		t.Fatalf("CreateScanSession B: %v", err)
	}
	sessB, err = st.SaveScanResults(ctx, sessB.ID, "reviewing", "", []ScanCandidateInput{{Title: "Cand B1"}})
	if err != nil {
		t.Fatalf("SaveScanResults B: %v", err)
	}
	if err := st.ConfirmScanCandidatesBatch(ctx, sessA.ID, []ScanCandidateConfirm{
		{CandidateID: sessA.Candidates[0].ID, ItemID: item.ID, Edited: ItemInput{Title: "Updated A1"}},
		{CandidateID: sessB.Candidates[0].ID, ItemID: item.ID, Edited: ItemInput{Title: "Cross-session B1"}},
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-session batch confirm err = %v, want ErrNotFound", err)
	}
	// First candidate must still be pending because transaction rolled back.
	candA1, err := st.GetScanCandidate(ctx, sessA.ID, sessA.Candidates[0].ID)
	if err != nil || candA1.Status != "pending" || candA1.ConfirmedItemID != "" {
		t.Fatalf("expected atomic rollback on candA1, got %+v err=%v", candA1, err)
	}

	// Valid batch confirm completes session; AddScanCandidate reopens completed session.
	if err := st.ConfirmScanCandidatesBatch(ctx, sessA.ID, []ScanCandidateConfirm{
		{CandidateID: sessA.Candidates[0].ID, ItemID: item.ID, Edited: ItemInput{Title: "OK A1"}},
		{CandidateID: sessA.Candidates[1].ID, ItemID: item.ID, Edited: ItemInput{Title: "OK A2"}},
	}); err != nil {
		t.Fatalf("valid batch confirm: %v", err)
	}
	sessACompleted, err := st.GetScanSession(ctx, sessA.ID)
	if err != nil || sessACompleted.Status != "completed" {
		t.Fatalf("expected completed session, got %+v err=%v", sessACompleted, err)
	}
	if _, err := st.AddScanCandidate(ctx, sessA.ID, ScanCandidateInput{Title: "Manual A3"}); err != nil {
		t.Fatalf("AddScanCandidate reopen: %v", err)
	}
	sessAReopened, err := st.GetScanSession(ctx, sessA.ID)
	if err != nil || sessAReopened.Status != "reviewing" {
		t.Fatalf("expected reopened reviewing session, got %+v err=%v", sessAReopened, err)
	}

	// Failed session remains failed after AddScanCandidate.
	sessF, err := st.CreateScanSession(ctx, "f.jpg", "image/jpeg", 100, 100, "", "model-r150")
	if err != nil {
		t.Fatalf("CreateScanSession F: %v", err)
	}
	if _, err := st.SaveScanResults(ctx, sessF.ID, "failed", "boom", nil); err != nil {
		t.Fatalf("SaveScanResults failed: %v", err)
	}
	if _, err := st.AddScanCandidate(ctx, sessF.ID, ScanCandidateInput{Title: "Manual F1"}); err != nil {
		t.Fatalf("AddScanCandidate failed session: %v", err)
	}
	sessFAfter, err := st.GetScanSession(ctx, sessF.ID)
	if err != nil || sessFAfter.Status != "failed" {
		t.Fatalf("expected failed session to remain failed, got %+v err=%v", sessFAfter, err)
	}

	// Concurrent Loan/Return/Stats/ListItems under -race.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 15; j++ {
				if (id+j)%2 == 0 {
					if _, err := st.LoanItem(ctx, item.ID, fmt.Sprintf("borrower-%d", id), "2027-02-01"); err != nil {
						t.Errorf("LoanItem: %v", err)
					}
				} else {
					if _, err := st.ReturnItem(ctx, item.ID); err != nil {
						t.Errorf("ReturnItem: %v", err)
					}
				}
				if _, err := st.GetStats(ctx); err != nil {
					t.Errorf("GetStats: %v", err)
				}
				if _, _, err := st.ListItems(ctx, ItemFilter{Limit: 10}); err != nil {
					t.Errorf("ListItems: %v", err)
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestDBHardenR150_BulkImportValidationAndDedupBoundariesRace(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	var nilStore *SQLiteStore
	if _, err := nilStore.BulkImportItems(ctx, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("nil BulkImportItems err = %v, want ErrInvalid", err)
	}

	st, err := Open(ctx, filepath.Join(t.TempDir(), "import-r150.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// Exceeding MaxBulkImportRows fails with ErrInvalid.
	tooMany := make([]ImportItemRow, MaxBulkImportRows+1)
	if _, err := st.BulkImportItems(ctx, tooMany); !errors.Is(err, ErrInvalid) {
		t.Fatalf("oversized BulkImportItems err = %v, want ErrInvalid", err)
	}

	// Valid ISBN-10/ISBN-13 test pair: 0-306-40615-2 <-> 978-0-306-40615-7.
	const isbn10A = "0-306-40615-2"
	const isbn13A = "978-0-306-40615-7"
	const isbn13B = "978-0-14-044913-6" // valid distinct ISBN-13

	// NormalizeAndValidateISBNs edges: reversed swap, invisible separators, mismatch, bad check digit.
	n10, n13, err := NormalizeAndValidateISBNs("978\u200b0\u00ad306\u201340615\u22127", "0\u00a0306-40615-2")
	if err != nil || n10 != "0306406152" || n13 != "9780306406157" {
		t.Fatalf("reversed+invisible ISBN norm = (%q, %q, %v)", n10, n13, err)
	}
	if _, _, err := NormalizeAndValidateISBNs(isbn10A, isbn13B); err == nil {
		t.Fatal("expected mismatched ISBN-10/ISBN-13 error")
	}
	if _, _, err := NormalizeAndValidateISBNs("0306406153", ""); err == nil {
		t.Fatal("expected invalid ISBN-10 check digit error")
	}
	if _, _, err := NormalizeAndValidateISBNs("", "9780306406158"); err == nil {
		t.Fatal("expected invalid ISBN-13 check digit error")
	}

	// validateImportCoverURL rejects unsafe URLs and accepts clean http/https URLs.
	for _, badURL := range []string{
		"ftp://example.invalid/cover.jpg",
		"https://user:pass@example.invalid/cover.jpg",
		"https:opaque/cover.jpg",
		`https://example.invalid\bad/cover.jpg`,
		"https://example%2ecom/cover.jpg",
		"https://example.invalid:/cover.jpg",
		"https://example.invalid:0/cover.jpg",
		"https://example.invalid:65536/cover.jpg",
		"https://example.invalid:080/cover.jpg",
		"https://example.invalid/a\nb.jpg",
		"https://example.invalid/" + string([]byte{0xff}),
		"https://example.invalid/" + strings.Repeat("a", 2048),
	} {
		if _, err := validateImportCoverURL(badURL); err == nil {
			t.Errorf("expected invalid cover URL %q", badURL)
		}
	}
	if got, err := validateImportCoverURL("  https://example.invalid:8443/cover.jpg  "); err != nil || got != "https://example.invalid:8443/cover.jpg" {
		t.Fatalf("valid cover URL = (%q, %v)", got, err)
	}

	// Pre-seed one item by ISBN-13 only; importing its ISBN-10 equivalent must be duplicate_skipped.
	if _, err := st.CreateItem(ctx, ItemInput{Title: "Existing Seed", ISBN13: isbn13A}); err != nil {
		t.Fatalf("CreateItem seed: %v", err)
	}

	batchRes, err := st.BulkImportItems(ctx, []ImportItemRow{
		{Line: 1, Input: ItemInput{ISBN10: isbn10A}}, // dup via derived ISBN-13
		{Line: 2, Input: ItemInput{Title: "Bad Loc", LocationID: "missing-loc"}},
		{Line: 3, Input: ItemInput{Title: "Bad Label", LabelIDs: []string{"missing-lbl"}}},
		{Line: 4, Input: ItemInput{Title: "Bad Cand", ScanCandidateID: "missing-cand"}},
		{Line: 5, Input: ItemInput{Title: "Bad URL", CoverSourceURL: "javascript:alert(1)"}},
		{Line: 6, Input: ItemInput{ISBN13: isbn13B}}, // blank title auto-filled with "ISBN <pref>"
		{Line: 7, Input: ItemInput{ISBN13: isbn13B}}, // intra-batch duplicate
	})
	if err != nil {
		t.Fatalf("BulkImportItems: %v", err)
	}
	if batchRes.Summary.Total != 7 || batchRes.Summary.Created != 1 || batchRes.Summary.DuplicateSkipped != 2 || batchRes.Summary.Invalid != 4 {
		t.Fatalf("unexpected BulkImportSummary: %+v results=%+v", batchRes.Summary, batchRes.Results)
	}
	if batchRes.Results[5].Title != "ISBN 9780140449136" {
		t.Fatalf("expected auto-filled ISBN title, got %q", batchRes.Results[5].Title)
	}

	// Concurrent -race BulkImportItems competing on the same fresh ISBN-13 creates exactly one item.
	const raceISBN = "978-0-201-63361-0"
	var wg sync.WaitGroup
	var mu sync.Mutex
	totalCreated := 0
	totalDup := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			r, err := st.BulkImportItems(ctx, []ImportItemRow{
				{Line: 1, Input: ItemInput{Title: fmt.Sprintf("Race-%d", id), ISBN13: raceISBN}},
			})
			if err != nil {
				t.Errorf("concurrent BulkImportItems %d: %v", id, err)
				return
			}
			mu.Lock()
			totalCreated += r.Summary.Created
			totalDup += r.Summary.DuplicateSkipped
			mu.Unlock()
		}(i)
	}
	wg.Wait()
	if totalCreated != 1 || totalDup != 7 {
		t.Fatalf("concurrent ISBN dedup: created=%d dup=%d, want 1/7", totalCreated, totalDup)
	}
}

func TestDBHardenR150_FirestoreOfflineHelpersAndNilSnapshotRace(t *testing.T) {
	t.Parallel()

	// Regression tests for nil-snapshot guards in locationsFromSnapshot and hydrateFromSnapshot.
	if locs := locationsFromSnapshot(nil); len(locs) != 0 {
		t.Fatalf("locationsFromSnapshot(nil) = %+v, want empty", locs)
	}
	items := hydrateFromSnapshot(nil, []fsItemDoc{{ID: "i1", Title: "Nil Snap Item", LocationID: "l1", LabelIDs: []string{"lb1"}}})
	if len(items) != 1 || items[0].ID != "i1" || items[0].LocationPath != "" || len(items[0].Labels) != 0 {
		t.Fatalf("hydrateFromSnapshot(nil, ...) = %+v", items)
	}

	// seriesSingleflightKey length-prefix isolation across ambiguous delimiters.
	k1 := seriesSingleflightKey("a:b", "c", "pub")
	k2 := seriesSingleflightKey("a", "b:c", "pub")
	k3 := seriesSingleflightKey("a\x00b", "c", "pub")
	k4 := seriesSingleflightKey("a", "b\x00c", "pub")
	if k1 == k2 || k3 == k4 || k1 == k3 {
		t.Fatalf("seriesSingleflightKey collision: k1=%q k2=%q k3=%q k4=%q", k1, k2, k3, k4)
	}

	// sanitizeCatalogCacheEntry drops non-shared cover paths, sanitizes lang, and clones pointers.
	if got := catalogCacheDocID("", "en"); got != "" {
		t.Fatalf("empty ISBN catalogCacheDocID = %q", got)
	}
	if got := catalogCacheDocID(strings.Repeat("9", maxCatalogCacheISBNLen+1), "en"); got != "" {
		t.Fatalf("oversized ISBN catalogCacheDocID = %q", got)
	}
	yr, pg := 2024, 320
	in := CatalogCacheEntry{
		ISBN13:         "978-0-306-40615-7",
		Language:       "../bad",
		CoverPath:      "private/local.jpg",
		CoverSourceURL: "https://example.invalid/x.jpg",
		PublishedYear:  &yr,
		PageCount:      &pg,
	}
	san, key := sanitizeCatalogCacheEntry(in)
	yr = 1999
	pg = 1
	if key != "9780306406157_any" || san.Language != "any" || san.CoverPath != "" || san.CoverSourceURL != "" {
		t.Fatalf("unexpected sanitized entry: key=%q entry=%+v", key, san)
	}
	if *san.PublishedYear != 2024 || *san.PageCount != 320 {
		t.Fatalf("sanitizeCatalogCacheEntry did not clone pointers: %+v", san)
	}

	// Quota, daily cap, session doc, and batch error mapping helpers.
	if v, err := parseQuotaSettingValue("q", "  "); err != nil || v != 0 {
		t.Fatalf("blank parseQuotaSettingValue = (%d, %v)", v, err)
	}
	if _, err := parseQuotaSettingValue("q", "-1"); err == nil {
		t.Fatal("negative quota value must fail")
	}
	if v, err := parseDailyCapValue("c", "2027-01-02", "2027-01-01", -5); err != nil || v != 0 {
		t.Fatalf("stale day daily cap must reset to 0: (%d, %v)", v, err)
	}
	if _, err := parseDailyCapValue("c", "2027-01-02", "2027-01-02", -1); err == nil {
		t.Fatal("active day negative daily cap must fail")
	}
	if err := mapBatchConfirmJobError(nil); err != nil {
		t.Fatalf("nil job err = %v", err)
	}
	if err := mapBatchConfirmJobError(status.Error(codes.NotFound, "gone")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("NotFound job err = %v", err)
	}
	ss := fsSessionDocToScanSession(fsScanSessionDoc{ID: "s1", TriageJSON: "{invalid", ProgressJSON: ` {"ok":true} `})
	if len(ss.Triage) != 0 || string(ss.Progress) != `{"ok":true}` || ss.ImageURL != "/api/scans/s1/image" {
		t.Fatalf("unexpected fsSessionDocToScanSession: %+v", ss)
	}

	// Tenant and doc key guards.
	for _, bad := range []string{"", ".", "..", "a/b", `a\b`, "a\x00b", string([]byte{0xff}), strings.Repeat("x", 257)} {
		if isValidFirestoreDocKey(bad) {
			t.Errorf("expected invalid doc key %q", bad)
		}
	}
	if !isValidTenantUID("user-r150|123") || isValidTenantUID("a..b") || isValidTenantUID("a@b") {
		t.Fatal("unexpected isValidTenantUID result")
	}

	// Concurrent -race calls to pure Firestore helpers.
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 40; j++ {
				_ = locationsFromSnapshot(nil)
				_ = hydrateFromSnapshot(nil, []fsItemDoc{{ID: fmt.Sprintf("i-%d-%d", id, j)}})
				_ = seriesSingleflightKey("u:1", "s", "p")
				_, _ = sanitizeCatalogCacheEntry(CatalogCacheEntry{ISBN13: "978-0-306-40615-7", Language: "fr", CoverPath: "shared:abc123def456.jpg"})
				_ = isValidFirestoreDocKey("ok-key")
				_ = isValidTenantUID("tenant-ok")
			}
		}(i)
	}
	wg.Wait()
}

package db

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"
)

func TestDBHardenR143_CoverURLInvalidUTF8Length12AndEdgePaths(t *testing.T) {
	t.Parallel()

	const itemID = "item r143/1"
	wantBase := "/api/items/" + url.PathEscape(itemID) + "/cover"

	cases := []struct {
		name      string
		itemID    string
		coverPath string
		want      string
	}{
		{
			name:      "empty_item_id",
			itemID:    "",
			coverPath: "shared:abcdef123456.jpg",
			want:      "",
		},
		{
			name:      "empty_cover_path",
			itemID:    itemID,
			coverPath: "",
			want:      "",
		},
		{
			name:      "len12_trailing_invalid_utf8_no_ext",
			itemID:    itemID,
			coverPath: "shared:" + strings.Repeat("a", 11) + "\x80",
			want:      wantBase + "?v=aaaaaaaaaaa",
		},
		{
			name:      "len12_trailing_invalid_utf8_with_ext",
			itemID:    itemID,
			coverPath: "shared:" + strings.Repeat("b", 11) + "\x80.jpg",
			want:      wantBase + "?v=bbbbbbbbbbb",
		},
		{
			name:      "len12_leading_invalid_utf8_no_panic",
			itemID:    itemID,
			coverPath: "shared:\x80" + strings.Repeat("c", 11),
			want:      wantBase + "?v=" + url.QueryEscape("\x80"+strings.Repeat("c", 11)),
		},
		{
			name:      "len12_all_continuation_bytes_no_dangling_v",
			itemID:    itemID,
			coverPath: "shared:" + strings.Repeat("\x80", 12),
			want:      wantBase,
		},
		{
			name:      "len14_all_continuation_bytes_no_dangling_v",
			itemID:    itemID,
			coverPath: "shared:" + strings.Repeat("\x80", 14),
			want:      wantBase,
		},
		{
			name:      "len13_split_multibyte_euro",
			itemID:    itemID,
			coverPath: "shared:" + strings.Repeat("d", 10) + "\u20ac.png",
			want:      wantBase + "?v=dddddddddd",
		},
		{
			name:      "backslash_traversal_normalized",
			itemID:    itemID,
			coverPath: `shared:..\..\abcd1234567890.png`,
			want:      wantBase + "?v=abcd12345678",
		},
		{
			name:      "dot_and_dotdot_return_base",
			itemID:    itemID,
			coverPath: "shared:.",
			want:      wantBase,
		},
		{
			name:      "local_non_shared_returns_base",
			itemID:    itemID,
			coverPath: "local/cover.jpg",
			want:      wantBase,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := CoverURLForItem(tc.itemID, tc.coverPath)
			if got != tc.want {
				t.Fatalf("CoverURLForItem(%q, %q) = %q, want %q", tc.itemID, tc.coverPath, got, tc.want)
			}
		})
	}
}

func TestDBHardenR143_ScanLifecycleFailedStatusAndCrossSessionIsolation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	sessA, err := st.CreateScanSession(ctx, "scan-a-r143.jpg", "image/jpeg", 800, 600, "", "model-r143")
	if err != nil {
		t.Fatalf("CreateScanSession A: %v", err)
	}
	sessB, err := st.CreateScanSession(ctx, "scan-b-r143.jpg", "image/jpeg", 800, 600, "", "model-r143")
	if err != nil {
		t.Fatalf("CreateScanSession B: %v", err)
	}

	candA, err := st.AddScanCandidate(ctx, sessA.ID, ScanCandidateInput{Title: "Alpha R143", ItemType: "book"})
	if err != nil {
		t.Fatalf("AddScanCandidate A: %v", err)
	}
	candB, err := st.AddScanCandidate(ctx, sessB.ID, ScanCandidateInput{Title: "Beta R143", ItemType: "book"})
	if err != nil {
		t.Fatalf("AddScanCandidate B: %v", err)
	}

	itemA, err := st.CreateItem(ctx, ItemInput{Title: "Item A R143", ItemType: "book"})
	if err != nil {
		t.Fatalf("CreateItem A: %v", err)
	}
	itemB, err := st.CreateItem(ctx, ItemInput{Title: "Item B R143", ItemType: "book"})
	if err != nil {
		t.Fatalf("CreateItem B: %v", err)
	}

	// Cross-session batch confirm must fail with ErrNotFound and leave candA pending.
	err = st.ConfirmScanCandidatesBatch(ctx, sessA.ID, []ScanCandidateConfirm{
		{CandidateID: candA.ID, ItemID: itemA.ID, Edited: ItemInput{Title: "Alpha Confirmed"}},
		{CandidateID: candB.ID, ItemID: itemB.ID, Edited: ItemInput{Title: "Beta Wrong Session"}},
	})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-session ConfirmScanCandidatesBatch err = %v, want ErrNotFound", err)
	}
	gotA, err := st.GetScanCandidate(ctx, sessA.ID, candA.ID)
	if err != nil || gotA.Status != "pending" {
		t.Fatalf("candA after rollback = (%+v, %v), want pending", gotA, err)
	}
	gotB, err := st.GetScanCandidate(ctx, sessB.ID, candB.ID)
	if err != nil || gotB.Status != "pending" {
		t.Fatalf("candB after cross-session attempt = (%+v, %v), want pending", gotB, err)
	}

	// SetScanCandidateStatus rejects invalid status and missing candidate.
	if err := st.SetScanCandidateStatus(ctx, sessA.ID, candA.ID, "confirmed"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid status err = %v, want ErrInvalid", err)
	}
	if err := st.SetScanCandidateStatus(ctx, sessA.ID, "missing-cand", "skipped"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing candidate err = %v, want ErrNotFound", err)
	}

	// Toggling skipped <-> pending transitions session status completed <-> reviewing.
	if err := st.SetScanCandidateStatus(ctx, sessA.ID, candA.ID, "skipped"); err != nil {
		t.Fatalf("skip candA: %v", err)
	}
	if s, err := st.GetScanSession(ctx, sessA.ID); err != nil || s.Status != "completed" {
		t.Fatalf("sessA after skip = (%+v, %v), want completed", s, err)
	}
	if err := st.SetScanCandidateStatus(ctx, sessA.ID, candA.ID, "pending"); err != nil {
		t.Fatalf("reopen candA: %v", err)
	}
	if s, err := st.GetScanSession(ctx, sessA.ID); err != nil || s.Status != "reviewing" {
		t.Fatalf("sessA after reopen = (%+v, %v), want reviewing", s, err)
	}

	// Failed session status must not be overwritten by candidate status changes.
	if _, err := st.SaveScanResults(ctx, sessB.ID, "failed", "simulated failure", nil); err != nil {
		t.Fatalf("SaveScanResults failed: %v", err)
	}
	if err := st.SetScanCandidateStatus(ctx, sessB.ID, candB.ID, "skipped"); err != nil {
		t.Fatalf("skip candB on failed session: %v", err)
	}
	if s, err := st.GetScanSession(ctx, sessB.ID); err != nil || s.Status != "failed" {
		t.Fatalf("sessB status = (%+v, %v), want failed preserved", s, err)
	}

	// DeleteScanSession returns stored image path once, then ErrNotFound.
	imgPath, err := st.DeleteScanSession(ctx, sessB.ID)
	if err != nil || imgPath != "scan-b-r143.jpg" {
		t.Fatalf("DeleteScanSession B = (%q, %v), want scan-b-r143.jpg", imgPath, err)
	}
	if _, err := st.DeleteScanSession(ctx, sessB.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("repeat DeleteScanSession B err = %v, want ErrNotFound", err)
	}
}

func TestDBHardenR143_FetchLabelsBulkImportISBNAndConcurrentRace(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// Empty fetchLabelsForItems returns empty non-nil map.
	emptyLabels, err := st.fetchLabelsForItems(ctx, nil)
	if err != nil || len(emptyLabels) != 0 {
		t.Fatalf("fetchLabelsForItems(nil) = (%v, %v)", emptyLabels, err)
	}

	lbZ, err := st.CreateLabel(ctx, "Zeta", "#111111")
	if err != nil {
		t.Fatalf("CreateLabel Z: %v", err)
	}
	lbA, err := st.CreateLabel(ctx, "alpha", "#222222")
	if err != nil {
		t.Fatalf("CreateLabel A: %v", err)
	}

	owned, err := st.CreateItem(ctx, ItemInput{
		Title:         "Owned R143",
		ItemType:      "book",
		ReadingStatus: "unread",
		ISBN10:        "9780306406157", // intentionally reversed 13-digit in isbn10 field
		LabelIDs:      []string{lbZ.ID, lbA.ID},
	})
	if err != nil {
		t.Fatalf("CreateItem owned: %v", err)
	}
	if _, err := st.CreateItem(ctx, ItemInput{
		Title:         "Wishlist R143",
		ItemType:      "book",
		ReadingStatus: "wishlist",
		ISBN13:        "9780140449136",
	}); err != nil {
		t.Fatalf("CreateItem wishlist: %v", err)
	}

	// fetchLabelsForItems returns case-insensitively sorted labels.
	labelsMap, err := st.fetchLabelsForItems(ctx, []string{owned.ID, "nonexistent-id"})
	if err != nil {
		t.Fatalf("fetchLabelsForItems: %v", err)
	}
	gotLabels := labelsMap[owned.ID]
	if len(gotLabels) != 2 || gotLabels[0].ID != lbA.ID || gotLabels[1].ID != lbZ.ID {
		t.Fatalf("fetchLabelsForItems order = %+v, want [alpha, Zeta]", gotLabels)
	}

	// ListItemSignatures excludes wishlist items.
	sigs, err := st.ListItemSignatures(ctx)
	if err != nil {
		t.Fatalf("ListItemSignatures: %v", err)
	}
	if len(sigs) != 1 || sigs[0].Title != "Owned R143" {
		t.Fatalf("ListItemSignatures = %+v, want only Owned R143", sigs)
	}

	// swapISBNFieldsIfReversed & duplicate detection via BulkImportItems.
	n10, n13 := swapISBNFieldsIfReversed("9780306406157", "0306406152")
	if n10 != "0306406152" || n13 != "9780306406157" {
		t.Fatalf("swapISBNFieldsIfReversed = (%q, %q)", n10, n13)
	}
	res, err := st.BulkImportItems(ctx, []ImportItemRow{
		{Line: 1, Input: ItemInput{Title: "Dup Existing", ISBN13: "9780306406157"}},
		{Line: 2, Input: ItemInput{Title: "Bad Loc", LocationID: "no-such-loc"}},
		{Line: 3, Input: ItemInput{Title: "Bad Label", LabelIDs: []string{"no-such-label"}}},
		{Line: 4, Input: ItemInput{Title: "Dup Wishlist 10", ISBN10: "0140449132"}},
		{Line: 5, Input: ItemInput{Title: "Fresh Import", ISBN10: "0451524934"}},
		{Line: 6, Input: ItemInput{Title: "Dup Batch 13", ISBN13: "9780451524935"}},
	})
	if err != nil {
		t.Fatalf("BulkImportItems: %v", err)
	}
	if res.Summary.Created != 1 || res.Summary.DuplicateSkipped != 3 || res.Summary.Invalid != 2 {
		t.Fatalf("BulkImportItems summary = %+v, want created=1 dup=3 invalid=2", res.Summary)
	}

	// Concurrent -race stress across reads, label fetches, signatures, and CoverURLForItem.
	var wg sync.WaitGroup
	errCh := make(chan error, 16)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				if _, err := st.fetchLabelsForItems(ctx, []string{owned.ID}); err != nil {
					errCh <- fmt.Errorf("fetchLabelsForItems g=%d i=%d: %w", id, i, err)
					return
				}
				if _, err := st.ListItemSignatures(ctx); err != nil {
					errCh <- fmt.Errorf("ListItemSignatures g=%d i=%d: %w", id, i, err)
					return
				}
				u := CoverURLForItem("id-r143", "shared:"+strings.Repeat("x", 11)+"\x80")
				if u != "/api/items/id-r143/cover?v=xxxxxxxxxxx" {
					errCh <- fmt.Errorf("unexpected CoverURLForItem: %q", u)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}

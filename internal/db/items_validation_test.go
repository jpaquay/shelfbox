package db

import (
	"context"
	"errors"
	"testing"
)

func TestItemCRUDValidationEdgeCases(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	// 1. CreateItem title validation
	for _, badTitle := range []string{"", "   ", "\t\r\n"} {
		_, err := st.CreateItem(ctx, ItemInput{Title: badTitle})
		if !errors.Is(err, ErrInvalid) {
			t.Fatalf("CreateItem(%q) expected ErrInvalid, got %v", badTitle, err)
		}
	}

	// 2. Normalization on Create: rating clamp, item_type fallback, reading_status fallback, ISBN clean
	item, err := st.CreateItem(ctx, ItemInput{
		Title:         "Validation Test Item",
		Rating:        -5,               // should clamp to 0
		ItemType:      "unknown_type",   // should normalize to "book"
		ReadingStatus: "invalid_status", // should normalize to "unread"
		ISBN10:        "2-01-210146-x",  // should clean to "201210146X"
		ISBN13:        "978-201-2101463",
		VolumeNumber:  "Tome 12",
	})
	if err != nil {
		t.Fatalf("CreateItem valid input failed: %v", err)
	}
	if item.Rating != 0 {
		t.Errorf("Rating = %d, want 0 (clamped from -5)", item.Rating)
	}
	if item.ItemType != "book" {
		t.Errorf("ItemType = %q, want 'book' (fallback from unknown)", item.ItemType)
	}
	if item.ReadingStatus != "unread" {
		t.Errorf("ReadingStatus = %q, want 'unread' (fallback from unknown)", item.ReadingStatus)
	}
	if item.ISBN10 != "201210146X" {
		t.Errorf("ISBN10 = %q, want '201210146X' (cleaned and uppercase X)", item.ISBN10)
	}
	if item.ISBN13 != "9782012101463" {
		t.Errorf("ISBN13 = %q, want '9782012101463' (stripped hyphens)", item.ISBN13)
	}
	if item.VolumeNumSort == nil || *item.VolumeNumSort != 12.0 {
		t.Errorf("VolumeNumSort = %v, want 12.0", item.VolumeNumSort)
	}

	// 3. Rating upper clamp (rating > 5 clamps to 5)
	itemHighRating, err := st.CreateItem(ctx, ItemInput{
		Title:  "High Rating Item",
		Rating: 99,
	})
	if err != nil {
		t.Fatalf("CreateItem high rating: %v", err)
	}
	if itemHighRating.Rating != 5 {
		t.Errorf("Rating = %d, want 5 (clamped from 99)", itemHighRating.Rating)
	}

	// 4. UpdateItem edge cases: empty title rejected, non-existent ID -> ErrNotFound
	for _, badTitle := range []string{"", "   ", "\n"} {
		_, err := st.UpdateItem(ctx, item.ID, ItemInput{Title: badTitle})
		if !errors.Is(err, ErrInvalid) {
			t.Fatalf("UpdateItem with bad title %q expected ErrInvalid, got %v", badTitle, err)
		}
	}
	_, err = st.UpdateItem(ctx, "non-existent-uuid-12345", ItemInput{Title: "Valid Title"})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpdateItem non-existent ID expected ErrNotFound, got %v", err)
	}

	// 5. UpdateItem rating clamping and normalizations
	updated, err := st.UpdateItem(ctx, item.ID, ItemInput{
		Title:         "Validation Test Item Updated",
		Rating:        10,
		ItemType:      "manga",
		ReadingStatus: "reading",
	})
	if err != nil {
		t.Fatalf("UpdateItem failed: %v", err)
	}
	if updated.Rating != 5 {
		t.Errorf("Updated Rating = %d, want 5", updated.Rating)
	}
	if updated.ItemType != "manga" {
		t.Errorf("Updated ItemType = %q, want 'manga'", updated.ItemType)
	}
	if updated.ReadingStatus != "reading" {
		t.Errorf("Updated ReadingStatus = %q, want 'reading'", updated.ReadingStatus)
	}

	// 6. DeleteItem edge cases
	if err := st.DeleteItem(ctx, "non-existent-uuid-12345"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DeleteItem non-existent expected ErrNotFound, got %v", err)
	}
	if err := st.DeleteItem(ctx, itemHighRating.ID); err != nil {
		t.Fatalf("DeleteItem existing item: %v", err)
	}
	// Second delete on same ID must return ErrNotFound
	if err := st.DeleteItem(ctx, itemHighRating.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DeleteItem already deleted item expected ErrNotFound, got %v", err)
	}

	// 7. Loan and Return validation edge cases
	for _, badLoan := range []string{"", "   ", "\t"} {
		_, err := st.LoanItem(ctx, item.ID, badLoan, "2027-01-01")
		if !errors.Is(err, ErrInvalid) {
			t.Fatalf("LoanItem(%q) expected ErrInvalid, got %v", badLoan, err)
		}
	}
	_, err = st.LoanItem(ctx, "non-existent-id", "Alice", "2027-01-01")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("LoanItem non-existent expected ErrNotFound, got %v", err)
	}
	_, err = st.ReturnItem(ctx, "non-existent-id")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("ReturnItem non-existent expected ErrNotFound, got %v", err)
	}

	// Valid loan then return
	loaned, err := st.LoanItem(ctx, item.ID, "Alice", "2027-01-01")
	if err != nil {
		t.Fatalf("LoanItem valid: %v", err)
	}
	if loaned.LoanedTo != "Alice" {
		t.Errorf("LoanedTo = %q, want 'Alice'", loaned.LoanedTo)
	}
	returned, err := st.ReturnItem(ctx, item.ID)
	if err != nil {
		t.Fatalf("ReturnItem valid: %v", err)
	}
	if returned.LoanedTo != "" {
		t.Errorf("returned.LoanedTo = %q, want empty", returned.LoanedTo)
	}
	// Idempotent return on already returned item succeeds
	reReturned, err := st.ReturnItem(ctx, item.ID)
	if err != nil {
		t.Fatalf("ReturnItem idempotent: %v", err)
	}
	if reReturned.LoanedTo != "" {
		t.Errorf("reReturned.LoanedTo = %q, want empty", reReturned.LoanedTo)
	}

	// 8. SetItemCover and SetItemEnrichment non-existent ID
	if err := st.SetItemCover(ctx, "non-existent-id", "covers/x.jpg", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SetItemCover non-existent expected ErrNotFound, got %v", err)
	}
	if err := st.SetItemEnrichment(ctx, "non-existent-id", "", "", "", "", "", "", nil, nil, "done", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SetItemEnrichment non-existent expected ErrNotFound, got %v", err)
	}
}

func TestParseVolumeSortMatrix(t *testing.T) {
	tests := []struct {
		input   string
		wantNil bool
		wantVal float64
	}{
		{"1", false, 1.0},
		{" 14 ", false, 14.0},
		{"1.5", false, 1.5},
		{"2.25", false, 2.25},
		{"Tome 5", false, 5.0},
		{"Vol. 42", false, 42.0},
		{"Volume 100", false, 100.0},
		// Multi-volume / ranges: must return nil
		{"1-2", true, 0},
		{"1–3", true, 0},
		{"1/2", true, 0},
		{"Vol 1 & 2", true, 0},
		{"1 and 3", true, 0},
		// Special issues and omnibuses: must return nil
		{"HS", true, 0},
		{"HS 1", true, 0},
		{"Hors-série 2", true, 0},
		{"Spécial", true, 0},
		{"Special 4", true, 0},
		{"Intégrale 1", true, 0},
		{"Integrale 2", true, 0},
		{"Omnibus 1", true, 0},
		{"Coffret 3", true, 0},
		// Empty and non-numeric
		{"", true, 0},
		{"   ", true, 0},
		{"NonNumeric", true, 0},
		{"NaN", true, 0},
		{"Inf", true, 0},
	}

	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			got := parseVolumeSort(tc.input)
			if tc.wantNil {
				if got != nil {
					t.Fatalf("parseVolumeSort(%q) = %v, want nil", tc.input, *got)
				}
			} else {
				if got == nil {
					t.Fatalf("parseVolumeSort(%q) = nil, want %f", tc.input, tc.wantVal)
				}
				if *got != tc.wantVal {
					t.Fatalf("parseVolumeSort(%q) = %f, want %f", tc.input, *got, tc.wantVal)
				}
			}
		})
	}
}

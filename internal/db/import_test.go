package db

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestNormalizeAndValidateISBNs(t *testing.T) {
	tests := []struct {
		name    string
		in10    string
		in13    string
		want10  string
		want13  string
		wantErr bool
	}{
		{name: "both empty", want10: "", want13: ""},
		{name: "valid isbn13 with hyphens", in13: "978-0-306-40615-7", want13: "9780306406157"},
		{name: "valid isbn13 with spaces and en-dash", in13: "978 0\u2013306\u201440615 7", want13: "9780306406157"},
		{name: "valid isbn10 derives isbn13", in10: "0-306-40615-2", want10: "0306406152", want13: "9780306406157"},
		{name: "valid isbn10 with lowercase x check digit", in10: "0-8044-2957-x", want10: "080442957X", want13: "9780804429573"},
		{name: "swapped isbn13 in isbn10 field", in10: "9782877642460", want13: "9782877642460"},
		{name: "swapped isbn10 in isbn13 field", in13: "0306406152", want10: "0306406152", want13: "9780306406157"},
		{name: "matching pair", in10: "0306406152", in13: "9780306406157", want10: "0306406152", want13: "9780306406157"},
		{name: "mismatched pair", in10: "0306406152", in13: "9782877642460", wantErr: true},
		{name: "bad isbn10 check digit", in10: "0306406153", wantErr: true},
		{name: "bad isbn13 check digit", in13: "9780306406158", wantErr: true},
		{name: "non-978/979 ean13 rejected", in13: "4006381333931", wantErr: true},
		{name: "too short", in13: "12345", wantErr: true},
		{name: "invalid letters", in13: "978030640615A", wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got10, got13, err := NormalizeAndValidateISBNs(tc.in10, tc.in13)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got isbn10=%q isbn13=%q", got10, got13)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got10 != tc.want10 || got13 != tc.want13 {
				t.Fatalf("got (%q, %q), want (%q, %q)", got10, got13, tc.want10, tc.want13)
			}
		})
	}
}

func TestSQLiteBulkImportIdempotencyAndErrors(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(dir, "shelfbox.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// Seed one existing item with a hyphenated ISBN-13 to ensure existing duplicates are caught.
	existing, err := st.CreateItem(ctx, ItemInput{
		Title:  "Lanfeust de Troy #1",
		ISBN13: "978-2-87764-246-0",
	})
	if err != nil {
		t.Fatalf("seed CreateItem: %v", err)
	}

	rows := []ImportItemRow{
		{Line: 2, Input: ItemInput{Title: "Existing Dup", ISBN13: "9782877642460"}},
		{Line: 3, Input: ItemInput{Title: "New Book A", ISBN10: "0-306-40615-2", SeriesName: "Physics", VolumeNumber: "1"}},
		{Line: 4, Input: ItemInput{Title: "In-batch cross-format dup", ISBN13: "978-0-306-40615-7"}},
		{Line: 5, Input: ItemInput{ISBN13: "978-0-201-63361-0"}}, // ISBN-only allowed
		{Line: 6, Input: ItemInput{Title: "Title Only Book"}},    // Title-only allowed
		{Line: 7, Input: ItemInput{ISBN13: "978-0-306-40615-9"}}, // bad check digit
		{Line: 8, Input: ItemInput{}},                            // empty row
	}

	res, err := st.BulkImportItems(ctx, rows)
	if err != nil {
		t.Fatalf("BulkImportItems: %v", err)
	}
	if res.Summary.Total != 7 || res.Summary.Created != 3 || res.Summary.DuplicateSkipped != 2 || res.Summary.Invalid != 2 {
		t.Fatalf("unexpected summary: %+v results=%+v", res.Summary, res.Results)
	}
	if res.Results[0].Status != ImportStatusDuplicateSkipped || res.Results[0].ItemID != existing.ID {
		t.Fatalf("row line 2 expected duplicate of %s, got %+v", existing.ID, res.Results[0])
	}
	if res.Results[1].Status != ImportStatusCreated || res.Results[1].ISBN != "9780306406157" {
		t.Fatalf("row line 3 unexpected: %+v", res.Results[1])
	}
	if res.Results[2].Status != ImportStatusDuplicateSkipped || res.Results[2].Line != 4 {
		t.Fatalf("row line 4 expected in-batch dup, got %+v", res.Results[2])
	}
	if res.Results[3].Status != ImportStatusCreated || res.Results[3].Title != "ISBN 9780201633610" {
		t.Fatalf("row line 5 unexpected: %+v", res.Results[3])
	}
	if res.Results[5].Status != ImportStatusInvalid || res.Results[5].Reason != "invalid ISBN-13" {
		t.Fatalf("row line 7 unexpected: %+v", res.Results[5])
	}
	if res.Results[6].Status != ImportStatusInvalid || res.Results[6].Reason != "isbn or title is required" {
		t.Fatalf("row line 8 unexpected: %+v", res.Results[6])
	}

	// Retry the exact same ISBN rows: every valid ISBN row must be duplicate_skipped.
	retryRes, err := st.BulkImportItems(ctx, []ImportItemRow{
		{Line: 1, Input: ItemInput{Title: "Retry A", ISBN13: "9780306406157"}},
		{Line: 2, Input: ItemInput{Title: "Retry B", ISBN10: "0201633612"}},
	})
	if err != nil {
		t.Fatalf("retry BulkImportItems: %v", err)
	}
	if retryRes.Summary.Created != 0 || retryRes.Summary.DuplicateSkipped != 2 || retryRes.Summary.Invalid != 0 {
		t.Fatalf("expected all retries skipped, got %+v", retryRes)
	}

	// Oversized batch (> MaxBulkImportRows) returns ErrInvalid.
	tooMany := make([]ImportItemRow, MaxBulkImportRows+1)
	for i := range tooMany {
		tooMany[i] = ImportItemRow{Line: i + 1, Input: ItemInput{Title: fmt.Sprintf("Book %d", i)}}
	}
	if _, err := st.BulkImportItems(ctx, tooMany); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for oversized batch, got %v", err)
	}

	// Empty batch returns zero summary.
	emptyRes, err := st.BulkImportItems(ctx, nil)
	if err != nil || emptyRes.Summary.Total != 0 {
		t.Fatalf("unexpected empty result: %+v err=%v", emptyRes, err)
	}
}

func TestFirestoreBulkImportIdempotencyAndConcurrency(t *testing.T) {
	var mu sync.Mutex
	docs := map[string]fsItemDoc{
		"existing-1": {ID: "existing-1", Title: "Existing", ISBN13: "9782877642460"},
	}

	fsStore := &FirestoreStore{
		cache: make(map[string]*fsUserSnapshot),
		snapshotLoader: func(_ context.Context, _ string) (*fsUserSnapshot, error) {
			mu.Lock()
			defer mu.Unlock()
			items := make([]fsItemDoc, 0, len(docs))
			for _, d := range docs {
				items = append(items, d)
			}
			return &fsUserSnapshot{items: items, fetchedAt: time.Now()}, nil
		},
		bulkImportWriter: func(_ context.Context, _ string, doc fsItemDoc) error {
			mu.Lock()
			defer mu.Unlock()
			if _, exists := docs[doc.ID]; exists {
				return ErrConflict
			}
			docs[doc.ID] = doc
			return nil
		},
	}

	// Unauthorized & invalid UID guards
	if _, err := fsStore.BulkImportItems(context.Background(), []ImportItemRow{{Line: 1, Input: ItemInput{Title: "X"}}}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized, got %v", err)
	}
	if _, err := fsStore.BulkImportItems(WithUserID(context.Background(), "../bad"), []ImportItemRow{{Line: 1, Input: ItemInput{Title: "X"}}}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for bad UID, got %v", err)
	}

	tooMany := make([]ImportItemRow, MaxBulkImportRows+1)
	ctx := WithUserID(context.Background(), "user-imp-1")
	if _, err := fsStore.BulkImportItems(ctx, tooMany); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for oversized firestore batch, got %v", err)
	}

	batch := []ImportItemRow{
		{Line: 1, Input: ItemInput{Title: "Dup Existing", ISBN13: "978-2-87764-246-0"}},
		{Line: 2, Input: ItemInput{Title: "Design Patterns", ISBN10: "0-201-63361-2"}},
		{Line: 3, Input: ItemInput{Title: "Cross-format Dup", ISBN13: "9780201633610"}},
		{Line: 4, Input: ItemInput{ISBN13: "978-0-306-40615-9"}}, // invalid check digit
		{Line: 5, Input: ItemInput{ISBN13: "978-0-306-40615-7"}}, // valid ISBN-only
	}

	res, err := fsStore.BulkImportItems(ctx, batch)
	if err != nil {
		t.Fatalf("BulkImportItems: %v", err)
	}
	if res.Summary.Created != 2 || res.Summary.DuplicateSkipped != 2 || res.Summary.Invalid != 1 {
		t.Fatalf("unexpected firestore summary: %+v results=%+v", res.Summary, res.Results)
	}
	if res.Results[1].ItemID != "isbn-9780201633610" {
		t.Fatalf("expected deterministic doc ID isbn-9780201633610, got %+v", res.Results[1])
	}

	// Retry exact same batch: must skip all 4 valid rows and keep 1 invalid.
	retry, err := fsStore.BulkImportItems(ctx, batch)
	if err != nil {
		t.Fatalf("retry BulkImportItems: %v", err)
	}
	if retry.Summary.Created != 0 || retry.Summary.DuplicateSkipped != 4 || retry.Summary.Invalid != 1 {
		t.Fatalf("unexpected firestore retry summary: %+v results=%+v", retry.Summary, retry.Results)
	}

	// Concurrent imports of the same ISBN must result in exactly 1 created and N-1 duplicate_skipped.
	var wg sync.WaitGroup
	var createdTotal, skippedTotal int
	var countMu sync.Mutex
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := fsStore.BulkImportItems(ctx, []ImportItemRow{
				{Line: 1, Input: ItemInput{ISBN13: "978-0-13-468599-1", Title: "Effective Java"}},
			})
			if err != nil {
				t.Errorf("concurrent BulkImportItems err: %v", err)
				return
			}
			countMu.Lock()
			createdTotal += r.Summary.Created
			skippedTotal += r.Summary.DuplicateSkipped
			countMu.Unlock()
		}()
	}
	wg.Wait()
	if createdTotal != 1 || skippedTotal != 5 {
		t.Fatalf("expected 1 created and 5 skipped under race, got created=%d skipped=%d", createdTotal, skippedTotal)
	}
}

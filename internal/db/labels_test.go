package db

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
)

func TestLabelsCRUDLifecycle(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	// Empty store
	initial, err := st.ListLabels(ctx)
	if err != nil {
		t.Fatalf("ListLabels on empty store: %v", err)
	}
	if len(initial) != 0 {
		t.Fatalf("expected 0 labels initially, got %d", len(initial))
	}

	// Create with trimming and uppercase hex color normalization
	lbSciFi, err := st.CreateLabel(ctx, "  Sci-Fi  ", "  #1A2B3C  ")
	if err != nil {
		t.Fatalf("CreateLabel sci-fi: %v", err)
	}
	if lbSciFi.ID == "" {
		t.Fatal("expected non-empty label ID")
	}
	if lbSciFi.Name != "Sci-Fi" {
		t.Errorf("Name = %q, want %q", lbSciFi.Name, "Sci-Fi")
	}
	if lbSciFi.Color != "#1a2b3c" {
		t.Errorf("Color = %q, want %q", lbSciFi.Color, "#1a2b3c")
	}
	if lbSciFi.ItemCount != 0 {
		t.Errorf("ItemCount = %d, want 0", lbSciFi.ItemCount)
	}
	if lbSciFi.CreatedAt == "" {
		t.Error("expected non-empty CreatedAt")
	}

	// Create with invalid color falls back to default #4f6d7a
	lbAlpha, err := st.CreateLabel(ctx, "alpha", "not-a-color")
	if err != nil {
		t.Fatalf("CreateLabel alpha: %v", err)
	}
	if lbAlpha.Color != "#4f6d7a" {
		t.Errorf("invalid color normalized to %q, want %q", lbAlpha.Color, "#4f6d7a")
	}

	lbBeta, err := st.CreateLabel(ctx, "Beta", "")
	if err != nil {
		t.Fatalf("CreateLabel beta: %v", err)
	}

	// GetLabel returns created label
	got, err := st.GetLabel(ctx, lbSciFi.ID)
	if err != nil {
		t.Fatalf("GetLabel: %v", err)
	}
	if got.ID != lbSciFi.ID || got.Name != "Sci-Fi" || got.Color != "#1a2b3c" {
		t.Fatalf("GetLabel mismatch: %+v", got)
	}

	// ListLabels sorted case-insensitively ascending
	list, err := st.ListLabels(ctx)
	if err != nil {
		t.Fatalf("ListLabels: %v", err)
	}
	if len(list) != 3 {
		t.Fatalf("expected 3 labels, got %d", len(list))
	}
	wantOrder := []string{"alpha", "Beta", "Sci-Fi"}
	for i, want := range wantOrder {
		if list[i].Name != want {
			t.Errorf("list[%d].Name = %q, want %q", i, list[i].Name, want)
		}
	}

	// UpdateLabel: trim name, normalize color
	updated, err := st.UpdateLabel(ctx, lbBeta.ID, "  Gamma  ", "#AABBCC")
	if err != nil {
		t.Fatalf("UpdateLabel: %v", err)
	}
	if updated.Name != "Gamma" || updated.Color != "#aabbcc" {
		t.Errorf("UpdateLabel got name=%q color=%q, want Gamma/#aabbcc", updated.Name, updated.Color)
	}

	// UpdateLabel: changing only case of own name succeeds (no self-conflict)
	recased, err := st.UpdateLabel(ctx, lbAlpha.ID, "ALPHA", "bad")
	if err != nil {
		t.Fatalf("UpdateLabel recase self: %v", err)
	}
	if recased.Name != "ALPHA" || recased.Color != "#4f6d7a" {
		t.Errorf("UpdateLabel recase got name=%q color=%q, want ALPHA/#4f6d7a", recased.Name, recased.Color)
	}

	// DeleteLabel removes the label
	if err := st.DeleteLabel(ctx, lbBeta.ID); err != nil {
		t.Fatalf("DeleteLabel: %v", err)
	}
	if _, err := st.GetLabel(ctx, lbBeta.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetLabel after delete expected ErrNotFound, got %v", err)
	}
	// Double delete returns ErrNotFound
	if err := st.DeleteLabel(ctx, lbBeta.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second DeleteLabel expected ErrNotFound, got %v", err)
	}
}

func TestLabelsValidationAndConflicts(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	// Empty / whitespace names rejected on CreateLabel
	for _, bad := range []string{"", "   ", "\t\n"} {
		if _, err := st.CreateLabel(ctx, bad, "#112233"); !errors.Is(err, ErrInvalid) {
			t.Errorf("CreateLabel(%q) expected ErrInvalid, got %v", bad, err)
		}
	}

	// Missing/empty ID on GetLabel, DeleteLabel, and UpdateLabel
	for _, badID := range []string{"", "missing-label-id"} {
		if _, err := st.GetLabel(ctx, badID); !errors.Is(err, ErrNotFound) {
			t.Errorf("GetLabel(%q) expected ErrNotFound, got %v", badID, err)
		}
		if err := st.DeleteLabel(ctx, badID); !errors.Is(err, ErrNotFound) {
			t.Errorf("DeleteLabel(%q) expected ErrNotFound, got %v", badID, err)
		}
		if _, err := st.UpdateLabel(ctx, badID, "Renamed", "#000000"); !errors.Is(err, ErrNotFound) {
			t.Errorf("UpdateLabel(%q) expected ErrNotFound, got %v", badID, err)
		}
	}

	lb1, err := st.CreateLabel(ctx, "Favorites", "#ff0000")
	if err != nil {
		t.Fatalf("CreateLabel lb1: %v", err)
	}
	lb2, err := st.CreateLabel(ctx, "Classics", "#00ff00")
	if err != nil {
		t.Fatalf("CreateLabel lb2: %v", err)
	}

	// Duplicate name (exact and case-insensitive) returns ErrConflict
	for _, dup := range []string{"Favorites", "favorites", "  FAVORITES  "} {
		if _, err := st.CreateLabel(ctx, dup, "#123456"); !errors.Is(err, ErrConflict) {
			t.Errorf("CreateLabel duplicate(%q) expected ErrConflict, got %v", dup, err)
		}
	}

	// UpdateLabel with empty/whitespace name returns ErrInvalid
	for _, bad := range []string{"", "   ", "\r\n"} {
		if _, err := st.UpdateLabel(ctx, lb1.ID, bad, "#123456"); !errors.Is(err, ErrInvalid) {
			t.Errorf("UpdateLabel(%q) expected ErrInvalid, got %v", bad, err)
		}
	}

	// UpdateLabel renaming to another label's name (case-insensitive) returns ErrConflict
	if _, err := st.UpdateLabel(ctx, lb2.ID, "favorites", "#123456"); !errors.Is(err, ErrConflict) {
		t.Fatalf("UpdateLabel conflict expected ErrConflict, got %v", err)
	}
}

func TestLabelsItemRelationsAndCascadeDelete(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	lb1, err := st.CreateLabel(ctx, "Graphic", "#111111")
	if err != nil {
		t.Fatalf("CreateLabel lb1: %v", err)
	}
	lb2, err := st.CreateLabel(ctx, "Award", "#222222")
	if err != nil {
		t.Fatalf("CreateLabel lb2: %v", err)
	}

	it1, err := st.CreateItem(ctx, ItemInput{
		Title:    "Dune",
		LabelIDs: []string{lb1.ID, lb2.ID},
	})
	if err != nil {
		t.Fatalf("CreateItem it1: %v", err)
	}
	it2, err := st.CreateItem(ctx, ItemInput{
		Title:    "Foundation",
		LabelIDs: []string{lb1.ID},
	})
	if err != nil {
		t.Fatalf("CreateItem it2: %v", err)
	}

	got1, err := st.GetLabel(ctx, lb1.ID)
	if err != nil {
		t.Fatalf("GetLabel lb1: %v", err)
	}
	if got1.ItemCount != 2 {
		t.Errorf("lb1.ItemCount = %d, want 2", got1.ItemCount)
	}
	got2, err := st.GetLabel(ctx, lb2.ID)
	if err != nil {
		t.Fatalf("GetLabel lb2: %v", err)
	}
	if got2.ItemCount != 1 {
		t.Errorf("lb2.ItemCount = %d, want 1", got2.ItemCount)
	}

	// Delete lb1: associations cascade away, items survive with remaining labels
	if err := st.DeleteLabel(ctx, lb1.ID); err != nil {
		t.Fatalf("DeleteLabel lb1: %v", err)
	}

	afterIt1, err := st.GetItem(ctx, it1.ID)
	if err != nil {
		t.Fatalf("GetItem it1 after label delete: %v", err)
	}
	if len(afterIt1.Labels) != 1 || afterIt1.Labels[0].ID != lb2.ID {
		t.Fatalf("it1.Labels = %+v, want only lb2", afterIt1.Labels)
	}

	afterIt2, err := st.GetItem(ctx, it2.ID)
	if err != nil {
		t.Fatalf("GetItem it2 after label delete: %v", err)
	}
	if len(afterIt2.Labels) != 0 {
		t.Fatalf("it2.Labels = %+v, want empty", afterIt2.Labels)
	}

	items, total, err := st.ListItems(ctx, ItemFilter{LabelID: lb1.ID})
	if err != nil {
		t.Fatalf("ListItems deleted label: %v", err)
	}
	if total != 0 || len(items) != 0 {
		t.Fatalf("expected 0 items for deleted label, got total=%d len=%d", total, len(items))
	}

	// Deleting an item decrements attached label counts
	if err := st.DeleteItem(ctx, it1.ID); err != nil {
		t.Fatalf("DeleteItem it1: %v", err)
	}
	afterLb2, err := st.GetLabel(ctx, lb2.ID)
	if err != nil {
		t.Fatalf("GetLabel lb2 after item delete: %v", err)
	}
	if afterLb2.ItemCount != 0 {
		t.Errorf("lb2.ItemCount = %d, want 0 after item delete", afterLb2.ItemCount)
	}
}

func TestNormalizeHexColor(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"#abcdef", "#abcdef"},
		{"#ABCDEF", "#abcdef"},
		{"  #09aF1b  ", "#09af1b"},
		{"", "#4f6d7a"},
		{"   ", "#4f6d7a"},
		{"#fff", "#4f6d7a"},
		{"#1234567", "#4f6d7a"},
		{"123456", "#4f6d7a"},
		{"#12345g", "#4f6d7a"},
		{"#12-456", "#4f6d7a"},
	}
	for _, tc := range tests {
		if got := normalizeHexColor(tc.input); got != tc.want {
			t.Errorf("normalizeHexColor(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestLabelsConcurrentAccess(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	const workers = 12
	var wg sync.WaitGroup
	errCh := make(chan error, workers*4)

	// Concurrent distinct creates + readers
	createdIDs := make(chan string, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			lb, err := st.CreateLabel(ctx, fmt.Sprintf("label-%02d", n), "#112233")
			if err != nil {
				errCh <- fmt.Errorf("create %d: %w", n, err)
				return
			}
			createdIDs <- lb.ID
			if _, err := st.ListLabels(ctx); err != nil {
				errCh <- fmt.Errorf("list %d: %w", n, err)
			}
			if _, err := st.GetLabel(ctx, lb.ID); err != nil {
				errCh <- fmt.Errorf("get %d: %w", n, err)
			}
		}(i)
	}
	wg.Wait()
	close(createdIDs)

	// Concurrent colliding creates: exactly one must succeed, others ErrConflict
	var conflictWins int
	var conflictMu sync.Mutex
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			_, err := st.CreateLabel(ctx, "Shared-Race-Label", "#abcdef")
			if err == nil {
				conflictMu.Lock()
				conflictWins++
				conflictMu.Unlock()
			} else if !errors.Is(err, ErrConflict) {
				errCh <- fmt.Errorf("colliding create %d unexpected err: %w", n, err)
			}
		}(i)
	}
	wg.Wait()
	if conflictWins != 1 {
		t.Fatalf("expected exactly 1 winning colliding CreateLabel, got %d", conflictWins)
	}

	// Concurrent updates and deletes on created IDs
	var ids []string
	for id := range createdIDs {
		ids = append(ids, id)
	}
	for i, id := range ids {
		wg.Add(2)
		go func(idx int, lid string) {
			defer wg.Done()
			_, err := st.UpdateLabel(ctx, lid, fmt.Sprintf("updated-%02d", idx), "#334455")
			if err != nil && !errors.Is(err, ErrNotFound) {
				errCh <- fmt.Errorf("update %s: %w", lid, err)
			}
		}(i, id)
		go func(lid string) {
			defer wg.Done()
			if err := st.DeleteLabel(ctx, lid); err != nil && !errors.Is(err, ErrNotFound) {
				errCh <- fmt.Errorf("delete %s: %w", lid, err)
			}
		}(id)
	}
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Error(err)
	}
}

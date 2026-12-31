package db

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func openBenchRaceR2SQLite(t testing.TB) *SQLiteStore {
	t.Helper()
	st, err := Open(context.Background(), filepath.Join(t.TempDir(), "r2.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestDBScanLifecycleAndRollbackErrorPathsR2(t *testing.T) {
	ctx := context.Background()
	st := openBenchRaceR2SQLite(t)

	sess, err := st.CreateScanSession(ctx, "shelf-r2.jpg", "image/jpeg", 1024, 768, "", "test-model")
	if err != nil {
		t.Fatalf("CreateScanSession: %v", err)
	}

	// Invalid status rejected before mutating session.
	if _, err := st.SaveScanResults(ctx, sess.ID, "bogus", "", nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for bogus scan status, got %v", err)
	}
	// Missing session returns ErrNotFound.
	if _, err := st.SaveScanResults(ctx, "missing-sess", "reviewing", "", nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing session, got %v", err)
	}
	if err := st.SetScanImagePath(ctx, "missing-sess", "x.jpg"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for SetScanImagePath, got %v", err)
	}
	if err := st.SetScanTriage(ctx, "missing-sess", `{"ok":true}`); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for SetScanTriage, got %v", err)
	}
	if err := st.SetScanProgress(ctx, "missing-sess", `{"pct":10}`); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for SetScanProgress, got %v", err)
	}
	if _, err := st.DeleteScanSession(ctx, "missing-sess"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for DeleteScanSession, got %v", err)
	}

	// Save two candidates so we can verify atomic rollback of ConfirmScanCandidatesBatch.
	saved, err := st.SaveScanResults(ctx, sess.ID, "reviewing", "", []ScanCandidateInput{
		{Position: 1, Title: "Cand 1", ItemType: "book"},
		{Position: 2, Title: "Cand 2", ItemType: "comic"},
	})
	if err != nil {
		t.Fatalf("SaveScanResults: %v", err)
	}
	if len(saved.Candidates) != 2 {
		t.Fatalf("expected 2 candidates, got %d", len(saved.Candidates))
	}

	// Batch confirm with empty slice is a clean no-op.
	if err := st.ConfirmScanCandidatesBatch(ctx, sess.ID, nil); err != nil {
		t.Fatalf("empty ConfirmScanCandidatesBatch: %v", err)
	}

	// Invalid candidate status returns ErrInvalid; missing candidate returns ErrNotFound.
	if err := st.SetScanCandidateStatus(ctx, sess.ID, saved.Candidates[0].ID, "confirmed"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for invalid SetScanCandidateStatus, got %v", err)
	}
	if err := st.SetScanCandidateStatus(ctx, sess.ID, "missing-cand", "skipped"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing candidate status update, got %v", err)
	}
	if _, err := st.GetScanCandidate(ctx, sess.ID, "missing-cand"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for GetScanCandidate, got %v", err)
	}

	// Create real item for FK-safe confirmation; mix valid candidate + missing candidate to verify rollback.
	item1, err := st.CreateItem(ctx, ItemInput{Title: "Real Item 1", ItemType: "book"})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}
	err = st.ConfirmScanCandidatesBatch(ctx, sess.ID, []ScanCandidateConfirm{
		{CandidateID: saved.Candidates[0].ID, ItemID: item1.ID, Edited: ItemInput{Title: "Edited 1"}},
		{CandidateID: "does-not-exist", ItemID: item1.ID, Edited: ItemInput{Title: "Should Rollback"}},
	})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound from partial-missing batch confirm, got %v", err)
	}
	cand0, err := st.GetScanCandidate(ctx, sess.ID, saved.Candidates[0].ID)
	if err != nil {
		t.Fatalf("GetScanCandidate after rollback: %v", err)
	}
	if cand0.Status != "pending" || cand0.ConfirmedItemID != "" {
		t.Fatalf("expected candidate 0 rolled back to pending, got status=%q itemID=%q", cand0.Status, cand0.ConfirmedItemID)
	}

	// Confirm both candidates atomically; session transitions to completed.
	item2, err := st.CreateItem(ctx, ItemInput{Title: "Real Item 2", ItemType: "comic"})
	if err != nil {
		t.Fatalf("CreateItem 2: %v", err)
	}
	if err := st.ConfirmScanCandidatesBatch(ctx, sess.ID, []ScanCandidateConfirm{
		{CandidateID: saved.Candidates[0].ID, ItemID: item1.ID, Edited: ItemInput{Title: "Confirmed 1", ISBN13: "9780306406157"}},
		{CandidateID: saved.Candidates[1].ID, ItemID: item2.ID, Edited: ItemInput{Title: "Confirmed 2", ItemType: "comic"}},
	}); err != nil {
		t.Fatalf("ConfirmScanCandidatesBatch: %v", err)
	}
	doneSess, err := st.GetScanSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetScanSession: %v", err)
	}
	if doneSess.Status != "completed" {
		t.Fatalf("expected completed session after confirming all candidates, got %q", doneSess.Status)
	}

	// Calling SaveScanResults on completed session with reviewing fails with ErrConflict.
	if _, err := st.SaveScanResults(ctx, sess.ID, "reviewing", "", nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict transitioning completed->reviewing, got %v", err)
	}

	// DeleteScanSession returns stored image path.
	imgPath, err := st.DeleteScanSession(ctx, sess.ID)
	if err != nil || imgPath != "shelf-r2.jpg" {
		t.Fatalf("DeleteScanSession = (%q, %v), want (\"shelf-r2.jpg\", nil)", imgPath, err)
	}
}

func TestDBLabelLocationSeriesItemErrorPathsR2(t *testing.T) {
	ctx := context.Background()
	st := openBenchRaceR2SQLite(t)

	// Labels: empty, oversized, invalid color fallback, duplicate conflict, missing update/delete.
	if _, err := st.CreateLabel(ctx, "   ", "#123456"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for blank label, got %v", err)
	}
	if _, err := st.CreateLabel(ctx, strings.Repeat("x", maxLabelNameRunes+1), "#123456"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for oversized label, got %v", err)
	}
	lblA, err := st.CreateLabel(ctx, "Alpha", "not-a-color")
	if err != nil {
		t.Fatalf("CreateLabel Alpha: %v", err)
	}
	if lblA.Color != "#4f6d7a" {
		t.Fatalf("expected fallback color #4f6d7a, got %q", lblA.Color)
	}
	if _, err := st.CreateLabel(ctx, "alpha", "#AABBCC"); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict for case-insensitive duplicate label, got %v", err)
	}
	lblB, err := st.CreateLabel(ctx, "Beta", "#112233")
	if err != nil {
		t.Fatalf("CreateLabel Beta: %v", err)
	}
	if _, err := st.UpdateLabel(ctx, lblB.ID, "Alpha", "#445566"); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict renaming Beta->Alpha, got %v", err)
	}
	if _, err := st.UpdateLabel(ctx, "missing", "Gamma", "#112233"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound updating missing label, got %v", err)
	}
	if err := st.DeleteLabel(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound deleting missing label, got %v", err)
	}

	// Locations: blank name, missing parent, self-parent, cycle, missing update/delete.
	if _, err := st.CreateLocation(ctx, "  ", "", ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for blank location, got %v", err)
	}
	if _, err := st.CreateLocation(ctx, "Root", "", "missing-parent"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for missing parent location, got %v", err)
	}
	root, err := st.CreateLocation(ctx, "Root", "", "")
	if err != nil {
		t.Fatalf("CreateLocation Root: %v", err)
	}
	child, err := st.CreateLocation(ctx, "Child", "", root.ID)
	if err != nil {
		t.Fatalf("CreateLocation Child: %v", err)
	}
	grandchild, err := st.CreateLocation(ctx, "Grandchild", "", child.ID)
	if err != nil {
		t.Fatalf("CreateLocation Grandchild: %v", err)
	}
	if _, err := st.UpdateLocation(ctx, root.ID, "Root", "", root.ID); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for self-parent, got %v", err)
	}
	if _, err := st.UpdateLocation(ctx, root.ID, "Root", "", grandchild.ID); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for circular parent, got %v", err)
	}
	if _, err := st.UpdateLocation(ctx, root.ID, "Root", "", "missing-parent"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for missing parent on update, got %v", err)
	}
	if _, err := st.UpdateLocation(ctx, "missing", "Name", "", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound updating missing location, got %v", err)
	}
	if err := st.DeleteLocation(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound deleting missing location, got %v", err)
	}

	// Items & series missing/invalid error paths.
	if _, err := st.CreateItem(ctx, ItemInput{Title: "   "}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for blank item title, got %v", err)
	}
	if _, err := st.UpdateItem(ctx, "missing", ItemInput{Title: "X"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound updating missing item, got %v", err)
	}
	if err := st.DeleteItem(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound deleting missing item, got %v", err)
	}
	if _, err := st.LoanItem(ctx, "missing", "Reader", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound loaning missing item, got %v", err)
	}
	if _, err := st.ReturnItem(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound returning missing item, got %v", err)
	}
	if err := st.SetItemCover(ctx, "missing", "c.jpg", "https://example.test/c.jpg"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for SetItemCover, got %v", err)
	}
	if err := st.ClearItemCover(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for ClearItemCover, got %v", err)
	}
	if err := st.SetItemEnrichment(ctx, "missing", "", "", "", "", "", "", nil, nil, "pending", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for SetItemEnrichment, got %v", err)
	}
	if _, err := st.GetSeries(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for GetSeries, got %v", err)
	}
	if _, err := st.UpdateSeries(ctx, "missing", "book", "", nil, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for UpdateSeries, got %v", err)
	}
}

func TestDBConcurrentItemsLocationsLabelsAndSeriesRaceR2(t *testing.T) {
	ctx := context.Background()
	st := openBenchRaceR2SQLite(t)

	root, err := st.CreateLocation(ctx, "Library", "", "")
	if err != nil {
		t.Fatalf("CreateLocation: %v", err)
	}
	lbl, err := st.CreateLabel(ctx, "R2Tag", "#226688")
	if err != nil {
		t.Fatalf("CreateLabel: %v", err)
	}

	const workers = 10
	const itemsPerWorker = 5
	var createdCount atomic.Int64
	errCh := make(chan error, workers*itemsPerWorker)
	var wg sync.WaitGroup

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < itemsPerWorker; i++ {
				it, err := st.CreateItem(ctx, ItemInput{
					Title:        fmt.Sprintf("Race Book W%d-%d", worker, i),
					SeriesName:   fmt.Sprintf("Race Series %d", i%3),
					VolumeNumber: fmt.Sprintf("%d", worker*itemsPerWorker+i+1),
					LocationID:   root.ID,
					LabelIDs:     []string{lbl.ID},
					ItemType:     "comic",
				})
				if err != nil {
					errCh <- fmt.Errorf("CreateItem w%d-%d: %w", worker, i, err)
					return
				}
				createdCount.Add(1)
				if _, _, err := st.ListItems(ctx, ItemFilter{Query: "Race Book", Sort: "series_asc", Limit: 50}); err != nil {
					errCh <- fmt.Errorf("ListItems w%d-%d: %w", worker, i, err)
					return
				}
				if _, err := st.ListLocations(ctx); err != nil {
					errCh <- fmt.Errorf("ListLocations w%d-%d: %w", worker, i, err)
					return
				}
				if _, err := st.ListLabels(ctx); err != nil {
					errCh <- fmt.Errorf("ListLabels w%d-%d: %w", worker, i, err)
					return
				}
				if _, err := st.ListSeries(ctx); err != nil {
					errCh <- fmt.Errorf("ListSeries w%d-%d: %w", worker, i, err)
					return
				}
				if i%2 == 0 {
					if _, err := st.LoanItem(ctx, it.ID, "Alice", "2027-01-01"); err != nil {
						errCh <- fmt.Errorf("LoanItem w%d-%d: %w", worker, i, err)
						return
					}
					if _, err := st.ReturnItem(ctx, it.ID); err != nil {
						errCh <- fmt.Errorf("ReturnItem w%d-%d: %w", worker, i, err)
						return
					}
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	if createdCount.Load() != workers*itemsPerWorker {
		t.Fatalf("expected %d created items, got %d", workers*itemsPerWorker, createdCount.Load())
	}
	stats, err := st.GetStats(ctx)
	if err != nil {
		t.Fatalf("GetStats: %v", err)
	}
	if stats.TotalItems != workers*itemsPerWorker || stats.LoanedCount != 0 || stats.SeriesCount != 3 {
		t.Fatalf("unexpected post-race stats: %+v", stats)
	}
}

func TestDBHelpersEdgeCasesAndNanInfSortingR2(t *testing.T) {
	// CoverURLForItem edge cases including traversal names and short/long hashes.
	if got := CoverURLForItem("", "shared:abcdef123456.jpg"); got != "" {
		t.Fatalf("expected empty URL for empty itemID, got %q", got)
	}
	if got := CoverURLForItem("item 1", ""); got != "" {
		t.Fatalf("expected empty URL for empty coverPath, got %q", got)
	}
	if got := CoverURLForItem("item 1", "shared:.."); got != "/api/items/item%201/cover" {
		t.Fatalf("expected base URL for dotdot shared cover, got %q", got)
	}
	if got := CoverURLForItem("item-1", "shared:abcdef1234567890.webp"); got != "/api/items/item-1/cover?v=abcdef123456" {
		t.Fatalf("expected 12-char hash query param, got %q", got)
	}
	if got := CoverURLForItem("item-1", "shared:short.png"); got != "/api/items/item-1/cover?v=short" {
		t.Fatalf("expected short hash query param, got %q", got)
	}

	// buildLocationTree handles cycles gracefully without infinite recursion.
	cyclic := []Location{
		{ID: "a", Name: "A", ParentID: "b", DirectCount: 1},
		{ID: "b", Name: "B", ParentID: "a", DirectCount: 2},
	}
	tree := buildLocationTree(cyclic)
	if len(tree) != 2 || tree[0].TotalCount != 3 || tree[1].TotalCount != 3 {
		t.Fatalf("unexpected cyclic location tree totals: %+v", tree)
	}

	// computeSeriesMetrics ignores NaN/Inf/negative/fractional/huge volume numbers.
	nan := math.NaN()
	inf := math.Inf(1)
	frac := 1.5
	neg := -2.0
	huge := 2_000_000.0
	v1 := 1.0
	v3 := 3.0
	sr := Series{ID: "s1", Name: "Edge Series"}
	computeSeriesMetrics(&sr, []Item{
		{ID: "1", SeriesName: "Edge Series", VolumeNumSort: &nan},
		{ID: "2", SeriesName: "Edge Series", VolumeNumSort: &inf},
		{ID: "3", SeriesName: "Edge Series", VolumeNumSort: &frac},
		{ID: "4", SeriesName: "Edge Series", VolumeNumSort: &neg},
		{ID: "5", SeriesName: "Edge Series", VolumeNumSort: &huge},
		{ID: "6", SeriesName: "Edge Series", VolumeNumSort: &v1},
		{ID: "7", SeriesName: "Edge Series", VolumeNumSort: &v3},
	}, false)
	if sr.OwnedCount != 7 || sr.MaxVolume != 3 || len(sr.MissingVolumes) != 1 || sr.MissingVolumes[0] != 2 {
		t.Fatalf("unexpected series metrics: %+v", sr)
	}

	// normalizeHexColor rejects invalid lengths/hex chars and lowercases valid colors.
	for _, tc := range []struct {
		in   string
		want string
	}{
		{"", "#4f6d7a"},
		{"#fff", "#4f6d7a"},
		{"#12345g", "#4f6d7a"},
		{"123456", "#4f6d7a"},
		{"  #AbCdEf  ", "#abcdef"},
	} {
		if got := normalizeHexColor(tc.in); got != tc.want {
			t.Errorf("normalizeHexColor(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// parseVolumeSort ignores special/omnibus/multi-volume markers and accepts decimal single volumes.
	for _, ignored := range []string{"", "HS 1", "Hors-série 2", "Special 3", "Intégrale 1", "Omnibus 2", "1-2", "1/2"} {
		if got := parseVolumeSort(ignored); got != nil {
			t.Errorf("expected nil parseVolumeSort(%q), got %v", ignored, *got)
		}
	}
	if got := parseVolumeSort("Vol. 4.5"); got == nil || *got != 4.5 {
		t.Fatalf("expected 4.5 for Vol. 4.5, got %v", got)
	}
}

func BenchmarkDBFoldLatinR2(b *testing.B) {
	input := "Les Aventures d'Astérix & Obélix — Édition Intégrale (Çœür, Straße)"
	b.ReportAllocs()
	b.ResetTimer()
	var n int
	for i := 0; i < b.N; i++ {
		n += len(foldLatin(input))
	}
	_ = n
}

func BenchmarkDBBoundedSearchTermsR2(b *testing.B) {
	input := "tintin milou \"casting\" haddock  tournesol  dupont\tdupont  castafiore"
	b.ReportAllocs()
	b.ResetTimer()
	var n int
	for i := 0; i < b.N; i++ {
		n += len(boundedSearchTerms(input))
	}
	_ = n
}

func BenchmarkDBMatchesSearchTokensR2(b *testing.B) {
	it := Item{
		Title:         "Le Secret de la Licorne",
		SeriesName:    "Les Aventures de Tintin",
		Authors:       "Hergé",
		Publisher:     "Casterman",
		ISBN13:        "9782203001107",
		Summary:       "Tintin achète une maquette de la Licorne et découvre un parchemin caché.",
		ReadingStatus: "read",
	}
	b.ReportAllocs()
	b.ResetTimer()
	var hits int
	for i := 0; i < b.N; i++ {
		if matchesSearchTokens(it, "herge licorne casterman") {
			hits++
		}
	}
	_ = hits
}

func BenchmarkDBSortItemsSeriesAscR2(b *testing.B) {
	base := make([]Item, 128)
	for i := range base {
		v := float64((i * 7) % 25)
		base[i] = Item{
			ID:            fmt.Sprintf("id-%03d", i),
			Title:         fmt.Sprintf("Volume %03d", i),
			SeriesName:    fmt.Sprintf("Series %02d", i%12),
			VolumeNumSort: &v,
		}
	}
	work := make([]Item, len(base))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		copy(work, base)
		sortItems(work, "series_asc")
	}
}

func BenchmarkDBBuildLocationTreeR2(b *testing.B) {
	base := make([]Location, 64)
	for i := range base {
		parent := ""
		if i > 0 {
			parent = fmt.Sprintf("loc-%03d", (i-1)/3)
		}
		base[i] = Location{
			ID:          fmt.Sprintf("loc-%03d", i),
			Name:        fmt.Sprintf("Shelf %02d", i),
			ParentID:    parent,
			DirectCount: i % 5,
		}
	}
	work := make([]Location, len(base))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		copy(work, base)
		_ = buildLocationTree(work)
	}
}

func BenchmarkDBComputeSeriesMetricsR2(b *testing.B) {
	items := make([]Item, 60)
	for i := range items {
		v := float64(i + 1)
		status := "read"
		if i%9 == 0 {
			status = "wishlist"
		}
		items[i] = Item{
			ID:            fmt.Sprintf("it-%03d", i),
			SeriesName:    "Bench Series",
			VolumeNumSort: &v,
			ReadingStatus: status,
			CoverPath:     "shared:abcdef123456.jpg",
			CoverURL:      "/api/items/it/cover?v=abcdef123456",
		}
	}
	expected := 80
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sr := Series{ID: "ser-1", Name: "Bench Series", ExpectedTotal: &expected}
		computeSeriesMetrics(&sr, items, false)
	}
}

func BenchmarkDBCoverURLForItemR2(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	var n int
	for i := 0; i < b.N; i++ {
		n += len(CoverURLForItem("item-12345", "shared:abcdef1234567890.webp"))
	}
	_ = n
}

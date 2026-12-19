package db

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
)

func openTestStore(t *testing.T) *SQLiteStore {
	t.Helper()
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "shelfbox.db"))
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestLocationsTreeAndSubtreeFilter(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	room, err := st.CreateLocation(ctx, "Living Room", "Main floor", "")
	if err != nil {
		t.Fatalf("CreateLocation room: %v", err)
	}
	bookcase, err := st.CreateLocation(ctx, "Oak Bookcase", "", room.ID)
	if err != nil {
		t.Fatalf("CreateLocation bookcase: %v", err)
	}
	shelf1, err := st.CreateLocation(ctx, "Shelf 1", "Comics", bookcase.ID)
	if err != nil {
		t.Fatalf("CreateLocation shelf1: %v", err)
	}

	if _, err := st.UpdateLocation(ctx, room.ID, "Living Room", "", shelf1.ID); err == nil {
		t.Fatal("expected circular parent error, got nil")
	}

	_, err = st.CreateItem(ctx, ItemInput{
		Title:      "Le Secret de l'Espadon",
		SeriesName: "Blake et Mortimer",
		VolumeNumber: "1",
		ItemType:   "comic",
		LocationID: shelf1.ID,
	})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}

	locs, err := st.ListLocations(ctx)
	if err != nil {
		t.Fatalf("ListLocations: %v", err)
	}
	if len(locs) != 3 {
		t.Fatalf("expected 3 locations, got %d", len(locs))
	}

	var foundRoom, foundShelf *Location
	for i := range locs {
		switch locs[i].ID {
		case room.ID:
			foundRoom = &locs[i]
		case shelf1.ID:
			foundShelf = &locs[i]
		}
	}
	if foundRoom.TotalCount != 1 || foundRoom.DirectCount != 0 {
		t.Fatalf("unexpected room counts: %+v", foundRoom)
	}
	if foundShelf.Path != "Living Room › Oak Bookcase › Shelf 1" {
		t.Fatalf("unexpected shelf path: %q", foundShelf.Path)
	}

	items, total, err := st.ListItems(ctx, ItemFilter{LocationID: room.ID})
	if err != nil {
		t.Fatalf("ListItems by parent location: %v", err)
	}
	if total != 1 || len(items) != 1 {
		t.Fatalf("expected 1 item in parent subtree, got total=%d len=%d", total, len(items))
	}
}

func TestSeriesGapCalculationAndWishlist(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	for _, vol := range []struct {
		num    string
		title  string
		status string
	}{
		{"1", "Astérix le Gaulois", "read"},
		{"2", "La Serpe d'or", "read"},
		{"4", "Astérix gladiateur", "unread"},
		{"5", "Le Tour de Gaule d'Astérix", "wishlist"},
	} {
		_, err := st.CreateItem(ctx, ItemInput{
			Title:         vol.title,
			SeriesName:    "Astérix",
			VolumeNumber:  vol.num,
			ItemType:      "comic",
			Publisher:     "Dargaud",
			ReadingStatus: vol.status,
		})
		if err != nil {
			t.Fatalf("CreateItem vol %s: %v", vol.num, err)
		}
	}

	// Hors-série should not disrupt integer volume numbering
	_, err := st.CreateItem(ctx, ItemInput{
		Title:        "Comment Obélix est tombé dans la marmite",
		SeriesName:   "Astérix",
		VolumeNumber: "HS1",
		ItemType:     "comic",
	})
	if err != nil {
		t.Fatalf("CreateItem HS1: %v", err)
	}

	seriesList, err := st.ListSeries(ctx)
	if err != nil {
		t.Fatalf("ListSeries: %v", err)
	}
	if len(seriesList) != 1 {
		t.Fatalf("expected 1 series, got %d", len(seriesList))
	}
	sr := seriesList[0]
	exp := 7
	updated, err := st.UpdateSeries(ctx, sr.ID, "comic", "Dargaud", &exp, "Classic BD")
	if err != nil {
		t.Fatalf("UpdateSeries: %v", err)
	}

	if !reflect.DeepEqual(updated.OwnedVolumes, []int{1, 2, 4}) {
		t.Fatalf("unexpected owned volumes: %v", updated.OwnedVolumes)
	}
	if !reflect.DeepEqual(updated.WishlistVolumes, []int{5}) {
		t.Fatalf("unexpected wishlist volumes: %v", updated.WishlistVolumes)
	}
	if !reflect.DeepEqual(updated.MissingVolumes, []int{3, 5, 6, 7}) {
		t.Fatalf("unexpected missing volumes: %v", updated.MissingVolumes)
	}
}

func TestFTSSearchLabelsLoansAndScans(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	lb, err := st.CreateLabel(ctx, "Signed", "#d97706")
	if err != nil {
		t.Fatalf("CreateLabel: %v", err)
	}

	sess, err := st.CreateScanSession(ctx, "/tmp/shelf.jpg", "image/jpeg", 1600, 1200, "", "gemini-3.8-flash")
	if err != nil {
		t.Fatalf("CreateScanSession: %v", err)
	}
	sess, err = st.SaveScanResults(ctx, sess.ID, "reviewing", "", []ScanCandidateInput{
		{
			Position:     1,
			BoxYMin:      100,
			BoxXMin:      100,
			BoxYMax:      900,
			BoxXMax:      180,
			RawSpineText: "THORGAL 1 LA MAGICIENNE TRAHIE",
			Title:        "La Magicienne trahie",
			SeriesName:   "Thorgal",
			VolumeNumber: "1",
			Authors:      "Jean Van Hamme",
			Illustrators: "Grzegorz Rosiński",
			Publisher:    "Le Lombard",
			ItemType:     "comic",
			Language:     "fr",
			Confidence:   "high",
		},
		{
			Position:   2,
			BoxYMin:    100,
			BoxXMin:    185,
			BoxYMax:    900,
			BoxXMax:    240,
			Title:      "Duplicate Mystery",
			Confidence: "low",
		},
	})
	if err != nil {
		t.Fatalf("SaveScanResults: %v", err)
	}
	if sess.TotalCandidates != 2 || sess.PendingCount != 2 {
		t.Fatalf("unexpected session counts: %+v", sess)
	}

	c1 := sess.Candidates[0]
	c2 := sess.Candidates[1]

	itemIn := ItemInput{
		Title:           c1.Title,
		SeriesName:      c1.SeriesName,
		VolumeNumber:    c1.VolumeNumber,
		Authors:         c1.Authors,
		Illustrators:    c1.Illustrators,
		Publisher:       c1.Publisher,
		ItemType:        c1.ItemType,
		Language:        c1.Language,
		ScanCandidateID: c1.ID,
		LabelIDs:        []string{lb.ID},
	}
	created, err := st.CreateItem(ctx, itemIn)
	if err != nil {
		t.Fatalf("CreateItem from candidate: %v", err)
	}
	if err := st.ConfirmScanCandidate(ctx, sess.ID, c1.ID, created.ID, itemIn); err != nil {
		t.Fatalf("ConfirmScanCandidate: %v", err)
	}
	if err := st.SetScanCandidateStatus(ctx, sess.ID, c2.ID, "skipped"); err != nil {
		t.Fatalf("SetScanCandidateStatus skipped: %v", err)
	}

	sessAfter, err := st.GetScanSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetScanSession: %v", err)
	}
	if sessAfter.Status != "completed" || sessAfter.ConfirmedCount != 1 || sessAfter.SkippedCount != 1 {
		t.Fatalf("unexpected session status after confirm+skip: %+v", sessAfter)
	}

	// Loan and search via FTS5
	loaned, err := st.LoanItem(ctx, created.ID, "Alice", "2027-01-15")
	if err != nil {
		t.Fatalf("LoanItem: %v", err)
	}
	if loaned.LoanedTo != "Alice" {
		t.Fatalf("expected loaned_to Alice, got %q", loaned.LoanedTo)
	}

	found, total, err := st.ListItems(ctx, ItemFilter{Query: "Magicienne", LabelID: lb.ID})
	if err != nil {
		t.Fatalf("ListItems FTS: %v", err)
	}
	if total != 1 || len(found) != 1 || found[0].ID != created.ID {
		t.Fatalf("unexpected FTS search result: total=%d items=%+v", total, found)
	}

	returned, err := st.ReturnItem(ctx, created.ID)
	if err != nil {
		t.Fatalf("ReturnItem: %v", err)
	}
	if returned.LoanedTo != "" {
		t.Fatalf("expected empty loaned_to after return, got %q", returned.LoanedTo)
	}

	// Persist Pass 0 triage telemetry and verify migration v2 idempotency on reopen
	triageJSON := `{"model":"gemini-decision-2","latency_ms":640,"output_tokens":0,"route":"decision_single_shelf","skipped_pass1":true}`
	if err := st.SetScanTriage(ctx, sess.ID, triageJSON); err != nil {
		t.Fatalf("SetScanTriage: %v", err)
	}
	reloaded, err := st.GetScanSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetScanSession after SetScanTriage: %v", err)
	}
	if string(reloaded.Triage) != triageJSON {
		t.Fatalf("expected triage %s, got %s", triageJSON, string(reloaded.Triage))
	}
	if err := st.migrateV2(ctx); err != nil {
		t.Fatalf("expected idempotent migrateV2, got %v", err)
	}
}

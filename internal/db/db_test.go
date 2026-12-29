package db

import (
	"context"
	"encoding/json"
	"errors"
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
		Title:        "Le Secret de l'Espadon",
		SeriesName:   "Blake et Mortimer",
		VolumeNumber: "1",
		ItemType:     "comic",
		LocationID:   shelf1.ID,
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

func TestUpdateItemISBN10And13SwapParity(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	it, err := st.CreateItem(ctx, ItemInput{
		Title:    "Dune",
		ItemType: "book",
	})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}

	// Passing a 13-digit ISBN in ISBN10 swaps to ISBN13.
	u1, err := st.UpdateItem(ctx, it.ID, ItemInput{
		Title:    "Dune",
		ItemType: "book",
		ISBN10:   "978-0-441-17271-9",
	})
	if err != nil {
		t.Fatalf("UpdateItem 13-in-10: %v", err)
	}
	if u1.ISBN13 != "9780441172719" || u1.ISBN10 != "" {
		t.Fatalf("expected ISBN13=9780441172719 ISBN10='', got isbn10=%q isbn13=%q", u1.ISBN10, u1.ISBN13)
	}

	// Passing a 10-digit ISBN in ISBN13 swaps to ISBN10.
	u2, err := st.UpdateItem(ctx, it.ID, ItemInput{
		Title:    "Dune",
		ItemType: "book",
		ISBN13:   "0-441-17271-7",
	})
	if err != nil {
		t.Fatalf("UpdateItem 10-in-13: %v", err)
	}
	if u2.ISBN10 != "0441172717" || u2.ISBN13 != "" {
		t.Fatalf("expected ISBN10=0441172717 ISBN13='', got isbn10=%q isbn13=%q", u2.ISBN10, u2.ISBN13)
	}
}

func TestParseVolumeSortRangeAndIntegraleNoCollision(t *testing.T) {
	for _, tc := range []struct {
		vol  string
		want *float64
	}{
		{"1", floatPtr(1)},
		{"01", floatPtr(1)},
		{"Tome 2", floatPtr(2)},
		{"Vol. 3.5", floatPtr(3.5)},
		{"#12", floatPtr(12)},
		{"Intégrale 1-2", nil},
		{"Integrale 1", nil},
		{"1-2", nil},
		{"1–3", nil},
		{"1/2", nil},
		{"Tomes 1 à 3", nil},
		{"Omnibus 1-4", nil},
		{"Coffret 1-2", nil},
		{"HS1", nil},
		{"Hors-série 2", nil},
		{"Spécial 1", nil},
		{"", nil},
	} {
		got := parseVolumeSort(tc.vol)
		if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
			t.Errorf("parseVolumeSort(%q) = %v, want %v", tc.vol, got, tc.want)
		}
	}

	st := openTestStore(t)
	ctx := context.Background()
	_, err := st.CreateItem(ctx, ItemInput{
		Title:        "Thorgal Intégrale 1-2",
		SeriesName:   "Thorgal",
		VolumeNumber: "Intégrale 1-2",
		ItemType:     "comic",
	})
	if err != nil {
		t.Fatalf("CreateItem integrale: %v", err)
	}
	_, err = st.CreateItem(ctx, ItemInput{
		Title:        "L'Île des mers gelées",
		SeriesName:   "Thorgal",
		VolumeNumber: "2",
		ItemType:     "comic",
	})
	if err != nil {
		t.Fatalf("CreateItem vol 2: %v", err)
	}

	list, err := st.ListSeries(ctx)
	if err != nil {
		t.Fatalf("ListSeries: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("expected 1 series, got %d", len(list))
	}
	if !reflect.DeepEqual(list[0].OwnedVolumes, []int{2}) {
		t.Fatalf("expected owned=[2] without integrale colliding on vol 1, got %v", list[0].OwnedVolumes)
	}
	if !reflect.DeepEqual(list[0].MissingVolumes, []int{1}) {
		t.Fatalf("expected missing=[1], got %v", list[0].MissingVolumes)
	}
}

func TestListItemsNeedingEnrichmentSkipsFailed(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	pending, err := st.CreateItem(ctx, ItemInput{Title: "Pending Book", ItemType: "book"})
	if err != nil {
		t.Fatalf("CreateItem pending: %v", err)
	}
	failed, err := st.CreateItem(ctx, ItemInput{Title: "Failed Book", ItemType: "book"})
	if err != nil {
		t.Fatalf("CreateItem failed: %v", err)
	}
	if err := st.SetItemEnrichment(ctx, failed.ID, "", "", "", "", "", "", nil, nil, "failed", "no catalog match"); err != nil {
		t.Fatalf("SetItemEnrichment: %v", err)
	}
	_, err = st.CreateItem(ctx, ItemInput{Title: "Wishlist Book", ItemType: "book", ReadingStatus: "wishlist"})
	if err != nil {
		t.Fatalf("CreateItem wishlist: %v", err)
	}

	ids, err := st.ListItemsNeedingEnrichment(ctx, 100)
	if err != nil {
		t.Fatalf("ListItemsNeedingEnrichment: %v", err)
	}
	if !reflect.DeepEqual(ids, []string{pending.ID}) {
		t.Fatalf("expected only pending ID %q, got %v", pending.ID, ids)
	}
}

func TestConfirmScanCandidatePreservesISBN10(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	sess, err := st.CreateScanSession(ctx, "scan.jpg", "image/jpeg", 800, 600, "", "gemini-4-helium")
	if err != nil {
		t.Fatalf("CreateScanSession: %v", err)
	}
	sess, err = st.SaveScanResults(ctx, sess.ID, "reviewing", "", []ScanCandidateInput{
		{Position: 1, Title: "Old Paperback", ISBN: "2-205-00096-9", Confidence: "high"},
	})
	if err != nil {
		t.Fatalf("SaveScanResults: %v", err)
	}
	cand := sess.Candidates[0]
	in := ItemInput{
		Title:    "Old Paperback",
		ItemType: "book",
		ISBN10:   "2-205-00096-9",
	}
	item, err := st.CreateItem(ctx, in)
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}
	if err := st.ConfirmScanCandidate(ctx, sess.ID, cand.ID, item.ID, in); err != nil {
		t.Fatalf("ConfirmScanCandidate: %v", err)
	}
	got, err := st.GetScanCandidate(ctx, sess.ID, cand.ID)
	if err != nil {
		t.Fatalf("GetScanCandidate: %v", err)
	}
	if got.ISBN != "2205000969" {
		t.Fatalf("expected preserved ISBN10 2205000969, got %q", got.ISBN)
	}
}

func TestFTSSpecialCharactersNULAndPunctuation(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	item, err := st.CreateItem(ctx, ItemInput{
		Title:        "Astérix - Le Gaulois: Tome 1",
		SeriesName:   "Astérix",
		VolumeNumber: "1",
		Authors:      "René Goscinny",
		ItemType:     "comic",
	})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}

	// Punctuation tokens like "-", "*", ":" or NUL bytes must never crash or zero out results.
	for _, q := range []string{
		"Asterix - Le Gaulois",
		"Asterix * :",
		`Tome: "1"`,
		"Asterix\x00Le",
	} {
		items, total, err := st.ListItems(ctx, ItemFilter{Query: q})
		if err != nil {
			t.Fatalf("ListItems(%q) unexpected error: %v", q, err)
		}
		if total != 1 || len(items) != 1 || items[0].ID != item.ID {
			t.Fatalf("ListItems(%q) = total=%d len=%d, want 1 match (%s)", q, total, len(items), item.ID)
		}
	}

	// Pure NUL or pure punctuation queries must not error.
	for _, q := range []string{"\x00", "---", "***", `"""`} {
		if _, _, err := st.ListItems(ctx, ItemFilter{Query: q}); err != nil {
			t.Fatalf("ListItems(%q) unexpected error: %v", q, err)
		}
	}
}

func floatPtr(v float64) *float64 { return &v }

func TestBackupToParameterizedAndErrorHandling(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	if _, err := st.CreateItem(ctx, ItemInput{Title: "Backup Book", ItemType: "book"}); err != nil {
		t.Fatalf("CreateItem: %v", err)
	}

	// Reject empty and NUL-containing backup paths.
	if err := st.BackupTo(ctx, ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for empty backup path, got %v", err)
	}
	if err := st.BackupTo(ctx, "bad\x00.db"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for NUL backup path, got %v", err)
	}
	if err := StripSettingFromSQLiteFile(ctx, "bad\x00.db", "k"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for NUL dbPath, got %v", err)
	}

	// Destination containing a single quote works safely via parameterized VACUUM INTO.
	backupPath := filepath.Join(t.TempDir(), "user's backup.db")
	if err := st.BackupTo(ctx, backupPath); err != nil {
		t.Fatalf("BackupTo with quote in path failed: %v", err)
	}
	restored, err := Open(ctx, backupPath)
	if err != nil {
		t.Fatalf("Open backup: %v", err)
	}
	defer restored.Close()
	stats, err := restored.GetStats(ctx)
	if err != nil || stats.TotalItems != 1 {
		t.Fatalf("expected 1 item in backup, got stats=%+v err=%v", stats, err)
	}
}

func TestScanTriageMalformedAndMissingSessionGuards(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	// SaveScanResults on nonexistent session returns ErrNotFound without leaving orphans.
	if _, err := st.SaveScanResults(ctx, "missing-session", "reviewing", "", nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for SaveScanResults on missing session, got %v", err)
	}

	sess, err := st.CreateScanSession(ctx, "scan.jpg", "image/jpeg", 800, 600, "", "model-x")
	if err != nil {
		t.Fatalf("CreateScanSession: %v", err)
	}

	// SetScanTriage rejects invalid JSON.
	if err := st.SetScanTriage(ctx, sess.ID, "{not valid json"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for malformed triage JSON, got %v", err)
	}

	// Simulate pre-existing corrupt triage_json row; GetScanSession/ListScanSessions stay marshalable.
	if _, err := st.db.ExecContext(ctx, `UPDATE scan_sessions SET triage_json = ? WHERE id = ?`, "{corrupt", sess.ID); err != nil {
		t.Fatalf("corrupt triage_json: %v", err)
	}
	got, err := st.GetScanSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetScanSession with corrupt triage: %v", err)
	}
	if len(got.Triage) != 0 {
		t.Fatalf("expected corrupt triage to be omitted, got %s", string(got.Triage))
	}
	if _, err := json.Marshal(got); err != nil {
		t.Fatalf("expected session to marshal cleanly: %v", err)
	}
	list, err := st.ListScanSessions(ctx, 10)
	if err != nil {
		t.Fatalf("ListScanSessions with corrupt triage: %v", err)
	}
	if _, err := json.Marshal(list); err != nil {
		t.Fatalf("expected session list to marshal cleanly: %v", err)
	}

	// AddScanCandidate transitions completed session back to reviewing atomically.
	sess, err = st.SaveScanResults(ctx, sess.ID, "reviewing", "", []ScanCandidateInput{
		{Position: 1, Title: "Book 1", Confidence: "high"},
	})
	if err != nil {
		t.Fatalf("SaveScanResults: %v", err)
	}
	if err := st.SetScanCandidateStatus(ctx, sess.ID, sess.Candidates[0].ID, "skipped"); err != nil {
		t.Fatalf("SetScanCandidateStatus: %v", err)
	}
	cand2, err := st.AddScanCandidate(ctx, sess.ID, ScanCandidateInput{Title: "Book 2"})
	if err != nil {
		t.Fatalf("AddScanCandidate: %v", err)
	}
	if cand2.Position != 2 {
		t.Fatalf("expected position 2, got %d", cand2.Position)
	}
	afterAdd, err := st.GetScanSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetScanSession after AddScanCandidate: %v", err)
	}
	if afterAdd.Status != "reviewing" {
		t.Fatalf("expected status reviewing after adding pending candidate, got %q", afterAdd.Status)
	}

	// DeleteScanSession returns image path once, then ErrNotFound.
	img, err := st.DeleteScanSession(ctx, sess.ID)
	if err != nil || img != "scan.jpg" {
		t.Fatalf("DeleteScanSession = (%q, %v), want (scan.jpg, nil)", img, err)
	}
	if _, err := st.DeleteScanSession(ctx, sess.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound on second delete, got %v", err)
	}
}

func TestUpdateLocationMissingIDWithParentReturnsNotFound(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	parent, err := st.CreateLocation(ctx, "Room", "", "")
	if err != nil {
		t.Fatalf("CreateLocation: %v", err)
	}
	if _, err := st.UpdateLocation(ctx, "nonexistent-id", "Shelf", "", parent.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing location with valid parent, got %v", err)
	}
}

func TestCoverURLForItemEscapingAndTraversal(t *testing.T) {
	if got := CoverURLForItem("id/1", "shared:../etc/passwd.jpg"); got != "/api/items/id%2F1/cover?v=passwd" {
		t.Fatalf("unexpected escaped cover URL: %q", got)
	}
	if got := CoverURLForItem("abc", "shared:foo&x=1.jpg"); got != "/api/items/abc/cover?v=foo%26x%3D1" {
		t.Fatalf("unexpected query-escaped cover URL: %q", got)
	}
	if got := CoverURLForItem("abc", "shared:.."); got != "/api/items/abc/cover" {
		t.Fatalf("expected '..' hash to omit ?v=, got %q", got)
	}
}

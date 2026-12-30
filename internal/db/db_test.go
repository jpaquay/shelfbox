package db

import (
	"bytes"
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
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

	// Persist Pass 0 triage telemetry and live scan progress, and verify migration v2/v3 idempotency.
	triageJSON := `{"model":"gemini-decision-2","latency_ms":640,"output_tokens":0,"route":"decision_single_shelf","skipped_pass1":true}`
	if err := st.SetScanTriage(ctx, sess.ID, triageJSON); err != nil {
		t.Fatalf("SetScanTriage: %v", err)
	}
	progressJSON := `{"stage":"reading","scan_mode":"single_shelf","resolution":"high","total_tiles":3,"completed_tiles":1,"detected_so_far":18}`
	if err := st.SetScanProgress(ctx, sess.ID, progressJSON); err != nil {
		t.Fatalf("SetScanProgress: %v", err)
	}
	reloaded, err := st.GetScanSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetScanSession after SetScanTriage: %v", err)
	}
	if string(reloaded.Triage) != triageJSON {
		t.Fatalf("expected triage %s, got %s", triageJSON, string(reloaded.Triage))
	}
	if string(reloaded.Progress) != progressJSON {
		t.Fatalf("expected progress %s, got %s", progressJSON, string(reloaded.Progress))
	}
	listed, err := st.ListScanSessions(ctx, 10)
	if err != nil || len(listed) == 0 || string(listed[0].Progress) != progressJSON {
		t.Fatalf("expected progress on ListScanSessions, got err=%v list=%+v", err, listed)
	}
	if err := st.migrateV2(ctx); err != nil {
		t.Fatalf("expected idempotent migrateV2/migrateV3, got %v", err)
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

func TestAtomicQuotaAndSecureDeleteAndFTSBounds(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	// 1. AtomicQuotaStore: IncrementQuotaIfUnderLimit & ReserveGlobalDailyCap (including 0 fail-closed)
	if _, ok, err := st.IncrementQuotaIfUnderLimit(ctx, "starter_scans_used", 0); err != nil || ok {
		t.Fatalf("expected limit=0 to fail closed, ok=%v err=%v", ok, err)
	}
	for i := 1; i <= 2; i++ {
		val, ok, err := st.IncrementQuotaIfUnderLimit(ctx, "starter_scans_used", 2)
		if err != nil || !ok || val != i {
			t.Fatalf("step %d: val=%d ok=%v err=%v", i, val, ok, err)
		}
	}
	if val, ok, err := st.IncrementQuotaIfUnderLimit(ctx, "starter_scans_used", 2); err != nil || ok || val != 2 {
		t.Fatalf("expected quota blocked at 2, val=%d ok=%v err=%v", val, ok, err)
	}

	if ok, err := st.ReserveGlobalDailyCap(ctx, "global:scan", "2026-12-28", 0); err != nil || ok {
		t.Fatalf("expected cap=0 to fail closed, ok=%v err=%v", ok, err)
	}
	if ok, err := st.ReserveGlobalDailyCap(ctx, "global:scan", "2026-12-28", 1); err != nil || !ok {
		t.Fatalf("expected first daily reservation ok, err=%v", err)
	}
	if ok, err := st.ReserveGlobalDailyCap(ctx, "global:scan", "2026-12-28", 1); err != nil || ok {
		t.Fatalf("expected second daily reservation blocked, ok=%v err=%v", ok, err)
	}
	if ok, err := st.ReserveGlobalDailyCap(ctx, "global:scan", "2026-12-29", 1); err != nil || !ok {
		t.Fatalf("expected rollover day reservation ok, err=%v", err)
	}

	// 2. StripSettingFromSQLiteFile wipes secret bytes via secure_delete + VACUUM.
	secretMarker := "AI" + "zaSySecretMarkerValueForSecureDelete12345"
	if err := st.SetSetting(ctx, "gemini_api_key", secretMarker); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	backupPath := filepath.Join(t.TempDir(), "backup.db")
	if err := st.BackupTo(ctx, backupPath); err != nil {
		t.Fatalf("BackupTo: %v", err)
	}
	if err := StripSettingFromSQLiteFile(ctx, backupPath, "gemini_api_key"); err != nil {
		t.Fatalf("StripSettingFromSQLiteFile: %v", err)
	}
	rawBackup, err := os.ReadFile(backupPath)
	if err != nil {
		t.Fatalf("ReadFile backup: %v", err)
	}
	if bytes.Contains(rawBackup, []byte(secretMarker)) {
		t.Fatal("deleted gemini_api_key bytes leaked in SQLite backup slack space")
	}

	// 3. FTS5 token/length bounds prevent wildcard spam / parser stack overflow.
	hugeQuery := strings.Repeat("a b c d e f ", 200)
	ftsQ := sanitizeFTSQuery(hugeQuery)
	if strings.Count(ftsQ, " AND ")+1 > maxSearchQueryTokens {
		t.Fatalf("expected <= %d FTS tokens, got %q", maxSearchQueryTokens, ftsQ)
	}
	if _, _, err := st.ListItems(ctx, ItemFilter{Query: hugeQuery}); err != nil {
		t.Fatalf("expected bounded huge FTS query not to fail, got %v", err)
	}

	// 4. ConfirmScanCandidatesBatch updates candidates in one transaction.
	sess, err := st.CreateScanSession(ctx, "s.jpg", "image/jpeg", 100, 100, "", "gemini-4-helium")
	if err != nil {
		t.Fatalf("CreateScanSession: %v", err)
	}
	sess, err = st.SaveScanResults(ctx, sess.ID, "reviewing", "", []ScanCandidateInput{
		{Position: 1, Title: "B1", Confidence: "high"},
		{Position: 2, Title: "B2", Confidence: "high"},
	})
	if err != nil {
		t.Fatalf("SaveScanResults: %v", err)
	}
	it1, _ := st.CreateItem(ctx, ItemInput{Title: "B1"})
	it2, _ := st.CreateItem(ctx, ItemInput{Title: "B2"})
	if err := st.ConfirmScanCandidatesBatch(ctx, sess.ID, []ScanCandidateConfirm{
		{CandidateID: sess.Candidates[0].ID, ItemID: it1.ID, Edited: ItemInput{Title: "B1"}},
		{CandidateID: sess.Candidates[1].ID, ItemID: it2.ID, Edited: ItemInput{Title: "B2"}},
	}); err != nil {
		t.Fatalf("ConfirmScanCandidatesBatch: %v", err)
	}
	after, err := st.GetScanSession(ctx, sess.ID)
	if err != nil || after.Status != "completed" || after.ConfirmedCount != 2 {
		t.Fatalf("unexpected session after ConfirmScanCandidatesBatch: err=%v sess=%+v", err, after)
	}
}

func TestHardeningRegressionsDB(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	// 1. BackupTo & StripSettingFromSQLiteFile reject empty/NUL paths and handle missing file.
	for _, badPath := range []string{"", "   ", "bad\x00path.db"} {
		if err := st.BackupTo(ctx, badPath); !errors.Is(err, ErrInvalid) {
			t.Fatalf("BackupTo(%q) expected ErrInvalid, got %v", badPath, err)
		}
		if err := StripSettingFromSQLiteFile(ctx, badPath, "k"); !errors.Is(err, ErrInvalid) {
			t.Fatalf("StripSettingFromSQLiteFile(%q) expected ErrInvalid, got %v", badPath, err)
		}
	}
	missingPath := filepath.Join(t.TempDir(), "does-not-exist.db")
	if err := StripSettingFromSQLiteFile(ctx, missingPath, "k"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected os.ErrNotExist for missing backup file, got %v", err)
	}
	if _, err := os.Stat(missingPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("StripSettingFromSQLiteFile must not create missing file")
	}
	// Parameterized VACUUM INTO handles paths containing single quotes safely.
	quotedBackup := filepath.Join(t.TempDir(), "it's-a-backup.db")
	if err := st.BackupTo(ctx, quotedBackup); err != nil {
		t.Fatalf("BackupTo quoted path failed: %v", err)
	}
	if _, err := os.Stat(quotedBackup); err != nil {
		t.Fatalf("expected quoted backup file to exist: %v", err)
	}

	// 2. Corrupt/negative quota & daily counter values fail closed instead of resetting to 0.
	if err := st.SetSetting(ctx, "corrupt_quota", "not-a-number"); err != nil {
		t.Fatalf("SetSetting corrupt_quota: %v", err)
	}
	if _, ok, err := st.IncrementQuotaIfUnderLimit(ctx, "corrupt_quota", 5); err == nil || ok {
		t.Fatalf("expected corrupt quota to fail closed, ok=%v err=%v", ok, err)
	}
	if err := st.SetSetting(ctx, "neg_quota", "-3"); err != nil {
		t.Fatalf("SetSetting neg_quota: %v", err)
	}
	if _, ok, err := st.IncrementQuotaIfUnderLimit(ctx, "neg_quota", 5); err == nil || ok {
		t.Fatalf("expected negative quota to fail closed, ok=%v err=%v", ok, err)
	}
	if _, err := st.db.ExecContext(ctx, `INSERT INTO global_counters(key, day, count) VALUES (?, ?, ?)`, "neg_daily", "2026-12-28", -2); err != nil {
		t.Fatalf("seed negative global_counters: %v", err)
	}
	if ok, err := st.ReserveGlobalDailyCap(ctx, "neg_daily", "2026-12-28", 10); err == nil || ok {
		t.Fatalf("expected negative daily counter to fail closed, ok=%v err=%v", ok, err)
	}

	// 3. UpdateLocation with non-existent ID and valid parent returns ErrNotFound (not raw sql.ErrNoRows).
	parent, err := st.CreateLocation(ctx, "Parent", "", "")
	if err != nil {
		t.Fatalf("CreateLocation parent: %v", err)
	}
	if _, err := st.UpdateLocation(ctx, "missing-loc-id", "Ghost", "", parent.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing location with parent, got %v", err)
	}

	// 4. LoanItem truncates excessively long borrower name cleanly.
	item, err := st.CreateItem(ctx, ItemInput{Title: "Loan Bound"})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}
	loaned, err := st.LoanItem(ctx, item.ID, strings.Repeat("A", 800), "2027-01-01")
	if err != nil {
		t.Fatalf("LoanItem long name: %v", err)
	}
	if len(loaned.LoanedTo) != maxItemMetaRunes {
		t.Fatalf("expected LoanedTo truncated to %d, got %d", maxItemMetaRunes, len(loaned.LoanedTo))
	}

	// 5. Malformed triage/progress JSON rejected on write and ignored safely on read.
	sess, err := st.CreateScanSession(ctx, "scan.jpg", "image/jpeg", 100, 100, "", "m")
	if err != nil {
		t.Fatalf("CreateScanSession: %v", err)
	}
	if err := st.SetScanTriage(ctx, sess.ID, "{broken"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("SetScanTriage invalid JSON expected ErrInvalid, got %v", err)
	}
	if err := st.SetScanProgress(ctx, sess.ID, "[broken"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("SetScanProgress invalid JSON expected ErrInvalid, got %v", err)
	}
	// Simulate pre-existing corrupt row directly in SQLite.
	if _, err := st.db.ExecContext(ctx, `UPDATE scan_sessions SET triage_json = '{corrupt', progress_json = 'not-json' WHERE id = ?`, sess.ID); err != nil {
		t.Fatalf("inject corrupt JSON: %v", err)
	}
	gotSess, err := st.GetScanSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetScanSession corrupt row: %v", err)
	}
	if len(gotSess.Triage) != 0 || len(gotSess.Progress) != 0 {
		t.Fatalf("expected corrupt JSON fields omitted, got triage=%q progress=%q", gotSess.Triage, gotSess.Progress)
	}
	listed, err := st.ListScanSessions(ctx, 10)
	if err != nil || len(listed) == 0 || len(listed[0].Triage) != 0 || len(listed[0].Progress) != 0 {
		t.Fatalf("ListScanSessions failed on corrupt row: err=%v listed=%+v", err, listed)
	}

	// 6. ConfirmScanCandidatesBatch rolls back atomically if any candidate is missing.
	sess, err = st.SaveScanResults(ctx, sess.ID, "reviewing", "", []ScanCandidateInput{
		{Position: 1, Title: "Real", Confidence: "high"},
	})
	if err != nil {
		t.Fatalf("SaveScanResults: %v", err)
	}
	err = st.ConfirmScanCandidatesBatch(ctx, sess.ID, []ScanCandidateConfirm{
		{CandidateID: sess.Candidates[0].ID, ItemID: item.ID, Edited: ItemInput{Title: "Real"}},
		{CandidateID: "does-not-exist", ItemID: item.ID, Edited: ItemInput{Title: "Missing"}},
	})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing candidate in batch, got %v", err)
	}
	afterRollback, err := st.GetScanSession(ctx, sess.ID)
	if err != nil || afterRollback.PendingCount != 1 || afterRollback.ConfirmedCount != 0 {
		t.Fatalf("expected batch rollback leaving 1 pending, got err=%v sess=%+v", err, afterRollback)
	}

	// 7. SaveScanResults rejects non-existent session with ErrNotFound.
	if _, err := st.SaveScanResults(ctx, "missing-sess", "failed", "err", nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SaveScanResults missing session expected ErrNotFound, got %v", err)
	}

	// 8. CoverURLForItem escapes special chars and skips dot segments.
	if got := CoverURLForItem("a/b?c", "shared:abcdef0123456789.jpg"); got != "/api/items/a%2Fb%3Fc/cover?v=abcdef012345" {
		t.Fatalf("unexpected escaped CoverURLForItem: %q", got)
	}
	if got := CoverURLForItem("id1", "shared:.."); got != "/api/items/id1/cover" {
		t.Fatalf("expected no version query for dot segment, got %q", got)
	}
	if got := CoverURLForItem("id1", "shared:a&b=c.jpg"); got != "/api/items/id1/cover?v=a%26b%3Dc" {
		t.Fatalf("expected query-escaped version param, got %q", got)
	}

	// 9. computeSeriesMetrics safely ignores Inf/NaN/huge VolumeNumSort values.
	infVal := math.Inf(1)
	nanVal := math.NaN()
	hugeVal := 9e12
	sr := Series{ID: "s1"}
	computeSeriesMetrics(&sr, []Item{
		{ID: "1", VolumeNumSort: &infVal},
		{ID: "2", VolumeNumSort: &nanVal},
		{ID: "3", VolumeNumSort: &hugeVal},
	}, false)
	if len(sr.OwnedVolumes) != 0 || len(sr.MissingVolumes) != 0 {
		t.Fatalf("expected malformed floats ignored, got owned=%v missing=%v", sr.OwnedVolumes, sr.MissingVolumes)
	}
}

func TestScanSessionStateTransitions(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "scan_states.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// Invalid status rejected cleanly.
	sess, err := st.CreateScanSession(ctx, "a.jpg", "image/jpeg", 10, 10, "", "m")
	if err != nil {
		t.Fatalf("CreateScanSession: %v", err)
	}
	if sess.Status != "analyzing" {
		t.Fatalf("initial status = %q, want analyzing", sess.Status)
	}
	if _, err := st.SaveScanResults(ctx, sess.ID, "bogus", "", nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid status expected ErrInvalid, got %v", err)
	}

	// analyzing -> reviewing -> completed -> reviewing (reopen) -> completed (confirm).
	sess, err = st.SaveScanResults(ctx, sess.ID, "reviewing", "", []ScanCandidateInput{
		{Position: 1, Title: "Book 1", Confidence: "high"},
		{Position: 2, Title: "Book 2", Confidence: "medium"},
	})
	if err != nil || sess.Status != "reviewing" || sess.PendingCount != 2 {
		t.Fatalf("expected reviewing with 2 pending, got err=%v sess=%+v", err, sess)
	}

	if err := st.SetScanCandidateStatus(ctx, sess.ID, sess.Candidates[0].ID, "skipped"); err != nil {
		t.Fatalf("skip cand 0: %v", err)
	}
	item, err := st.CreateItem(ctx, ItemInput{Title: "Book 2"})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}
	if err := st.ConfirmScanCandidate(ctx, sess.ID, sess.Candidates[1].ID, item.ID, ItemInput{Title: "Book 2"}); err != nil {
		t.Fatalf("confirm cand 1: %v", err)
	}
	sess, err = st.GetScanSession(ctx, sess.ID)
	if err != nil || sess.Status != "completed" || sess.PendingCount != 0 || sess.ConfirmedCount != 1 || sess.SkippedCount != 1 {
		t.Fatalf("expected completed session, got err=%v sess=%+v", err, sess)
	}

	// Completed session refuses SaveScanResults downgrade to analyzing/reviewing.
	if _, err := st.SaveScanResults(ctx, sess.ID, "reviewing", "", nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("completed->reviewing expected ErrConflict, got %v", err)
	}
	if _, err := st.SaveScanResults(ctx, sess.ID, "analyzing", "", nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("completed->analyzing expected ErrConflict, got %v", err)
	}

	// Reopening a candidate moves completed -> reviewing.
	if err := st.SetScanCandidateStatus(ctx, sess.ID, sess.Candidates[0].ID, "pending"); err != nil {
		t.Fatalf("reopen cand 0: %v", err)
	}
	sess, err = st.GetScanSession(ctx, sess.ID)
	if err != nil || sess.Status != "reviewing" || sess.PendingCount != 1 {
		t.Fatalf("expected reviewing after reopen, got err=%v sess=%+v", err, sess)
	}

	// Failed session refuses transition back to reviewing and stays failed on candidate mutations.
	failedSess, err := st.CreateScanSession(ctx, "f.jpg", "image/jpeg", 10, 10, "", "m")
	if err != nil {
		t.Fatalf("CreateScanSession failed: %v", err)
	}
	if failedSess, err = st.SaveScanResults(ctx, failedSess.ID, "failed", "upstream boom", nil); err != nil || failedSess.Status != "failed" {
		t.Fatalf("expected failed session, got err=%v sess=%+v", err, failedSess)
	}
	// Idempotent failed->failed is allowed.
	if failedSess, err = st.SaveScanResults(ctx, failedSess.ID, "failed", "retry boom", nil); err != nil || failedSess.Status != "failed" {
		t.Fatalf("expected idempotent failed->failed, got err=%v sess=%+v", err, failedSess)
	}
	if _, err := st.SaveScanResults(ctx, failedSess.ID, "reviewing", "", nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("failed->reviewing expected ErrConflict, got %v", err)
	}
	if _, err := st.AddScanCandidate(ctx, failedSess.ID, ScanCandidateInput{Title: "Late"}); err != nil {
		t.Fatalf("AddScanCandidate: %v", err)
	}
	afterAdd, err := st.GetScanSession(ctx, failedSess.ID)
	if err != nil || afterAdd.Status != "failed" {
		t.Fatalf("expected failed session to stay failed after candidate add, got err=%v sess=%+v", err, afterAdd)
	}
}

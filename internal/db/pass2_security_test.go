package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

func TestPass2FirestoreQuotaAndCapFailClosed(t *testing.T) {
	for _, bad := range []string{"abc", "-1", "-999", "1.5", "NaN", "99999999999999999999999"} {
		if _, err := parseQuotaSettingValue("starter_scans_used", bad); err == nil {
			t.Fatalf("expected parseQuotaSettingValue(%q) to fail closed", bad)
		}
	}
	for _, okCase := range []struct {
		raw  string
		want int
	}{
		{"", 0},
		{"  ", 0},
		{"0", 0},
		{"5", 5},
	} {
		got, err := parseQuotaSettingValue("starter_scans_used", okCase.raw)
		if err != nil || got != okCase.want {
			t.Fatalf("parseQuotaSettingValue(%q) = (%d, %v), want (%d, nil)", okCase.raw, got, err, okCase.want)
		}
	}

	if _, err := parseDailyCapValue("global:scan", "2026-12-30", "2026-12-30", -1); err == nil {
		t.Fatal("expected negative active-day counter to fail closed")
	}
	if got, err := parseDailyCapValue("global:scan", "2026-12-30", "2026-12-29", -1); err != nil || got != 0 {
		t.Fatalf("expected previous day counter to reset cleanly to 0, got (%d, %v)", got, err)
	}
}

func TestPass2TenantUIDAndCatalogCacheDocID(t *testing.T) {
	for _, bad := range []string{"", ".", "..", "a..b", "a/b", "a\\b", "a b", "a?b", "a#b", "a@b", "a%b", "bad\xff\xfe", "a\x00b"} {
		if isValidTenantUID(bad) {
			t.Fatalf("expected isValidTenantUID(%q) == false", bad)
		}
	}
	if !isValidTenantUID("firebase_UID-12345") {
		t.Fatal("expected valid UID to pass")
	}

	for _, tc := range []struct {
		lang string
		want string
	}{
		{"fr", "9782000000012_fr"},
		{"pt-BR", "9782000000012_pt-br"},
		{"en/../bad", "9782000000012_any"},
		{"fr?x=1", "9782000000012_any"},
		{"very-long-language-code", "9782000000012_any"},
		{"", "9782000000012_any"},
	} {
		if got := catalogCacheDocID("978-2-0000-0001-2", tc.lang); got != tc.want {
			t.Fatalf("catalogCacheDocID(%q) = %q, want %q", tc.lang, got, tc.want)
		}
	}
}

func TestPass2ScanTransitionAndCorruptJSONGuards(t *testing.T) {
	fsStore := &FirestoreStore{cache: make(map[string]*fsUserSnapshot)}
	if err := fsStore.checkScanSessionTransition("failed", "reviewing"); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict failed->reviewing, got %v", err)
	}
	if err := fsStore.checkScanSessionTransition("completed", "reviewing"); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict completed->reviewing, got %v", err)
	}
	if err := fsStore.checkScanSessionTransition("analyzing", "reviewing"); err != nil {
		t.Fatalf("unexpected err analyzing->reviewing: %v", err)
	}
	if err := fsStore.checkScanSessionTransition("failed", "failed"); err != nil {
		t.Fatalf("unexpected err failed->failed: %v", err)
	}

	ss := fsSessionDocToScanSession(fsScanSessionDoc{
		ID:           "s1",
		TriageJSON:   "{corrupt",
		ProgressJSON: "[broken",
	})
	if len(ss.Triage) != 0 || len(ss.Progress) != 0 {
		t.Fatalf("expected corrupt triage/progress JSON dropped, got triage=%q progress=%q", ss.Triage, ss.Progress)
	}
	if _, err := json.Marshal(ss); err != nil {
		t.Fatalf("expected safe json.Marshal, got %v", err)
	}

	ctx := WithUserID(context.Background(), "u1")
	if err := fsStore.SetScanTriage(ctx, "s1", "{broken"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for corrupt triage JSON, got %v", err)
	}
	if err := fsStore.SetScanProgress(ctx, "s1", "{broken"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for corrupt progress JSON, got %v", err)
	}
}

func TestPass2FirestoreBulkImportRefAndURLValidation(t *testing.T) {
	ctx := WithUserID(context.Background(), "u-ref")
	fsStore := &FirestoreStore{
		cache: make(map[string]*fsUserSnapshot),
		snapshotLoader: func(_ context.Context, _ string) (*fsUserSnapshot, error) {
			return &fsUserSnapshot{
				locations: []fsLocationDoc{{ID: "loc-ok", Name: "Shelf"}},
				labels:    []fsLabelDoc{{ID: "lbl-ok", Name: "Fav"}},
				fetchedAt: time.Now(),
			}, nil
		},
		bulkImportWriter: func(_ context.Context, _ string, _ fsItemDoc) error {
			return nil
		},
	}

	res, err := fsStore.BulkImportItems(ctx, []ImportItemRow{
		{Line: 1, Input: ItemInput{Title: "OK", LocationID: "loc-ok", LabelIDs: []string{"lbl-ok"}, CoverSourceURL: "https://example.com/c.jpg"}},
		{Line: 2, Input: ItemInput{Title: "Bad Loc", LocationID: "loc-missing"}},
		{Line: 3, Input: ItemInput{Title: "Bad Label", LabelIDs: []string{"lbl-ok", "lbl-missing"}}},
		{Line: 4, Input: ItemInput{Title: "Bad URL", CoverSourceURL: "javascript:alert(1)"}},
	})
	if err != nil {
		t.Fatalf("BulkImportItems: %v", err)
	}
	if res.Summary.Created != 1 || res.Summary.Invalid != 3 {
		t.Fatalf("expected 1 created / 3 invalid, got %+v", res)
	}
}

func TestPass2ValidateLocationParentCycle(t *testing.T) {
	locs := []Location{
		{ID: "a", Name: "A"},
		{ID: "b", Name: "B", ParentID: "a"},
		{ID: "c", Name: "C", ParentID: "b"},
	}
	if err := validateLocationParent(locs, "a", "c"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for cycle a->c, got %v", err)
	}
	if err := validateLocationParent(locs, "a", "missing"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for missing parent, got %v", err)
	}
	if err := validateLocationParent(locs, "c", "a"); err != nil {
		t.Fatalf("unexpected error for valid reparent c->a: %v", err)
	}
}

func BenchmarkSQLiteBulkImportItems(b *testing.B) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(b.TempDir(), "bench.db"))
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	defer st.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rows := make([]ImportItemRow, 50)
		for j := range rows {
			rows[j] = ImportItemRow{
				Line: j + 1,
				Input: ItemInput{
					Title:      fmt.Sprintf("Book %d-%d", i, j),
					SeriesName: fmt.Sprintf("Series %d", j%10),
					ItemType:   "comic",
				},
			}
		}
		if _, err := st.BulkImportItems(ctx, rows); err != nil {
			b.Fatalf("BulkImportItems: %v", err)
		}
	}
}

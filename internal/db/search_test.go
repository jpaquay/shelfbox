package db

import (
	"context"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
)

func TestSanitizeFTSQueryEdgeCases(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "empty query",
			input:    "",
			expected: "",
		},
		{
			name:     "whitespace only",
			input:    "   \t\r\n   ",
			expected: "",
		},
		{
			name:     "simple single token",
			input:    "tintin",
			expected: `"tintin"*`,
		},
		{
			name:     "multiple words",
			input:    "asterix obelix",
			expected: `"asterix"* AND "obelix"*`,
		},
		{
			name:     "double quotes stripped",
			input:    `"asterix" "le gaulois"`,
			expected: `"asterix"* AND "le"* AND "gaulois"*`,
		},
		{
			name:     "FTS5 boolean keywords become prefixed quoted terms",
			input:    "NOT OR AND NEAR",
			expected: `"NOT"* AND "OR"* AND "AND"* AND "NEAR"*`,
		},
		{
			name:     "pure punctuation and operators",
			input:    "--- *** ::: ^^^ +++ ??? () [] {}",
			expected: "",
		},
		{
			name:     "control characters and null byte stripped",
			input:    "asterix\x00le\r\ngaulois\x1f",
			expected: `"asterix"* AND "le"* AND "gaulois"*`,
		},
		{
			name:     "hyphenated words",
			input:    "hors-serie spider-man",
			expected: `"hors-serie"* AND "spider-man"*`,
		},
		{
			name:     "alphanumeric with mixed symbols",
			input:    "c++ web-2.0 1984!",
			expected: `"c++"* AND "web-2.0"* AND "1984!"*`,
		},
		{
			name:     "repeated punctuation with words",
			input:    "!!!asterix??? ...le... ---gaulois---",
			expected: `"!!!asterix???"* AND "...le..."* AND "---gaulois---"*`,
		},
		{
			name:     "sql injection attempt sanitized into FTS terms",
			input:    `' OR '1'='1'; DROP TABLE items; --`,
			expected: `"OR"* AND "'1'='1';"* AND "DROP"* AND "TABLE"* AND "items;"*`,
		},
		{
			name:     "very long query with many duplicate spaces is deduplicated and bounded",
			input:    strings.Repeat("word ", 100),
			expected: `"word"*`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := sanitizeFTSQuery(tc.input)
			if got != tc.expected {
				t.Fatalf("sanitizeFTSQuery(%q) = %q, want %q", tc.input, got, tc.expected)
			}
		})
	}
}

func TestListItemsSearchFilteringComprehensive(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	// 1. Create hierarchy of locations
	room, err := st.CreateLocation(ctx, "Living Room", "", "")
	if err != nil {
		t.Fatalf("CreateLocation room: %v", err)
	}
	bookcase, err := st.CreateLocation(ctx, "Oak Bookcase", "", room.ID)
	if err != nil {
		t.Fatalf("CreateLocation bookcase: %v", err)
	}
	shelf, err := st.CreateLocation(ctx, "Shelf 1", "", bookcase.ID)
	if err != nil {
		t.Fatalf("CreateLocation shelf: %v", err)
	}
	office, err := st.CreateLocation(ctx, "Office", "", "")
	if err != nil {
		t.Fatalf("CreateLocation office: %v", err)
	}

	// 2. Create labels
	labelClassic, err := st.CreateLabel(ctx, "Classic", "#ff0000")
	if err != nil {
		t.Fatalf("CreateLabel: %v", err)
	}
	labelSciFi, err := st.CreateLabel(ctx, "SciFi", "#0000ff")
	if err != nil {
		t.Fatalf("CreateLabel: %v", err)
	}

	// 3. Create rich test corpus
	year1961 := 1961
	year1962 := 1962
	year2020 := 2020
	year2008 := 2008

	itemAsterix1, err := st.CreateItem(ctx, ItemInput{
		Title:         "Astérix le Gaulois",
		Subtitle:      "Une aventure d'Astérix le Gaulois",
		SeriesName:    "Astérix",
		VolumeNumber:  "1",
		Authors:       "René Goscinny",
		Illustrators:  "Albert Uderzo",
		Publisher:     "Dargaud",
		PublishedYear: &year1961,
		ISBN13:        "9782012101463",
		ItemType:      "comic",
		ReadingStatus: "read",
		LocationID:    shelf.ID,
		LabelIDs:      []string{labelClassic.ID},
		Notes:         "First historical volume",
		Summary:       "Village of indomitable Gauls",
	})
	if err != nil {
		t.Fatalf("Create itemAsterix1: %v", err)
	}

	itemAsterix2, err := st.CreateItem(ctx, ItemInput{
		Title:         "La Serpe d'or",
		Subtitle:      "Deuxième aventure",
		SeriesName:    "Astérix",
		VolumeNumber:  "2",
		Authors:       "René Goscinny",
		Illustrators:  "Albert Uderzo",
		Publisher:     "Dargaud",
		PublishedYear: &year1962,
		ISBN13:        "9782012101470",
		ItemType:      "comic",
		ReadingStatus: "unread",
		LocationID:    shelf.ID,
		LabelIDs:      []string{labelClassic.ID},
		Notes:         "Journey to Lutetia to find a golden sickle",
	})
	if err != nil {
		t.Fatalf("Create itemAsterix2: %v", err)
	}

	itemDune, err := st.CreateItem(ctx, ItemInput{
		Title:         "Dune: The Graphic Novel, Book 1",
		SeriesName:    "Dune",
		VolumeNumber:  "1",
		Authors:       "Frank Herbert, Brian Herbert, Kevin J. Anderson",
		Illustrators:  "Raúl Allén, Patricia Martín",
		Publisher:     "Abrams ComicArts",
		PublishedYear: &year2020,
		ISBN13:        "9781419731501",
		ItemType:      "graphic_novel",
		ReadingStatus: "reading",
		LocationID:    office.ID,
		LabelIDs:      []string{labelSciFi.ID},
		Summary:       "Set on the desert planet Arrakis",
	})
	if err != nil {
		t.Fatalf("Create itemDune: %v", err)
	}

	itemCleanCode, err := st.CreateItem(ctx, ItemInput{
		Title:         "Clean Code",
		Subtitle:      "A Handbook of Agile Software Craftsmanship",
		Authors:       "Robert C. Martin",
		Publisher:     "Prentice Hall",
		PublishedYear: &year2008,
		ISBN10:        "0132350882",
		ISBN13:        "9780132350884",
		ItemType:      "book",
		ReadingStatus: "read",
		LocationID:    office.ID,
		Notes:         "Refactoring and code smells",
	})
	if err != nil {
		t.Fatalf("Create itemCleanCode: %v", err)
	}

	itemWishlist, err := st.CreateItem(ctx, ItemInput{
		Title:         "Astérix et les Normands (Hors-série)",
		SeriesName:    "Astérix",
		VolumeNumber:  "HS",
		Authors:       "René Goscinny",
		ItemType:      "comic",
		ReadingStatus: "wishlist",
		Notes:         "Missing collector edition",
	})
	if err != nil {
		t.Fatalf("Create itemWishlist: %v", err)
	}

	// Also loan itemAsterix2 to test loaned filter
	if _, err := st.LoanItem(ctx, itemAsterix2.ID, "Charlie", "2027-01-15"); err != nil {
		t.Fatalf("LoanItem: %v", err)
	}

	// Cover setup for itemAsterix1 to test cover_status filter
	if err := st.SetItemCover(ctx, itemAsterix1.ID, "covers/asterix1.jpg", "https://example.com/a1.jpg"); err != nil {
		t.Fatalf("SetItemCover: %v", err)
	}

	// --- Deterministic Search Query Test Cases ---

	// 1. Search by author
	res, total, err := st.ListItems(ctx, ItemFilter{Query: "Goscinny"})
	if err != nil || total != 3 || len(res) != 3 {
		t.Fatalf("Search author 'Goscinny': total=%d len=%d err=%v, want 3", total, len(res), err)
	}

	// 2. Search by illustrator
	res, total, err = st.ListItems(ctx, ItemFilter{Query: "Uderzo"})
	if err != nil || total != 2 || len(res) != 2 {
		t.Fatalf("Search illustrator 'Uderzo': total=%d len=%d err=%v, want 2", total, len(res), err)
	}

	// 3. Search by series
	res, total, err = st.ListItems(ctx, ItemFilter{Query: "Astérix"})
	if err != nil || total != 3 || len(res) != 3 {
		t.Fatalf("Search series 'Astérix': total=%d len=%d err=%v, want 3", total, len(res), err)
	}

	// 4. Search by publisher
	res, total, err = st.ListItems(ctx, ItemFilter{Query: "Abrams"})
	if err != nil || total != 1 || len(res) != 1 || res[0].ID != itemDune.ID {
		t.Fatalf("Search publisher 'Abrams': total=%d len=%d want itemDune (%s)", total, len(res), itemDune.ID)
	}

	// 5. Search by ISBN-10
	res, total, err = st.ListItems(ctx, ItemFilter{Query: "0132350882"})
	if err != nil || total != 1 || len(res) != 1 || res[0].ID != itemCleanCode.ID {
		t.Fatalf("Search ISBN10: total=%d len=%d want itemCleanCode", total, len(res))
	}

	// 6. Search by ISBN-13
	res, total, err = st.ListItems(ctx, ItemFilter{Query: "9782012101463"})
	if err != nil || total != 1 || len(res) != 1 || res[0].ID != itemAsterix1.ID {
		t.Fatalf("Search ISBN13: total=%d len=%d want itemAsterix1", total, len(res))
	}

	// 7. Search by subtitle
	res, total, err = st.ListItems(ctx, ItemFilter{Query: "Craftsmanship"})
	if err != nil || total != 1 || len(res) != 1 || res[0].ID != itemCleanCode.ID {
		t.Fatalf("Search subtitle 'Craftsmanship': total=%d len=%d want itemCleanCode", total, len(res))
	}

	// 8. Search by notes
	res, total, err = st.ListItems(ctx, ItemFilter{Query: "Lutetia"})
	if err != nil || total != 1 || len(res) != 1 || res[0].ID != itemAsterix2.ID {
		t.Fatalf("Search notes 'Lutetia': total=%d len=%d want itemAsterix2", total, len(res))
	}

	// 9. Search by summary
	res, total, err = st.ListItems(ctx, ItemFilter{Query: "Arrakis"})
	if err != nil || total != 1 || len(res) != 1 || res[0].ID != itemDune.ID {
		t.Fatalf("Search summary 'Arrakis': total=%d len=%d want itemDune", total, len(res))
	}

	// --- Combined Search and Filtering Test Cases ---

	// Combined: Query "Astérix" + Status "unread" -> only itemAsterix2
	res, total, err = st.ListItems(ctx, ItemFilter{Query: "Astérix", ReadingStatus: "unread"})
	if err != nil || total != 1 || len(res) != 1 || res[0].ID != itemAsterix2.ID {
		t.Fatalf("Query + ReadingStatus 'unread': total=%d len=%d want itemAsterix2", total, len(res))
	}

	// Combined: Query "Astérix" + Status "wishlist" -> only itemWishlist
	res, total, err = st.ListItems(ctx, ItemFilter{Query: "Astérix", ReadingStatus: "wishlist"})
	if err != nil || total != 1 || len(res) != 1 || res[0].ID != itemWishlist.ID {
		t.Fatalf("Query + ReadingStatus 'wishlist': total=%d len=%d want itemWishlist", total, len(res))
	}

	// Combined: Query "Goscinny" + ItemType "comic" -> 3 items
	res, total, err = st.ListItems(ctx, ItemFilter{Query: "Goscinny", ItemType: "comic"})
	if err != nil || total != 3 || len(res) != 3 {
		t.Fatalf("Query + ItemType 'comic': total=%d len=%d want 3", total, len(res))
	}

	// Combined: Query "Goscinny" + ItemType "book" -> 0 matches
	res, total, err = st.ListItems(ctx, ItemFilter{Query: "Goscinny", ItemType: "book"})
	if err != nil || total != 0 || len(res) != 0 {
		t.Fatalf("Query + ItemType 'book': total=%d len=%d want 0", total, len(res))
	}

	// Combined: Query "Astérix" + LocationSubtree "Living Room" -> matches shelf items (itemAsterix1 & itemAsterix2), excludes wishlist
	res, total, err = st.ListItems(ctx, ItemFilter{Query: "Astérix", LocationID: room.ID})
	if err != nil || total != 2 || len(res) != 2 {
		t.Fatalf("Query + LocationSubtree: total=%d len=%d want 2 (room descendants)", total, len(res))
	}

	// Combined: Query "Astérix" + Label "Classic" -> matches itemAsterix1 & itemAsterix2
	res, total, err = st.ListItems(ctx, ItemFilter{Query: "Astérix", LabelID: labelClassic.ID})
	if err != nil || total != 2 || len(res) != 2 {
		t.Fatalf("Query + LabelID: total=%d len=%d want 2", total, len(res))
	}

	// Combined: CoverStatus filter
	res, total, err = st.ListItems(ctx, ItemFilter{Query: "Astérix", CoverStatus: "with_cover"})
	if err != nil || total != 1 || len(res) != 1 || res[0].ID != itemAsterix1.ID {
		t.Fatalf("Query + CoverStatus 'with_cover': total=%d len=%d want itemAsterix1", total, len(res))
	}
	res, total, err = st.ListItems(ctx, ItemFilter{Query: "Astérix", CoverStatus: "missing_cover"})
	if err != nil || total != 2 || len(res) != 2 {
		t.Fatalf("Query + CoverStatus 'missing_cover': total=%d len=%d want 2", total, len(res))
	}

	// Combined: Loaned filter
	isLoaned := true
	res, total, err = st.ListItems(ctx, ItemFilter{Query: "Astérix", Loaned: &isLoaned})
	if err != nil || total != 1 || len(res) != 1 || res[0].ID != itemAsterix2.ID {
		t.Fatalf("Query + Loaned=true: total=%d len=%d want itemAsterix2", total, len(res))
	}
	notLoaned := false
	res, total, err = st.ListItems(ctx, ItemFilter{Query: "Astérix", Loaned: &notLoaned})
	if err != nil || total != 2 || len(res) != 2 {
		t.Fatalf("Query + Loaned=false: total=%d len=%d want 2", total, len(res))
	}

	// --- Sorting and Pagination with Search ---

	// Sort by title_asc with query
	res, total, err = st.ListItems(ctx, ItemFilter{Query: "Astérix", Sort: "title_asc"})
	if err != nil || total != 3 || len(res) != 3 {
		t.Fatalf("Query + Sort title_asc: total=%d len=%d", total, len(res))
	}
	// "Astérix et les Normands..." < "Astérix le Gaulois" < "La Serpe d'or"
	if res[0].ID != itemWishlist.ID || res[1].ID != itemAsterix1.ID || res[2].ID != itemAsterix2.ID {
		t.Fatalf("title_asc sort order mismatch: got [%s, %s, %s]", res[0].Title, res[1].Title, res[2].Title)
	}

	// Pagination: limit 1, offset 1
	pagedRes, pagedTotal, err := st.ListItems(ctx, ItemFilter{Query: "Astérix", Sort: "title_asc", Limit: 1, Offset: 1})
	if err != nil || pagedTotal != 3 || len(pagedRes) != 1 || pagedRes[0].ID != itemAsterix1.ID {
		t.Fatalf("Pagination check failed: total=%d len=%d got=%v", pagedTotal, len(pagedRes), pagedRes)
	}
}

func TestMatchesSearchTokensEdgeCases(t *testing.T) {
	it := Item{
		Title:        "Astérix le Gaulois: Édition Spéciale & Coffret",
		Subtitle:     "L'Épée et le Glaive",
		SeriesName:   "Astérix",
		Authors:      "René Goscinny",
		Illustrators: "Albert Uderzo",
		Publisher:    "Hachette Livre / Dargaud",
		ISBN10:       "2012101463",
		ISBN13:       "9782012101463",
		Summary:      "Un petit village d'Armorique résiste encore et toujours.",
		Notes:        "Contient des croquis inédits de François et Jürgen.",
	}

	tests := []struct {
		name      string
		query     string
		wantMatch bool
	}{
		{
			name:      "empty query matches everything",
			query:     "",
			wantMatch: true,
		},
		{
			name:      "whitespace only matches everything",
			query:     "   \t\n  ",
			wantMatch: true,
		},
		{
			name:      "pure punctuation matches everything",
			query:     "--- *** ::: ???",
			wantMatch: true,
		},
		{
			name:      "accent folding match on title (unaccented query matches accented title)",
			query:     "asterix gaulois edition speciale",
			wantMatch: true,
		},
		{
			name:      "accent folding match with accented query on unaccented target",
			query:     "Édition",
			wantMatch: true,
		},
		{
			name:      "French cedilla folding",
			query:     "francois",
			wantMatch: true,
		},
		{
			name:      "German umlaut folding",
			query:     "jurgen",
			wantMatch: true,
		},
		{
			name:      "search on subtitle with apostrophe",
			query:     "epee glaive",
			wantMatch: true,
		},
		{
			name:      "search on publisher with slash",
			query:     "hachette dargaud",
			wantMatch: true,
		},
		{
			name:      "search on ISBN-10",
			query:     "2012101463",
			wantMatch: true,
		},
		{
			name:      "search on ISBN-13",
			query:     "9782012101463",
			wantMatch: true,
		},
		{
			name:      "search on summary",
			query:     "village armorique resiste",
			wantMatch: true,
		},
		{
			name:      "search on notes",
			query:     "croquis inedits",
			wantMatch: true,
		},
		{
			name:      "AND condition fails when one token does not match",
			query:     "asterix tintin",
			wantMatch: false,
		},
		{
			name:      "completely unrelated query does not match",
			query:     "encyclopedia botanica",
			wantMatch: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := matchesSearchTokens(it, tc.query)
			if got != tc.wantMatch {
				t.Fatalf("matchesSearchTokens(it, %q) = %v, want %v", tc.query, got, tc.wantMatch)
			}
		})
	}
}

func TestSearchEmptyIndexAndBoundaries(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	loanedTrue := true
	emptyFilters := []ItemFilter{
		{},
		{Query: "asterix"},
		{Query: "--- *** ???"},
		{Query: "   \t\n  "},
		{Query: "dune", ReadingStatus: "read", ItemType: "book", CoverStatus: "with_cover", Loaned: &loanedTrue},
		{LocationID: "nonexistent-location"},
		{LabelID: "nonexistent-label"},
		{SeriesID: "nonexistent-series"},
		{Offset: -50, Limit: 99999},
		{Offset: 100, Limit: 10},
		{Sort: "title_asc"},
		{Sort: "series_asc"},
		{Sort: "year_desc"},
		{Sort: "created_desc"},
		{Sort: "updated_desc"},
	}

	for i, f := range emptyFilters {
		items, total, err := st.ListItems(ctx, f)
		if err != nil {
			t.Fatalf("filter[%d] %+v unexpected err: %v", i, f, err)
		}
		if total != 0 || len(items) != 0 || items == nil {
			t.Fatalf("filter[%d] %+v got total=%d len=%d nil=%v, want non-nil empty slice", i, f, total, len(items), items == nil)
		}
	}

	if series, err := st.ListSeries(ctx); err != nil || len(series) != 0 {
		t.Fatalf("ListSeries on empty DB: len=%d err=%v", len(series), err)
	}
	if sigs, err := st.ListItemSignatures(ctx); err != nil || len(sigs) != 0 {
		t.Fatalf("ListItemSignatures on empty DB: len=%d err=%v", len(sigs), err)
	}
	if ids, err := st.ListItemsNeedingEnrichment(ctx, 10); err != nil || len(ids) != 0 {
		t.Fatalf("ListItemsNeedingEnrichment on empty DB: len=%d err=%v", len(ids), err)
	}

	// Empty Firestore snapshot search returns empty slice without calling loader twice.
	loadCalls := 0
	fsStore := &FirestoreStore{
		cache: make(map[string]*fsUserSnapshot),
		snapshotLoader: func(_ context.Context, _ string) (*fsUserSnapshot, error) {
			loadCalls++
			return &fsUserSnapshot{}, nil
		},
	}
	fsCtx := WithUserID(ctx, "empty-user")
	for _, q := range []string{"", "missing", "---"} {
		items, total, err := fsStore.ListItems(fsCtx, ItemFilter{Query: q, Offset: -5, Limit: 5000})
		if err != nil || total != 0 || len(items) != 0 || items == nil {
			t.Fatalf("Firestore empty ListItems(%q) = (len=%d, total=%d, nil=%v, err=%v)", q, len(items), total, items == nil, err)
		}
	}
	if loadCalls != 1 {
		t.Fatalf("expected snapshot cache hit on empty snapshot (loadCalls=1), got %d", loadCalls)
	}
}

func TestSearchFTSUpdateDeleteAndUnicode(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	it, err := st.CreateItem(ctx, ItemInput{
		Title:   "OldAlphaTitle",
		Authors: "Writer One",
		Summary: "日本語の漫画テスト",
	})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}

	// Multibyte Unicode query matches via FTS5.
	if res, total, err := st.ListItems(ctx, ItemFilter{Query: "日本語"}); err != nil || total != 1 || res[0].ID != it.ID {
		t.Fatalf("unicode search got total=%d err=%v", total, err)
	}

	// Updating item updates FTS index: old term gone, new term found.
	if _, err := st.UpdateItem(ctx, it.ID, ItemInput{Title: "NewBetaTitle", Authors: "Writer Two"}); err != nil {
		t.Fatalf("UpdateItem: %v", err)
	}
	if _, total, err := st.ListItems(ctx, ItemFilter{Query: "OldAlphaTitle"}); err != nil || total != 0 {
		t.Fatalf("expected old title removed from FTS, got total=%d err=%v", total, err)
	}
	if res, total, err := st.ListItems(ctx, ItemFilter{Query: "NewBetaTitle"}); err != nil || total != 1 || res[0].ID != it.ID {
		t.Fatalf("expected new title found in FTS, got total=%d err=%v", total, err)
	}

	// Deleting item removes it from FTS index immediately.
	if err := st.DeleteItem(ctx, it.ID); err != nil {
		t.Fatalf("DeleteItem: %v", err)
	}
	if _, total, err := st.ListItems(ctx, ItemFilter{Query: "NewBetaTitle"}); err != nil || total != 0 {
		t.Fatalf("expected deleted item removed from FTS, got total=%d err=%v", total, err)
	}
}

func TestSearchConcurrencySQLiteAndFirestoreCache(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	// Seed baseline items so concurrent readers immediately exercise FTS.
	for i := 0; i < 5; i++ {
		if _, err := st.CreateItem(ctx, ItemInput{
			Title:   fmt.Sprintf("Seed Chronicle %d", i),
			Authors: "Seed Author",
		}); err != nil {
			t.Fatalf("seed CreateItem: %v", err)
		}
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 16)

	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 8; i++ {
				it, err := st.CreateItem(ctx, ItemInput{
					Title:   fmt.Sprintf("Concurrent Volume %d-%d", id, i),
					Authors: "Race Author",
				})
				if err != nil {
					errCh <- fmt.Errorf("CreateItem(%d,%d): %w", id, i, err)
					return
				}
				if i%2 == 0 {
					if _, err := st.UpdateItem(ctx, it.ID, ItemInput{
						Title:   fmt.Sprintf("Concurrent Revised %d-%d", id, i),
						Authors: "Race Author",
					}); err != nil {
						errCh <- fmt.Errorf("UpdateItem(%d,%d): %w", id, i, err)
						return
					}
				}
			}
		}(w)
	}

	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			queries := []string{"Seed", "Concurrent", "Revised", "Nonexistent", ""}
			for i := 0; i < 15; i++ {
				q := queries[i%len(queries)]
				if _, _, err := st.ListItems(ctx, ItemFilter{Query: q, Limit: 50}); err != nil {
					errCh <- fmt.Errorf("ListItems(%q): %w", q, err)
					return
				}
			}
		}()
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}

	// Concurrent Firestore snapshot reads, invalidations, and generation-guarded writes.
	fsStore := &FirestoreStore{
		cache: make(map[string]*fsUserSnapshot),
		snapshotLoader: func(_ context.Context, _ string) (*fsUserSnapshot, error) {
			return &fsUserSnapshot{
				items: []fsItemDoc{{ID: "i1", Title: "Cache Race Book", Authors: "Tester"}},
			}, nil
		},
	}
	fsCtx := WithUserID(ctx, "race-user")
	var fsWG sync.WaitGroup
	fsErr := make(chan error, 12)
	for i := 0; i < 6; i++ {
		fsWG.Add(1)
		go func() {
			defer fsWG.Done()
			for j := 0; j < 20; j++ {
				if _, _, err := fsStore.ListItems(fsCtx, ItemFilter{Query: "cache"}); err != nil {
					fsErr <- err
					return
				}
			}
		}()
	}
	for i := 0; i < 4; i++ {
		fsWG.Add(1)
		go func() {
			defer fsWG.Done()
			for j := 0; j < 20; j++ {
				fsStore.invalidateUser(fsCtx)
			}
		}()
	}
	fsWG.Wait()
	close(fsErr)
	for err := range fsErr {
		t.Errorf("concurrent Firestore cache error: %v", err)
	}
}

func TestSearchPaginationTieBreakingAndOverflowSafety(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	yr := 2024
	const totalItems = 7
	for i := 0; i < totalItems; i++ {
		if _, err := st.CreateItem(ctx, ItemInput{
			Title:         "Identical Title",
			SeriesName:    "Identical Series",
			VolumeNumber:  "1",
			PublishedYear: &yr,
			Authors:       "Tie Author",
		}); err != nil {
			t.Fatalf("CreateItem %d: %v", i, err)
		}
	}
	// Pin identical timestamps so every sort mode exercises the ID tie-breaker.
	const sameTS = "2026-01-01T00:00:00Z"
	if _, err := st.db.ExecContext(ctx, `UPDATE items SET created_at = ?, updated_at = ?`, sameTS, sameTS); err != nil {
		t.Fatalf("UPDATE timestamps: %v", err)
	}

	sortModes := []string{"", "updated_desc", "created_desc", "title_asc", "series_asc", "year_desc"}
	for _, mode := range sortModes {
		full, total, err := st.ListItems(ctx, ItemFilter{Query: "Tie", Sort: mode, Limit: 50})
		if err != nil || total != totalItems || len(full) != totalItems {
			t.Fatalf("sort=%q full list: len=%d total=%d err=%v", mode, len(full), total, err)
		}
		var pagedIDs []string
		seen := make(map[string]bool, totalItems)
		for offset := 0; offset < totalItems; offset += 2 {
			page, pTotal, err := st.ListItems(ctx, ItemFilter{Query: "Tie", Sort: mode, Limit: 2, Offset: offset})
			if err != nil || pTotal != totalItems {
				t.Fatalf("sort=%q offset=%d err=%v total=%d", mode, offset, err, pTotal)
			}
			for _, it := range page {
				if seen[it.ID] {
					t.Fatalf("sort=%q duplicate item %s across pages", mode, it.ID)
				}
				seen[it.ID] = true
				pagedIDs = append(pagedIDs, it.ID)
			}
		}
		if len(pagedIDs) != totalItems {
			t.Fatalf("sort=%q paged count=%d, want %d", mode, len(pagedIDs), totalItems)
		}
		for i, it := range full {
			if pagedIDs[i] != it.ID {
				t.Fatalf("sort=%q index %d: paged ID=%s, full ID=%s", mode, i, pagedIDs[i], it.ID)
			}
		}
	}

	// sortItems handles NaN/Inf VolumeNumSort and breaks ties by ID deterministically.
	nanVal := math.NaN()
	infVal := math.Inf(1)
	items := []Item{
		{ID: "id-c", Title: "Same", SeriesName: "S", VolumeNumSort: &nanVal, PublishedYear: &yr, CreatedAt: sameTS, UpdatedAt: sameTS},
		{ID: "id-a", Title: "Same", SeriesName: "S", VolumeNumSort: &infVal, PublishedYear: &yr, CreatedAt: sameTS, UpdatedAt: sameTS},
		{ID: "id-b", Title: "Same", SeriesName: "S", VolumeNumSort: nil, PublishedYear: &yr, CreatedAt: sameTS, UpdatedAt: sameTS},
	}
	for _, mode := range sortModes {
		cp := append([]Item(nil), items...)
		sortItems(cp, mode)
		if cp[0].ID != "id-a" || cp[1].ID != "id-b" || cp[2].ID != "id-c" {
			t.Fatalf("sortItems(%q) order = [%s %s %s], want [id-a id-b id-c]", mode, cp[0].ID, cp[1].ID, cp[2].ID)
		}
	}

	// FirestoreStore.ListItems handles MaxInt offset without overflow and breaks ties deterministically.
	fsStore := &FirestoreStore{
		cache: make(map[string]*fsUserSnapshot),
		snapshotLoader: func(_ context.Context, _ string) (*fsUserSnapshot, error) {
			docs := make([]fsItemDoc, 0, totalItems)
			for i := totalItems - 1; i >= 0; i-- {
				docs = append(docs, fsItemDoc{
					ID:            fmt.Sprintf("fs-%d", i),
					Title:         "Tie Book",
					SeriesName:    "Tie Series",
					PublishedYear: &yr,
					CreatedAt:     sameTS,
					UpdatedAt:     sameTS,
				})
			}
			return &fsUserSnapshot{items: docs}, nil
		},
	}
	fsCtx := WithUserID(ctx, "tie-user")
	if got, total, err := fsStore.ListItems(fsCtx, ItemFilter{Query: "tie", Offset: math.MaxInt, Limit: 2000}); err != nil || total != totalItems || len(got) != 0 {
		t.Fatalf("Firestore MaxInt offset: len=%d total=%d err=%v", len(got), total, err)
	}
	var fsWG sync.WaitGroup
	fsErr := make(chan error, 8)
	for g := 0; g < 8; g++ {
		fsWG.Add(1)
		go func(idx int) {
			defer fsWG.Done()
			mode := sortModes[idx%len(sortModes)]
			page, total, err := fsStore.ListItems(fsCtx, ItemFilter{Query: "tie", Sort: mode, Limit: 3, Offset: 2})
			if err != nil || total != totalItems || len(page) != 3 {
				fsErr <- fmt.Errorf("sort=%q len=%d total=%d err=%v", mode, len(page), total, err)
				return
			}
			if page[0].ID != "fs-2" || page[1].ID != "fs-3" || page[2].ID != "fs-4" {
				fsErr <- fmt.Errorf("sort=%q got [%s %s %s], want [fs-2 fs-3 fs-4]", mode, page[0].ID, page[1].ID, page[2].ID)
			}
		}(g)
	}
	fsWG.Wait()
	close(fsErr)
	for err := range fsErr {
		t.Error(err)
	}
}

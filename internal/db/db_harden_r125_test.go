package db

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestDBHardenR125_ValidateImportCoverURLAndCanonicalPort(t *testing.T) {
	t.Parallel()

	badURLs := []string{
		"https://example.test:0443/cover.jpg",
		"http://example.test:08080/cover.jpg",
		"https://example.test:0/cover.jpg",
		"https://example.test:65536/cover.jpg",
		"https://example.test:/cover.jpg",
		"https://example.test:abc/cover.jpg",
		"https://example.test\\evil/cover.jpg",
		"https://example.test%2fevil/cover.jpg",
		"https://example.test\x00/cover.jpg",
		"https://example.test/\xff.jpg",
		"https://user@example.test/cover.jpg",
		"https:opaque/cover.jpg",
		"javascript:alert(1)",
		"https://example.test/" + strings.Repeat("x", 2048),
	}
	for _, raw := range badURLs {
		if got, err := validateImportCoverURL(raw); err == nil {
			t.Errorf("validateImportCoverURL(%q) = (%q, nil), want error", raw, got)
		}
	}

	goodURLs := []string{
		"",
		"   ",
		"https://example.test/cover.jpg",
		"http://[::1]:8080/cover.jpg",
		"https://example.test:443/cover.jpg",
	}
	for _, raw := range goodURLs {
		if _, err := validateImportCoverURL(raw); err != nil {
			t.Errorf("validateImportCoverURL(%q) unexpected err: %v", raw, err)
		}
	}

	// resolveSQLiteFilePathFromDSN handles multi-valued mode query params and memory URIs.
	dsnCases := []struct {
		dsn    string
		wantP  string
		wantOK bool
	}{
		{"", "", false},
		{":memory:", "", false},
		{"file::memory:?cache=shared", "", false},
		{"file:///tmp/r125.db?mode=rw&mode=memory", "", false},
		{"file:/tmp/r125.db?mode=ro&mode=MEMORY", "", false},
		{"file:/tmp/r125.db?mode=rwc", "/tmp/r125.db", true},
		{"/tmp/r125.db", "/tmp/r125.db", true},
	}
	for _, tc := range dsnCases {
		p, ok := resolveSQLiteFilePathFromDSN(tc.dsn)
		if p != tc.wantP || ok != tc.wantOK {
			t.Errorf("resolveSQLiteFilePathFromDSN(%q) = (%q, %v), want (%q, %v)", tc.dsn, p, ok, tc.wantP, tc.wantOK)
		}
	}
}

func TestDBHardenR125_QuotaDailyCapAndSettingIsolationRace(t *testing.T) {
	t.Parallel()

	// Firestore tenant/key validation & catalog cache sanitization.
	for _, badUID := range []string{"", ".", "..", "a..b", "a/b", "a\\b", "a?b", "a#b", "a@b", "a%b", "bad uid", "u\nid", "u\xffid", strings.Repeat("u", 129)} {
		if isValidTenantUID(badUID) {
			t.Errorf("isValidTenantUID(%q) = true, want false", badUID)
		}
	}
	if !isValidTenantUID("tenant-r125_ok") {
		t.Fatalf("expected valid tenant UID to pass")
	}
	if err := validateTenantAndDocKey(context.Background(), "k1", "key"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("unauth validateTenantAndDocKey err = %v, want ErrUnauthorized", err)
	}
	if err := validateTenantAndDocKey(WithUserID(context.Background(), "tenant-r125"), "bad/key", "key"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad key validateTenantAndDocKey err = %v, want ErrInvalid", err)
	}

	yr := 2024
	pages := 320
	entry, key := sanitizeCatalogCacheEntry(CatalogCacheEntry{
		ISBN13:         "978-0-306-40615-7",
		Language:       "FR/../../evil",
		CoverPath:      "users/private/cover.jpg",
		CoverSourceURL: "https://example.test/private.jpg",
		PublishedYear:  &yr,
		PageCount:      &pages,
	})
	if key != "9780306406157_any" {
		t.Fatalf("catalog cache key = %q, want 9780306406157_any", key)
	}
	if entry.CoverPath != "" || entry.CoverSourceURL != "" {
		t.Fatalf("non-shared cover leaked into catalog cache entry: %+v", entry)
	}
	yr = 1999
	pages = 1
	if *entry.PublishedYear != 2024 || *entry.PageCount != 320 {
		t.Fatalf("sanitizeCatalogCacheEntry did not isolate int pointers")
	}

	// SQLite concurrent quota + daily cap rollover + settings reads/writes.
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "r125_quota.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	if err := st.SetSetting(ctx, "session_revoked_after", "1000"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}

	const (
		workers  = 20
		quotaCap = 6
		dailyCap = 4
	)
	var quotaOK, day1OK, day2OK atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			if _, ok, err := st.IncrementQuotaIfUnderLimit(ctx, "q_r125", quotaCap); err != nil {
				t.Errorf("IncrementQuotaIfUnderLimit: %v", err)
			} else if ok {
				quotaOK.Add(1)
			}
			if ok, err := st.ReserveGlobalDailyCap(ctx, "cap_r125", "2027-01-01", dailyCap); err != nil {
				t.Errorf("ReserveGlobalDailyCap day1: %v", err)
			} else if ok {
				day1OK.Add(1)
			}
			if _, err := st.GetSetting(ctx, "session_revoked_after"); err != nil {
				t.Errorf("GetSetting: %v", err)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if got := quotaOK.Load(); got != quotaCap {
		t.Fatalf("quotaOK = %d, want %d", got, quotaCap)
	}
	if got := day1OK.Load(); got != dailyCap {
		t.Fatalf("day1OK = %d, want %d", got, dailyCap)
	}

	// Next day resets daily cap cleanly under concurrency.
	start2 := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start2
			if ok, err := st.ReserveGlobalDailyCap(ctx, "cap_r125", "2027-01-02", dailyCap); err != nil {
				t.Errorf("ReserveGlobalDailyCap day2: %v", err)
			} else if ok {
				day2OK.Add(1)
			}
		}()
	}
	close(start2)
	wg.Wait()

	if got := day2OK.Load(); got != dailyCap {
		t.Fatalf("day2OK = %d, want %d", got, dailyCap)
	}
}

func TestDBHardenR125_SearchAndExportSanitizationRace(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "r125_search.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	if _, err := st.CreateItem(ctx, ItemInput{
		Title:    "Café de l'Été R125",
		Authors:  "Author R125",
		ItemType: "book",
	}); err != nil {
		t.Fatalf("CreateItem: %v", err)
	}

	// Shared cover URL strips traversal and truncates multi-byte UTF-8 cleanly.
	if got := CoverURLForItem("item/1", "shared:../dir/abcdef1234567890.jpg"); got != "/api/items/item%2F1/cover?v=abcdef123456" {
		t.Fatalf("CoverURLForItem(shared) = %q", got)
	}
	if got := CoverURLForItem("item1", "shared:.."); got != "/api/items/item1/cover" {
		t.Fatalf("CoverURLForItem(shared:..) = %q, want base URL", got)
	}
	if got := CoverURLForItem("item1", "shared:abcdefghijk\u00e9xyz.jpg"); got != "/api/items/item1/cover?v=abcdefghijk" {
		t.Fatalf("CoverURLForItem(utf8 boundary) = %q, want clean rune truncation", got)
	}

	queries := []string{
		`café "ete" ` + "\x00\x07\x7f",
		strings.Repeat("é", 150),
		"alpha beta gamma delta epsilon zeta eta theta iota kappa lambda mu nu xi",
		"!!! ??? ---",
		"bad\xffutf8\xfequery",
		`"" OR 1=1 --`,
	}

	var wg sync.WaitGroup
	for w := 0; w < 12; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j, q := range queries {
				terms := boundedSearchTerms(q)
				if len(terms) > maxSearchQueryTokens {
					t.Errorf("worker %d query %d exceeded token cap: %d", id, j, len(terms))
				}
				_ = sanitizeFTSQuery(q)
				_ = foldLatin(q)
				_ = matchesSearchTokens(Item{Title: "Café de l'Été R125"}, q)
				if _, _, err := st.ListItems(ctx, ItemFilter{Query: q, Limit: 10}); err != nil {
					t.Errorf("worker %d ListItems(%d): %v", id, j, err)
				}
			}
		}(w)
	}
	wg.Wait()
}

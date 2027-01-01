package db

import (
	"context"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

func TestDBHardenR101_ValidateImportCoverURLHardening(t *testing.T) {
	t.Parallel()

	badURLs := []string{
		"https://covers.example.test/\xff.jpg",
		"https://covers.example.test/a\u0085.jpg",
		"https://covers.example.test/a\u009f.jpg",
		"https://:443/cover.jpg",
		"https://covers.example.test:/cover.jpg",
		"https://covers.example.test:0/cover.jpg",
		"https://covers.example.test:65536/cover.jpg",
		"https://covers.example.test:99999/cover.jpg",
		`https://covers.example.test\evil/cover.jpg`,
		"https://covers.example.test%20bad/cover.jpg",
		"https://covers.example.test\u00a0/cover.jpg",
		"https://[::1%25eth0]/cover.jpg",
		"https://user@covers.example.test/cover.jpg",
		"ftp://covers.example.test/cover.jpg",
	}
	for _, bad := range badURLs {
		if _, err := validateImportCoverURL(bad); err == nil {
			t.Errorf("validateImportCoverURL(%q) = nil error, want error", bad)
		}
	}

	validURLs := []string{
		"",
		"   ",
		"https://covers.example.test/cover.jpg",
		"https://covers.example.test:443/cover.jpg?zoom=1&size=lg",
		"http://covers.example.test:8080/cover.png#frag",
		"https://[::1]:65535/cover.webp",
	}
	for _, okURL := range validURLs {
		got, err := validateImportCoverURL(okURL)
		if err != nil {
			t.Errorf("validateImportCoverURL(%q) unexpected error: %v", okURL, err)
			continue
		}
		if got != strings.TrimSpace(okURL) {
			t.Errorf("validateImportCoverURL(%q) = %q, want %q", okURL, got, strings.TrimSpace(okURL))
		}
	}

	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "import-cover-r101.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	res, err := st.BulkImportItems(ctx, []ImportItemRow{
		{Line: 1, Input: ItemInput{Title: "Bad Port", CoverSourceURL: "https://covers.example.test:70000/c.jpg"}},
		{Line: 2, Input: ItemInput{Title: "Bad UTF8", CoverSourceURL: "https://covers.example.test/\xff.jpg"}},
		{Line: 3, Input: ItemInput{Title: "Bad C1", CoverSourceURL: "https://covers.example.test/\u0085.jpg"}},
		{Line: 4, Input: ItemInput{Title: "Valid Cover", CoverSourceURL: "https://covers.example.test/ok.jpg?w=300"}},
	})
	if err != nil {
		t.Fatalf("BulkImportItems: %v", err)
	}
	if res.Summary.Total != 4 || res.Summary.Created != 1 || res.Summary.Invalid != 3 {
		t.Fatalf("summary = %+v, want total=4 created=1 invalid=3", res.Summary)
	}
	for i := 0; i < 3; i++ {
		if res.Results[i].Status != ImportStatusInvalid || res.Results[i].Reason != "invalid cover_source_url" {
			t.Errorf("row %d = %+v, want invalid cover_source_url", i, res.Results[i])
		}
	}
	if res.Results[3].Status != ImportStatusCreated {
		t.Errorf("row 3 = %+v, want created", res.Results[3])
	}
}

func TestDBHardenR101_CoverURLForItemUTF8Boundary(t *testing.T) {
	t.Parallel()

	// 11 ASCII bytes + 2-byte UTF-8 rune ("é") = 13 bytes, so byte 12 splits the rune.
	got := CoverURLForItem("item-r101", "shared:12345678901é.jpg")
	want := "/api/items/item-r101/cover?v=12345678901"
	if got != want {
		t.Fatalf("CoverURLForItem(split-utf8) = %q, want %q", got, want)
	}
	u, err := url.Parse(got)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", got, err)
	}
	if v := u.Query().Get("v"); !utf8.ValidString(v) {
		t.Fatalf("CoverURLForItem query param v is invalid UTF-8: %q", v)
	}

	// 10 ASCII bytes + 3-byte rune ("€") = 13 bytes, byte 12 splits the rune -> trims to 10 ASCII bytes.
	got3 := CoverURLForItem("item-r101", "shared:1234567890€.jpg")
	want3 := "/api/items/item-r101/cover?v=1234567890"
	if got3 != want3 {
		t.Fatalf("CoverURLForItem(split-3byte-utf8) = %q, want %q", got3, want3)
	}

	// Pure ASCII hash keeps exact 12-byte version prefix.
	gotASCII := CoverURLForItem("item-r101", "shared:abcdef0123456789.webp")
	wantASCII := "/api/items/item-r101/cover?v=abcdef012345"
	if gotASCII != wantASCII {
		t.Fatalf("CoverURLForItem(ascii) = %q, want %q", gotASCII, wantASCII)
	}
}

func TestDBHardenR101_BulkImportCoverValidationConcurrentRace(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "concurrent-import-r101.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	const workers = 12
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(id int) {
			defer wg.Done()
			res, err := st.BulkImportItems(ctx, []ImportItemRow{
				{
					Line: 1,
					Input: ItemInput{
						Title:          fmt.Sprintf("Valid %d", id),
						ISBN13:         "9780306406157",
						CoverSourceURL: "https://covers.example.test/shared.jpg",
					},
				},
				{
					Line: 2,
					Input: ItemInput{
						Title:          fmt.Sprintf("Invalid Host %d", id),
						CoverSourceURL: "https://covers.example.test:/bad.jpg",
					},
				},
			})
			if err != nil {
				t.Errorf("worker %d BulkImportItems: %v", id, err)
				return
			}
			if res.Summary.Invalid != 1 {
				t.Errorf("worker %d invalid = %d, want 1", id, res.Summary.Invalid)
			}
			if res.Summary.Created+res.Summary.DuplicateSkipped != 1 {
				t.Errorf("worker %d summary mismatch: %+v", id, res.Summary)
			}
		}(i)
	}
	wg.Wait()

	items, total, err := st.ListItems(ctx, ItemFilter{Limit: 10})
	if err != nil {
		t.Fatalf("ListItems: %v", err)
	}
	if total != 1 || len(items) != 1 {
		t.Fatalf("expected exactly 1 deduplicated item, got total=%d len=%d", total, len(items))
	}
}

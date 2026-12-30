package enrich

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestMetadataNormalizationHelpers(t *testing.T) {
	t.Run("normalizeGoogleCoverURL", func(t *testing.T) {
		cases := []struct {
			in   string
			want string
		}{
			{"", ""},
			{"   ", ""},
			{"http://books.google.com/books/content?id=123&printsec=frontcover&edge=curl", "https://books.google.com/books/content?id=123&printsec=frontcover"},
			{"  https://books.google.fr/books/content?id=456&edge=curl&img=1  ", "https://books.google.fr/books/content?id=456&img=1"},
			{"http://example.invalid/cover.jpg", "http://example.invalid/cover.jpg"},
		}
		for _, tc := range cases {
			if got := normalizeGoogleCoverURL(tc.in); got != tc.want {
				t.Errorf("normalizeGoogleCoverURL(%q) = %q, want %q", tc.in, got, tc.want)
			}
		}
	})

	t.Run("appleCountry", func(t *testing.T) {
		cases := []struct {
			lang string
			want string
		}{
			{"en", "us"},
			{" EN ", "us"},
			{"nl", "nl"},
			{"es", "es"},
			{"fr", "fr"},
			{"", "fr"},
			{"de", "fr"},
		}
		for _, tc := range cases {
			if got := appleCountry(tc.lang); got != tc.want {
				t.Errorf("appleCountry(%q) = %q, want %q", tc.lang, got, tc.want)
			}
		}
	})

	t.Run("primaryAuthor", func(t *testing.T) {
		cases := []struct {
			in   string
			want string
		}{
			{"", ""},
			{"   ", ""},
			{"Collectif", ""},
			{"  collectif, Author Two  ", ""},
			{"Author One, Author Two", "Author One"},
			{"  Solo Author  ", "Solo Author"},
		}
		for _, tc := range cases {
			if got := primaryAuthor(tc.in); got != tc.want {
				t.Errorf("primaryAuthor(%q) = %q, want %q", tc.in, got, tc.want)
			}
		}
	})

	t.Run("upgradeAppleArtwork", func(t *testing.T) {
		cases := []struct {
			in   string
			want string
		}{
			{"", ""},
			{"   ", ""},
			{"https://example.invalid/image/100x100bb.jpg", "https://example.invalid/image/600x600bb.jpg"},
			{"  https://example.invalid/image/60x60bb.png  ", "https://example.invalid/image/600x600bb.png"},
			{"https://example.invalid/image/original.webp", "https://example.invalid/image/original.webp"},
		}
		for _, tc := range cases {
			if got := upgradeAppleArtwork(tc.in); got != tc.want {
				t.Errorf("upgradeAppleArtwork(%q) = %q, want %q", tc.in, got, tc.want)
			}
		}
	})

	t.Run("cleanAppleDescription and cleanSearchTitle", func(t *testing.T) {
		gotDesc := cleanAppleDescription("<p>Line 1<br />Line 2<br/>Line 3<br>Line 4</p><p><b>Bold</b> end</p>")
		if strings.ContainsAny(gotDesc, "<>") {
			t.Fatalf("expected HTML tags stripped, got %q", gotDesc)
		}
		if !strings.Contains(gotDesc, "Line 1\nLine 2\nLine 3\nLine 4") || !strings.Contains(gotDesc, "Bold end") {
			t.Fatalf("unexpected cleaned apple description: %q", gotDesc)
		}

		titleCases := []struct {
			in   string
			want string
		}{
			{"  Example Book (copy 2)  ", "Example Book"},
			{"Album Title (partiel)", "Album Title"},
			{"Album Title (partially obscured)", "Album Title"},
			{"Series - Tome 4 - The Quest", "Series The Quest"},
			{"Series : vol. 12", "Series"},
		}
		for _, tc := range titleCases {
			if got := cleanSearchTitle(tc.in); got != tc.want {
				t.Errorf("cleanSearchTitle(%q) = %q, want %q", tc.in, got, tc.want)
			}
		}
	})

	t.Run("orderedWikiLangs", func(t *testing.T) {
		cases := []struct {
			in   string
			want []string
		}{
			{"", []string{"fr", "en", "nl"}},
			{"en", []string{"en", "fr", "nl"}},
			{"  NL  ", []string{"nl", "fr", "en"}},
			{"de", []string{"de", "fr", "en", "nl"}},
			{"fra", []string{"fr", "en", "nl"}},
			{"12", []string{"fr", "en", "nl"}},
		}
		for _, tc := range cases {
			if got := orderedWikiLangs(tc.in); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("orderedWikiLangs(%q) = %v, want %v", tc.in, got, tc.want)
			}
		}
	})

	t.Run("extractOLDescription and extractYear", func(t *testing.T) {
		if got := extractOLDescription("  Line 1\r\n\r\n\r\nLine 2  "); got != "Line 1\n\nLine 2" {
			t.Errorf("unexpected string description: %q", got)
		}
		if got := extractOLDescription(map[string]any{"value": "  Nested desc  "}); got != "Nested desc" {
			t.Errorf("unexpected map description: %q", got)
		}
		if got := extractOLDescription(map[string]any{"value": 42}); got != "" {
			t.Errorf("expected empty for non-string map value, got %q", got)
		}
		if got := extractOLDescription(nil); got != "" {
			t.Errorf("expected empty for nil, got %q", got)
		}

		if yr := extractYear("Published in 1998, Paris"); yr == nil || *yr != 1998 {
			t.Fatalf("expected 1998, got %v", yr)
		}
		if yr := extractYear("2024-05-01"); yr == nil || *yr != 2024 {
			t.Fatalf("expected 2024, got %v", yr)
		}
		for _, bad := range []string{"", "no year", "0999", "2150", "12345"} {
			if yr := extractYear(bad); yr != nil {
				t.Errorf("extractYear(%q) = %v, want nil", bad, *yr)
			}
		}
	})
}

func TestVolumeMatchingOverlapAndBlockedIPs(t *testing.T) {
	t.Run("tokenOverlapScore", func(t *testing.T) {
		if got := tokenOverlapScore("", "anything"); got != 0 {
			t.Fatalf("empty tokens should score 0, got %d", got)
		}
		if got := tokenOverlapScore("la de du", "la de du"); got != 0 {
			t.Fatalf("short (<3 char) tokens should be ignored, got %d", got)
		}
		if got := tokenOverlapScore("shadow empire", "the shadow chronicles"); got != 10 {
			t.Fatalf("half overlap score = %d, want 10", got)
		}
		if got := tokenOverlapScore("shadow empire", "empire of the shadow"); got != 20 {
			t.Fatalf("full overlap score = %d, want 20", got)
		}
	})

	t.Run("isAllDigits and titleMatchesVolume", func(t *testing.T) {
		if isAllDigits("") || isAllDigits("1a") || !isAllDigits("012") {
			t.Fatalf("unexpected isAllDigits results")
		}
		cases := []struct {
			title string
			vol   string
			want  bool
		}{
			{"", "1", false},
			{"series t1", "", false},
			{"series t01 - start", "1", true},
			{"series tome1 - start", "01", true},
			{"series vol1", "1", true},
			{"series 10", "1", false},
			{"series 1959", "1", false},
			{"series 1-2", "1", false},
			{"series 1/2", "2", false},
			{"series 1 bis", "1", false},
			{"series 1 ter", "1", false},
			{"series 1 quater", "1", false},
			{"series 1-2", "1-2", true},
			{"series hs1 special", "hs1", true},
			{"series hs10 special", "hs1", false},
			{"series iv", "iv", true},
			{"series iva", "iv", false},
			{"series x1", "1", false},
		}
		for _, tc := range cases {
			if got := titleMatchesVolume(tc.title, tc.vol); got != tc.want {
				t.Errorf("titleMatchesVolume(%q, %q) = %v, want %v", tc.title, tc.vol, got, tc.want)
			}
		}
	})

	t.Run("isBlockedIP", func(t *testing.T) {
		if !isBlockedIP(nil) {
			t.Fatal("nil IP must be blocked")
		}
		blocked := []string{
			"127.0.0.1",
			"10.0.0.1",
			"172.16.0.1",
			"192.168.1.1",
			"169.254.169.254",
			"100.64.0.1",
			"0.0.0.0",
			"224.0.0.1",
			"192.0.2.1",
			"198.51.100.1",
			"203.0.113.1",
			"::1",
			"fc00::1",
			"2001:db8::1",
		}
		for _, raw := range blocked {
			if !isBlockedIP(net.ParseIP(raw)) {
				t.Errorf("expected IP %s to be blocked", raw)
			}
		}
		if isBlockedIP(net.ParseIP("8.8.8.8")) {
			t.Error("expected public IP 8.8.8.8 to be allowed")
		}
	})

	t.Run("rankAndDedup gates unrelated and caps at 6", func(t *testing.T) {
		q := SearchQuery{Title: "Shadow Empire", Author: "Author Example", Language: "en"}
		cands := []MetadataCandidate{
			{Source: "google_books", Title: "Unrelated Cookbook", Authors: "Other"},
			{Source: "google_books", Title: "Shadow Empire", Authors: "Author Example", Language: "en", CoverURL: "https://example.invalid/1.jpg", Summary: "Plot"},
			{Source: "google_books", Title: "Shadow Empire", Authors: "Author Example"}, // duplicate key -> dropped
			{Source: "open_library", Title: "Shadow Empire Vol 1", Authors: "Author Example"},
			{Source: "apple_books", Title: "Shadow Empire Vol 2", Authors: "Author Example"},
			{Source: "wikipedia_en", Title: "Shadow Empire Vol 3", Authors: "Author Example"},
			{Source: "google_books", Title: "Shadow Empire Vol 4", Authors: "Author Example"},
			{Source: "open_library", Title: "Shadow Empire Vol 5", Authors: "Author Example"},
			{Source: "apple_books", Title: "Shadow Empire Vol 6", Authors: "Author Example"},
		}
		got := rankAndDedup(q, cands)
		if len(got) != 6 {
			t.Fatalf("expected 6 ranked results, got %d", len(got))
		}
		if got[0].Title != "Shadow Empire" || got[0].Source != "google_books" {
			t.Fatalf("expected exact complete match first, got %+v", got[0])
		}
		for _, c := range got {
			if c.Title == "Unrelated Cookbook" {
				t.Fatalf("unrelated candidate should have been filtered out")
			}
		}
	})
}

func TestBatchSleepContextAndNilGuards(t *testing.T) {
	// Default timer sleep completes normally.
	if err := sleepEnrichWithContext(context.Background(), time.Millisecond, nil); err != nil {
		t.Fatalf("unexpected sleep error: %v", err)
	}

	// Default timer sleep stops promptly on cancellation.
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(10 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	if err := sleepEnrichWithContext(ctx, 5*time.Second, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("sleepEnrichWithContext did not cancel promptly")
	}

	// Pre-canceled context never invokes custom sleepFn.
	called := false
	preCanceled, cancelPre := context.WithCancel(context.Background())
	cancelPre()
	err := sleepEnrichWithContext(preCanceled, time.Millisecond, func(_ context.Context, _ time.Duration) error {
		called = true
		return nil
	})
	if !errors.Is(err, context.Canceled) || called {
		t.Fatalf("expected immediate context.Canceled without calling sleepFn, err=%v called=%v", err, called)
	}

	// RunBatchSearch handles nil ctx and nil fn cleanly.
	var nilCtx context.Context
	sum := RunBatchSearch(nilCtx, []SearchQuery{{Title: "X"}}, nil, BatchEnrichOptions{})
	if sum.FailedItems != 1 || sum.SucceededItems != 0 || sum.Results[0].Err == nil {
		t.Fatalf("expected failed item for nil fn, got %+v", sum)
	}

	// Sleep error aborts retry loop and preserves sleep error.
	sleepErr := errors.New("sleep aborted")
	sum2 := RunBatchSearch(context.Background(), []SearchQuery{{Title: "RetryFail"}}, func(_ context.Context, _ SearchQuery) ([]MetadataCandidate, error) {
		return nil, ErrTransientEnrich
	}, BatchEnrichOptions{
		MaxAttempts: 3,
		BaseDelay:   time.Millisecond,
		MaxDelay:    5 * time.Millisecond,
		Sleep:       func(_ context.Context, _ time.Duration) error { return sleepErr },
	})
	if sum2.FailedItems != 1 || !errors.Is(sum2.Results[0].Err, sleepErr) || sum2.Results[0].Attempts != 1 {
		t.Fatalf("expected sleep error abort after 1 attempt, got %+v", sum2.Results[0])
	}
}

func TestOpenLibraryFetchByISBNAndClientEmptyQueriesAnd429(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/isbn/9780306406157.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"title": "Sample Edition",
				"subtitle": "Sub",
				"publishers": ["Example Press"],
				"publish_date": "May 2019",
				"number_of_pages": 240,
				"isbn_10": ["0306406152"],
				"isbn_13": ["9780306406157"],
				"works": [{"key": "/works/OL123W"}]
			}`))
		case "/works/OL123W.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"description": {"value": "Work-level summary"}}`))
		case "/search.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"docs": [{"title": "Sample Edition", "cover_i": 999}]}`))
		case "/isbn/0000000000.json":
			w.WriteHeader(http.StatusNotFound)
		case "/isbn/1111111111.json":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{bad`))
		default:
			w.WriteHeader(http.StatusTooManyRequests)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	ol := &OpenLibraryClient{BaseURL: srv.URL, CoverBaseURL: srv.URL, HTTPClient: srv.Client()}

	// Full ISBN edition fetch falls back to work description and augments with searchDocs when no cover ID is in edition.
	cands, err := ol.Search(ctx, SearchQuery{ISBN: "978-0-306-40615-7", Title: "Sample Edition"})
	if err != nil {
		t.Fatalf("OpenLibrary Search by ISBN failed: %v", err)
	}
	if len(cands) < 1 || cands[0].Summary != "Work-level summary" || cands[0].PublishedYear == nil || *cands[0].PublishedYear != 2019 {
		t.Fatalf("unexpected OpenLibrary ISBN candidate: %+v", cands)
	}
	if cands[0].PageCount == nil || *cands[0].PageCount != 240 || cands[0].Publisher != "Example Press" {
		t.Fatalf("unexpected OpenLibrary edition metadata: %+v", cands[0])
	}

	// Non-OK status and malformed JSON in fetchByISBN return errors cleanly.
	if _, err := ol.fetchByISBN(ctx, srv.URL, srv.URL, "0000000000"); err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Fatalf("expected HTTP 404 error, got %v", err)
	}
	if _, err := ol.fetchByISBN(ctx, srv.URL, srv.URL, "1111111111"); err == nil {
		t.Fatal("expected JSON decode error from fetchByISBN")
	}

	// Empty queries short-circuit without HTTP calls.
	gb := &GoogleBooksClient{BaseURL: srv.URL, HTTPClient: srv.Client()}
	ab := &AppleBooksClient{BaseURL: srv.URL, HTTPClient: srv.Client()}
	wiki := &WikipediaClient{BaseURLTemplate: srv.URL + "/%s", HTTPClient: srv.Client()}

	if got, err := gb.Search(ctx, SearchQuery{}); err != nil || got != nil {
		t.Fatalf("expected empty GoogleBooks result, got %v %v", got, err)
	}
	if got, err := ab.Search(ctx, SearchQuery{}); err != nil || got != nil {
		t.Fatalf("expected empty AppleBooks result, got %v %v", got, err)
	}
	if got, err := ol.Search(ctx, SearchQuery{}); err != nil || got != nil {
		t.Fatalf("expected empty OpenLibrary result, got %v %v", got, err)
	}
	if got, err := wiki.Search(ctx, SearchQuery{}); err != nil || got != nil {
		t.Fatalf("expected empty Wikipedia result, got %v %v", got, err)
	}

	// HTTP 429 error strings match retry classification contract.
	if _, err := gb.Search(ctx, SearchQuery{Title: "RateLimited"}); err == nil || !isRetryableEnrichError(ctx, err) {
		t.Fatalf("expected retryable GoogleBooks 429 error, got %v", err)
	}
	if _, err := ab.Search(ctx, SearchQuery{Title: "RateLimited"}); err == nil || !isRetryableEnrichError(ctx, err) {
		t.Fatalf("expected retryable AppleBooks 429 error, got %v", err)
	}
}

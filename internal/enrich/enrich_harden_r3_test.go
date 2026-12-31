package enrich

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/gif"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/aiclient"
	"github.com/jpaquay/shelfbox/internal/db"
	"google.golang.org/genai"
)

type nilItemStore struct {
	db.Store
}

func (n nilItemStore) GetItem(_ context.Context, _ string) (*db.Item, error) {
	return nil, nil
}

func TestEnrichHardenR3_URLAndRedirectBounds(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{name: "empty", raw: "", want: ""},
		{name: "hostless port", raw: "https://:8080/cover.jpg", want: ""},
		{name: "control char newline", raw: "https://example.com/a\nb.jpg", want: ""},
		{name: "control char null", raw: "https://example.com/a\x00b.jpg", want: ""},
		{name: "control char del", raw: "https://example.com/a\x7fb.jpg", want: ""},
		{name: "oversized url", raw: "https://example.com/" + strings.Repeat("a", maxEnrichURLBytes), want: ""},
		{name: "valid https", raw: "https://example.com/cover.jpg", want: "https://example.com/cover.jpg"},
	}
	for _, tc := range cases {
		if got := sanitizeCoverURL(tc.raw); got != tc.want {
			t.Fatalf("%s: sanitizeCoverURL(%q) = %q, want %q", tc.name, tc.raw, got, tc.want)
		}
	}

	svc := NewService(nil, t.TempDir(), "", "")
	for _, bad := range []string{
		"https://:8080/cover.jpg",
		"https://example.com/a\rb.jpg",
		"https://example.com/" + strings.Repeat("x", maxEnrichURLBytes),
	} {
		if _, err := svc.DownloadAndCacheCover(context.Background(), "item-1", bad); err == nil {
			t.Fatalf("expected DownloadAndCacheCover to reject %q", bad)
		}
	}

	ssrfClient := newSSRFSafeClient(0)
	checkRedir := ssrfClient.CheckRedirect
	if checkRedir == nil {
		t.Fatal("expected CheckRedirect to be configured")
	}
	for _, target := range []string{
		"https://:443/x.jpg",
		"http://127.0.0.1/x.jpg",
		"http://169.254.169.254/latest/meta-data/",
		"http://[::1]/x.jpg",
		"https://example.com/" + strings.Repeat("z", maxEnrichURLBytes),
	} {
		req, _ := http.NewRequest(http.MethodGet, target, nil)
		if err := checkRedir(req, []*http.Request{req}); err == nil {
			t.Fatalf("expected CheckRedirect to block %q", target)
		}
	}
}

func TestEnrichHardenR3_ProviderNilGuardsAndMalformedMetadata(t *testing.T) {
	var (
		nilGB   *GoogleBooksClient
		nilOL   *OpenLibraryClient
		nilAB   *AppleBooksClient
		nilWiki *WikipediaClient
		nilCtx  context.Context
	)
	if c, err := nilGB.Search(nilCtx, SearchQuery{Title: "A"}); err != nil || c != nil {
		t.Fatalf("nil GoogleBooksClient: got %v, %v", c, err)
	}
	if c, err := nilOL.Search(nilCtx, SearchQuery{Title: "A"}); err != nil || c != nil {
		t.Fatalf("nil OpenLibraryClient: got %v, %v", c, err)
	}
	if c, err := nilAB.Search(nilCtx, SearchQuery{Title: "A"}); err != nil || c != nil {
		t.Fatalf("nil AppleBooksClient: got %v, %v", c, err)
	}
	if c, err := nilWiki.Search(nilCtx, SearchQuery{Title: "A"}); err != nil || c != nil {
		t.Fatalf("nil WikipediaClient: got %v, %v", c, err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/books/v1/volumes"):
			_, _ = w.Write([]byte(`{
				"items": [{
					"volumeInfo": {
						"title": "Dune",
						"industryIdentifiers": [
							{"type": "ISBN_13", "identifier": "978-0-441-17271-9"},
							{"type": "ISBN_13", "identifier": "invalid"},
							{"type": "ISBN_10", "identifier": "0441172717"},
							{"type": "ISBN_10", "identifier": "bad"}
						]
					}
				}]
			}`))
		case r.URL.Path == "/isbn/9780441172719.json":
			_, _ = w.Write([]byte(`{
				"title": "Dune",
				"isbn_13": ["not-an-isbn", "9780441172719"],
				"isbn_10": ["bad", "0441172717"],
				"covers": [-1, 0, 12345],
				"works": [{"key": "/works/OL1W/extra"}]
			}`))
		case strings.HasPrefix(r.URL.Path, "/works/"):
			w.WriteHeader(http.StatusInternalServerError)
		case strings.HasPrefix(r.URL.Path, "/fr/w/api.php"):
			_, _ = w.Write([]byte(`["Dune", ["..", "Dune (roman)"]]`))
		case strings.HasPrefix(r.URL.Path, "/fr/api/rest_v1/page/summary/Dune"):
			_, _ = w.Write([]byte(`{
				"title": "Dune (roman)",
				"description": "roman de science-fiction",
				"extract": "Un roman classique de science-fiction.",
				"originalimage": {"source": "https://upload.example.org/cover.svg?width=400"},
				"thumbnail": {"source": "https://upload.example.org/cover.jpg"}
			}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	gb := &GoogleBooksClient{BaseURL: srv.URL, HTTPClient: srv.Client()}
	gbCands, err := gb.Search(context.Background(), SearchQuery{ISBN: "9780441172719"})
	if err != nil || len(gbCands) != 1 {
		t.Fatalf("GoogleBooks Search: cands=%+v err=%v", gbCands, err)
	}
	if gbCands[0].ISBN13 != "9780441172719" || gbCands[0].ISBN10 != "0441172717" {
		t.Fatalf("expected valid ISBNs preserved despite trailing invalid entries, got %+v", gbCands[0])
	}

	ol := &OpenLibraryClient{BaseURL: srv.URL, CoverBaseURL: srv.URL, HTTPClient: srv.Client()}
	olCands, err := ol.Search(context.Background(), SearchQuery{ISBN: "9780441172719", Title: "Dune"})
	if err != nil || len(olCands) != 1 {
		t.Fatalf("OpenLibrary Search: cands=%+v err=%v", olCands, err)
	}
	if olCands[0].ISBN13 != "9780441172719" || olCands[0].ISBN10 != "0441172717" {
		t.Fatalf("expected OpenLibrary to skip malformed leading ISBNs, got %+v", olCands[0])
	}
	if !strings.Contains(olCands[0].CoverURL, "/b/id/12345-L.jpg") {
		t.Fatalf("expected OpenLibrary to skip -1/0 placeholder covers, got %q", olCands[0].CoverURL)
	}
	for _, badKey := range []string{"/works/..", "/works/%2e%2e", "/works/OL1W/extra", "/works/" + strings.Repeat("A", 130), "/works/OL1W\n"} {
		if got := ol.fetchWorkDescription(context.Background(), srv.URL, badKey); got != "" {
			t.Fatalf("expected bad workKey %q rejected, got %q", badKey, got)
		}
	}

	wiki := &WikipediaClient{BaseURLTemplate: srv.URL + "/%s", HTTPClient: srv.Client()}
	if _, err := wiki.fetchSummary(context.Background(), srv.URL+"/fr", ".."); err == nil {
		t.Fatal("expected traversal pageTitle '..' to be rejected")
	}
	if _, err := wiki.fetchSummary(context.Background(), srv.URL+"/fr", "."); err == nil {
		t.Fatal("expected traversal pageTitle '.' to be rejected")
	}
	if !isSVGURL("https://upload.example.org/x.svg?width=200") || isSVGURL("https://upload.example.org/x.jpg") {
		t.Fatal("isSVGURL failed to handle query string correctly")
	}
	wikiCands, err := wiki.Search(context.Background(), SearchQuery{Title: "Dune", Language: "fr"})
	if err != nil || len(wikiCands) != 1 {
		t.Fatalf("Wikipedia Search: cands=%+v err=%v", wikiCands, err)
	}
	if wikiCands[0].CoverURL != "https://upload.example.org/cover.jpg" {
		t.Fatalf("expected SVG-with-query originalimage to fall back to jpg thumbnail, got %q", wikiCands[0].CoverURL)
	}
}

func TestEnrichHardenR3_BoundsNilStoreAndFactory(t *testing.T) {
	badYearLow := 500
	badYearHigh := 2500
	badPages := -10
	ranked := rankAndDedup(SearchQuery{Title: "Sample"}, []MetadataCandidate{
		{Source: "google_books", Title: "Sample", PublishedYear: &badYearLow, PageCount: &badPages},
		{Source: "open_library", Title: "Sample", PublishedYear: &badYearHigh},
	})
	if len(ranked) != 2 {
		t.Fatalf("expected 2 ranked candidates, got %d", len(ranked))
	}
	for _, c := range ranked {
		if c.PublishedYear != nil || c.PageCount != nil {
			t.Fatalf("expected out-of-range year/pages stripped, got %+v", c)
		}
	}

	svc := NewService(nilItemStore{}, t.TempDir(), "", "")
	if err := svc.EnrichItem(context.Background(), "missing"); err == nil || !strings.Contains(err.Error(), "item not found") {
		t.Fatalf("expected item not found error for nil store item, got %v", err)
	}

	fallback := &GeminiSummaryFallback{
		clientFactory: func(_ context.Context, _ aiclient.Target) (*genai.Client, error) {
			return nil, nil
		},
	}
	syntheticKey := strings.Repeat("k", 24)
	if _, err := fallback.FetchSummaryForTarget(context.Background(), SearchQuery{Title: "Book"}, aiclient.ForAPIKey(syntheticKey), ""); err == nil || !strings.Contains(err.Error(), "nil") {
		t.Fatalf("expected nil client error from factory, got %v", err)
	}

	// Valid small GIF re-encodes cleanly; mismatched/oversized GIF fails bounds check.
	pal := image.NewPaletted(image.Rect(0, 0, 12, 12), color.Palette{color.Black, color.White})
	var gifBuf bytes.Buffer
	if err := gif.EncodeAll(&gifBuf, &gif.GIF{
		Image:  []*image.Paletted{pal},
		Delay:  []int{1},
		Config: image.Config{Width: 12, Height: 12},
	}); err != nil {
		t.Fatalf("gif.EncodeAll: %v", err)
	}
	out, outExt, outMime, err := compressAndSanitizeCover(gifBuf.Bytes(), ".gif", "image/gif")
	if err != nil || len(out) == 0 || outExt != ".gif" || outMime != "image/gif" {
		t.Fatalf("expected valid GIF sanitize to succeed, got len=%d ext=%q mime=%q err=%v", len(out), outExt, outMime, err)
	}
}

func TestEnrichHardenR3_ConcurrentSearchAndCancelRace(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/books/v1/volumes"):
			_, _ = w.Write([]byte(`{"items":[{"volumeInfo":{"title":"Test Book","authors":["A"],"publishedDate":"2020"}}]}`))
		case strings.HasPrefix(r.URL.Path, "/search.json"):
			_, _ = w.Write([]byte(`{"docs":[{"title":"Test Book","author_name":["A"],"first_publish_year":2020}]}`))
		case strings.HasPrefix(r.URL.Path, "/search"):
			_, _ = w.Write([]byte(`{"resultCount":1,"results":[{"trackName":"Test Book","artistName":"A","releaseDate":"2020-01-01"}]}`))
		default:
			_, _ = w.Write([]byte(`["Test Book",[]]`))
		}
	}))
	defer srv.Close()

	svc := NewService(nil, t.TempDir(), "", "")
	svc.GoogleBooks = &GoogleBooksClient{BaseURL: srv.URL, HTTPClient: srv.Client()}
	svc.OpenLibrary = &OpenLibraryClient{BaseURL: srv.URL, CoverBaseURL: srv.URL, HTTPClient: srv.Client()}
	svc.AppleBooks = &AppleBooksClient{BaseURL: srv.URL, HTTPClient: srv.Client()}
	svc.Wikipedia = &WikipediaClient{BaseURLTemplate: srv.URL + "/%s", HTTPClient: srv.Client()}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if got := svc.SearchMatches(canceled, SearchQuery{Title: "Test Book"}); len(got) != 0 {
		t.Fatalf("expected empty result on canceled ctx, got %d", len(got))
	}

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sum := svc.BatchSearchMatches(context.Background(), []SearchQuery{{Title: "Test Book"}}, BatchEnrichOptions{
				MaxAttempts: 2,
				MaxWorkers:  2,
				Sleep:       func(_ context.Context, _ time.Duration) error { return nil },
			})
			if sum.SucceededItems != 1 || sum.FailedItems != 0 {
				errs <- errors.New("unexpected batch summary")
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

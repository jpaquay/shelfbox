package enrich

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jpaquay/shelfbox/internal/aiclient"
	"github.com/jpaquay/shelfbox/internal/db"
	"google.golang.org/genai"
)

func TestEnrichmentDecodeBoundedJSONAndMalformedPayloads(t *testing.T) {
	t.Run("rejects oversized, empty, malformed, and trailing JSON", func(t *testing.T) {
		var dst map[string]any
		cases := []struct {
			name  string
			body  string
			limit int64
		}{
			{"empty", "   \n\t ", 64},
			{"oversized", `{"a":"` + strings.Repeat("x", 100) + `"}`, 32},
			{"malformed", `{bad`, 64},
			{"trailing object", `{"a":1} {"b":2}`, 64},
			{"trailing garbage", `{"a":1} garbage`, 64},
		}
		for _, tc := range cases {
			if err := decodeBoundedJSON(strings.NewReader(tc.body), tc.limit, &dst); err == nil {
				t.Errorf("%s: expected error, got nil", tc.name)
			}
		}
		if err := decodeBoundedJSON(nil, 64, &dst); err == nil {
			t.Fatal("nil reader: expected error")
		}
		if err := decodeBoundedJSON(strings.NewReader(`  {"ok":true}  `), 64, &dst); err != nil {
			t.Fatalf("valid payload rejected: %v", err)
		}
	})

	t.Run("all clients reject trailing garbage and oversized bodies", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/oversize/books/v1/volumes":
				_, _ = w.Write([]byte(`{"items":[{"volumeInfo":{"title":"` + strings.Repeat("a", (2<<20)+64) + `"}}]}`))
			case "/oversize/search.json":
				_, _ = w.Write([]byte(`{"docs":[{"title":"` + strings.Repeat("a", (2<<20)+64) + `"}]}`))
			case "/oversize/search":
				_, _ = w.Write([]byte(`{"results":[{"trackName":"` + strings.Repeat("a", (2<<20)+64) + `"}]}`))
			case "/oversize/fr/w/api.php", "/oversize/en/w/api.php", "/oversize/nl/w/api.php":
				_, _ = w.Write([]byte(`["q",["` + strings.Repeat("a", (512<<10)+64) + `"]]`))
			case "/trailing/books/v1/volumes":
				_, _ = w.Write([]byte(`{"items":[]} trailing`))
			case "/trailing/search.json":
				_, _ = w.Write([]byte(`{"docs":[]} trailing`))
			case "/trailing/search":
				_, _ = w.Write([]byte(`{"results":[]} trailing`))
			case "/trailing/fr/w/api.php", "/trailing/en/w/api.php", "/trailing/nl/w/api.php":
				_, _ = w.Write([]byte(`["q",[]] trailing`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		ctx := context.Background()
		for _, mode := range []string{"oversize", "trailing"} {
			base := srv.URL + "/" + mode
			gb := &GoogleBooksClient{BaseURL: base, HTTPClient: srv.Client()}
			if _, err := gb.Search(ctx, SearchQuery{Title: "Dune"}); err == nil {
				t.Errorf("%s google books: expected error", mode)
			}
			ol := &OpenLibraryClient{BaseURL: base, HTTPClient: srv.Client()}
			if _, err := ol.Search(ctx, SearchQuery{Title: "Dune"}); err == nil {
				t.Errorf("%s open library: expected error", mode)
			}
			ab := &AppleBooksClient{BaseURL: base, HTTPClient: srv.Client()}
			if _, err := ab.Search(ctx, SearchQuery{Title: "Dune"}); err == nil {
				t.Errorf("%s apple books: expected error", mode)
			}
			wiki := &WikipediaClient{BaseURLTemplate: base + "/%s", HTTPClient: srv.Client()}
			if _, err := wiki.Search(ctx, SearchQuery{Title: "Dune", Language: "fr"}); err == nil {
				t.Errorf("%s wikipedia: expected error", mode)
			}
		}
	})
}

func TestEnrichmentFieldBoundsURLSanitizationAndCandidateCaps(t *testing.T) {
	longTitle := strings.Repeat("é", 450)
	longAuthor := `Author\u0000\u0007 ` + strings.Repeat("z", 400)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/books/v1/volumes"):
			var items strings.Builder
			for i := 0; i < 30; i++ {
				if i > 0 {
					items.WriteByte(',')
				}
				fmt.Fprintf(&items, `{"volumeInfo":{"title":"%s %d","authors":["%s"],"pageCount":9999999,"imageLinks":{"thumbnail":"javascript:alert(1)"}}}`, longTitle, i, longAuthor)
			}
			_, _ = w.Write([]byte(`{"items":[` + items.String() + `]}`))
		case strings.HasPrefix(r.URL.Path, "/search.json"):
			var docs strings.Builder
			for i := 0; i < 30; i++ {
				if i > 0 {
					docs.WriteByte(',')
				}
				fmt.Fprintf(&docs, `{"title":"%s %d","author_name":["%s"],"number_of_pages_median":500000}`, longTitle, i, longAuthor)
			}
			_, _ = w.Write([]byte(`{"docs":[` + docs.String() + `]}`))
		case strings.HasPrefix(r.URL.Path, "/search"):
			var results strings.Builder
			for i := 0; i < 30; i++ {
				if i > 0 {
					results.WriteByte(',')
				}
				fmt.Fprintf(&results, `{"trackName":"%s %d","artistName":"%s","artworkUrl100":"file:///etc/passwd"}`, longTitle, i, longAuthor)
			}
			_, _ = w.Write([]byte(`{"results":[` + results.String() + `]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	gbCands, err := (&GoogleBooksClient{BaseURL: srv.URL, HTTPClient: srv.Client()}).Search(ctx, SearchQuery{Title: "Test"})
	if err != nil {
		t.Fatalf("google books search: %v", err)
	}
	if len(gbCands) != maxEnrichCandidatesPerSource {
		t.Fatalf("google books expected %d capped candidates, got %d", maxEnrichCandidatesPerSource, len(gbCands))
	}
	if utf8.RuneCountInString(gbCands[0].Title) > maxEnrichTitleRunes || gbCands[0].PageCount != nil || gbCands[0].CoverURL != "" {
		t.Fatalf("google books bounds failed: len=%d page=%v cover=%q", utf8.RuneCountInString(gbCands[0].Title), gbCands[0].PageCount, gbCands[0].CoverURL)
	}
	if strings.ContainsAny(gbCands[0].Authors, "\x00\x07") {
		t.Fatalf("expected control chars stripped from authors: %q", gbCands[0].Authors)
	}

	olCands, err := (&OpenLibraryClient{BaseURL: srv.URL, HTTPClient: srv.Client()}).Search(ctx, SearchQuery{Title: "Test"})
	if err != nil {
		t.Fatalf("open library search: %v", err)
	}
	if len(olCands) != maxEnrichCandidatesPerSource || olCands[0].PageCount != nil {
		t.Fatalf("open library bounds failed: len=%d page=%v", len(olCands), olCands[0].PageCount)
	}

	abCands, err := (&AppleBooksClient{BaseURL: srv.URL, HTTPClient: srv.Client()}).Search(ctx, SearchQuery{Title: "Test"})
	if err != nil {
		t.Fatalf("apple books search: %v", err)
	}
	if len(abCands) != maxEnrichCandidatesPerSource || abCands[0].CoverURL != "" {
		t.Fatalf("apple books bounds failed: len=%d cover=%q", len(abCands), abCands[0].CoverURL)
	}

	// sanitizeCoverURL strips unsafe schemes and oversized URLs.
	for _, bad := range []string{
		"javascript:alert(1)",
		"data:image/png;base64,abc",
		"file:///etc/passwd",
		"https://user:pass@example.com/a.jpg",
		"https://example.com/" + strings.Repeat("a", maxEnrichURLBytes),
	} {
		if got := sanitizeCoverURL(bad); got != "" {
			t.Errorf("sanitizeCoverURL(%q) = %q, want empty", bad, got)
		}
	}
	if got := sanitizeCoverURL("https://example.com/cover.jpg"); got != "https://example.com/cover.jpg" {
		t.Errorf("expected valid cover URL kept, got %q", got)
	}
}

func TestEnrichmentTimeoutPropagationNilClientsAndConcurrentStopRace(t *testing.T) {
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(300 * time.Millisecond):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`["q",[]]`))
		case <-r.Context().Done():
		}
	}))
	defer slowSrv.Close()

	// Wikipedia.Search must return timeout error instead of swallowing it as (nil, nil).
	wiki := &WikipediaClient{BaseURLTemplate: slowSrv.URL + "/%s"} // also exercises nil HTTPClient fallback
	timeoutCtx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	if _, err := wiki.Search(timeoutCtx, SearchQuery{Title: "Slow Book", Language: "en"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded from Wikipedia.Search, got %v", err)
	}

	// Service with nil sub-clients must never panic.
	svc := &Service{stopCh: make(chan struct{})}
	cands, hadErr := svc.searchMatchesWithStatus(context.Background(), SearchQuery{Title: "Dune"})
	if len(cands) != 0 || hadErr {
		t.Fatalf("expected empty result with no error for nil sub-clients, got cands=%d err=%v", len(cands), hadErr)
	}

	// Concurrent Stop() calls must be race-free and never panic.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			svc.Stop()
		}()
	}
	wg.Wait()

	// Concurrent Google/OpenLibrary/Apple/Wikipedia searches with nil HTTPClient fallback under -race.
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/books/v1/volumes"):
			_, _ = w.Write([]byte(`{"items":[{"volumeInfo":{"title":"Dune","authors":["Frank Herbert"]}}]}`))
		case strings.HasPrefix(r.URL.Path, "/search.json"):
			_, _ = w.Write([]byte(`{"docs":[{"title":"Dune","author_name":["Frank Herbert"]}]}`))
		case strings.HasPrefix(r.URL.Path, "/search"):
			_, _ = w.Write([]byte(`{"results":[{"trackName":"Dune","artistName":"Frank Herbert"}]}`))
		case strings.Contains(r.URL.Path, "/w/api.php"):
			_, _ = w.Write([]byte(`["Dune",["Dune"]]`))
		case strings.Contains(r.URL.Path, "/api/rest_v1/page/summary/"):
			_, _ = w.Write([]byte(`{"title":"Dune","extract":"Classic science fiction novel."}`))
		}
	}))
	defer okSrv.Close()

	raceSvc := &Service{
		GoogleBooks: &GoogleBooksClient{BaseURL: okSrv.URL},
		OpenLibrary: &OpenLibraryClient{BaseURL: okSrv.URL},
		AppleBooks:  &AppleBooksClient{BaseURL: okSrv.URL},
		Wikipedia:   &WikipediaClient{BaseURLTemplate: okSrv.URL + "/%s"},
	}
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got := raceSvc.SearchMatches(context.Background(), SearchQuery{Title: "Dune", Author: "Frank Herbert", Language: "en"})
			if len(got) == 0 {
				t.Errorf("expected matches from concurrent SearchMatches")
			}
		}()
	}
	wg.Wait()

	// BatchEnrichOptions.MaxAttempts upper bound cap.
	norm := (BatchEnrichOptions{MaxAttempts: 9999}).normalized()
	if norm.MaxAttempts != maxEnrichMaxAttempts {
		t.Fatalf("expected MaxAttempts capped at %d, got %d", maxEnrichMaxAttempts, norm.MaxAttempts)
	}
}

func TestCompressAndSanitizeCoverRejectsGIFFrameBomb(t *testing.T) {
	pal := color.Palette{color.Black, color.White}
	g := &gif.GIF{}
	for i := 0; i < maxCoverGIFFrames+1; i++ {
		g.Image = append(g.Image, image.NewPaletted(image.Rect(0, 0, 2, 2), pal))
		g.Delay = append(g.Delay, 1)
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, g); err != nil {
		t.Fatalf("gif.EncodeAll: %v", err)
	}
	if _, _, _, err := compressAndSanitizeCover(buf.Bytes(), ".gif", "image/gif"); err == nil || !strings.Contains(err.Error(), "too many frames") {
		t.Fatalf("expected GIF frame cap error, got %v", err)
	}
}

func TestHardeningRaceAndCancellationBounds(t *testing.T) {
	t.Run("concurrent EnrichItem does not mutate GeminiSummary.ServerTarget", func(t *testing.T) {
		ctx := context.Background()
		base, err := db.Open(ctx, filepath.Join(t.TempDir(), "race.db"))
		if err != nil {
			t.Fatalf("db.Open: %v", err)
		}
		defer base.Close()
		st := &memoryCatalogCacheStore{Store: base, cache: make(map[string]db.CatalogCacheEntry)}

		var ids []string
		for i := 0; i < 6; i++ {
			it, err := st.CreateItem(ctx, db.ItemInput{Title: fmt.Sprintf("Book %d", i)})
			if err != nil {
				t.Fatalf("CreateItem: %v", err)
			}
			ids = append(ids, it.ID)
		}

		notFound := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.NotFound(w, r)
		}))
		defer notFound.Close()
		mockGemini := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"i-1","status":"completed","steps":[{"type":"model_output","content":[{"type":"text","text":"Race-safe summary"}]}]}`))
		}))
		defer mockGemini.Close()

		fb := &GeminiSummaryFallback{
			clientFactory: func(fCtx context.Context, target aiclient.Target) (*genai.Client, error) {
				return target.NewClient(fCtx, genai.HTTPOptions{BaseURL: mockGemini.URL + "/"})
			},
		}
		svc := &Service{
			Store:         st,
			CoversDir:     t.TempDir(),
			GoogleBooks:   &GoogleBooksClient{BaseURL: notFound.URL, HTTPClient: notFound.Client()},
			OpenLibrary:   &OpenLibraryClient{BaseURL: notFound.URL, HTTPClient: notFound.Client()},
			AppleBooks:    &AppleBooksClient{BaseURL: notFound.URL, HTTPClient: notFound.Client()},
			Wikipedia:     &WikipediaClient{BaseURLTemplate: notFound.URL + "/%s", HTTPClient: notFound.Client()},
			ServerTarget:  aiclient.ForAPIKey("test-key-race"),
			GeminiSummary: fb,
			ResolveGemini: func(_ context.Context) (string, string) { return "", "gemini-3.5-flash-lite" },
		}

		var wg sync.WaitGroup
		for _, id := range ids {
			wg.Add(1)
			go func(itemID string) {
				defer wg.Done()
				if err := svc.EnrichItem(ctx, itemID); err != nil {
					t.Errorf("EnrichItem(%s): %v", itemID, err)
				}
			}(id)
		}
		wg.Wait()

		if fb.ServerTarget.IsConfigured() {
			t.Fatalf("expected GeminiSummary.ServerTarget not mutated by EnrichItem, got %+v", fb.ServerTarget)
		}
		for _, id := range ids {
			got, err := st.GetItem(ctx, id)
			if err != nil {
				t.Fatalf("GetItem(%s): %v", id, err)
			}
			if got.Summary != "Race-safe summary" {
				t.Fatalf("item %s summary = %q, want Race-safe summary", id, got.Summary)
			}
		}
	})

	t.Run("GeminiSummaryFallback nil receiver, cancel, and cache eviction order", func(t *testing.T) {
		var nilFB *GeminiSummaryFallback
		if got, err := nilFB.FetchSummary(context.Background(), SearchQuery{Title: "Dune"}, "k", "m"); err != nil || got != "" {
			t.Fatalf("nil receiver expected ('', nil), got (%q, %v)", got, err)
		}

		var factoryCalls atomic.Int32
		fb := &GeminiSummaryFallback{
			clientFactory: func(fCtx context.Context, target aiclient.Target) (*genai.Client, error) {
				factoryCalls.Add(1)
				return target.NewClient(fCtx)
			},
		}
		canceled, cancel := context.WithCancel(context.Background())
		cancel()
		target := aiclient.ForAPIKey("cancel-key")
		if _, err := fb.FetchSummaryForTarget(canceled, SearchQuery{Title: "Dune"}, target, ""); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if factoryCalls.Load() != 0 {
			t.Fatalf("expected 0 factory calls on canceled context, got %d", factoryCalls.Load())
		}

		// Fill cache to capacity, then ensure inserting a new key clears only on miss
		// and fetching an already-cached key does not wipe the cache.
		for i := 0; i < maxCachedSummaryClients; i++ {
			if _, err := fb.getClientWithContext(context.Background(), aiclient.ForAPIKey(fmt.Sprintf("k-%d", i))); err != nil {
				t.Fatalf("getClientWithContext(%d): %v", i, err)
			}
		}
		if _, err := fb.getClientWithContext(context.Background(), aiclient.ForAPIKey("k-0")); err != nil {
			t.Fatalf("cached getClientWithContext: %v", err)
		}
		fb.clientMu.Lock()
		sizeAfterHit := len(fb.clients)
		fb.clientMu.Unlock()
		if sizeAfterHit != maxCachedSummaryClients {
			t.Fatalf("expected cache size %d after hit at cap, got %d", maxCachedSummaryClients, sizeAfterHit)
		}
		if _, err := fb.getClientWithContext(context.Background(), aiclient.ForAPIKey("k-overflow")); err != nil {
			t.Fatalf("overflow getClientWithContext: %v", err)
		}
		fb.clientMu.Lock()
		sizeAfterOverflow := len(fb.clients)
		fb.clientMu.Unlock()
		if sizeAfterOverflow != 1 {
			t.Fatalf("expected cache size 1 after overflow reset, got %d", sizeAfterOverflow)
		}
	})

	t.Run("batch bounds, nil ctx safety, and bounded worker pool", func(t *testing.T) {
		norm := (BatchEnrichOptions{BaseDelay: time.Hour, MaxDelay: 2 * time.Hour}).normalized()
		if norm.BaseDelay != maxEnrichMaxDelay || norm.MaxDelay != maxEnrichMaxDelay {
			t.Fatalf("expected delays capped at %v, got base=%v max=%v", maxEnrichMaxDelay, norm.BaseDelay, norm.MaxDelay)
		}
		if d := enrichBackoff(2, 0, time.Second); d != 0 {
			t.Fatalf("expected 0 backoff for 0 baseDelay, got %v", d)
		}
		if d := enrichBackoff(2, time.Second, 0); d != 0 {
			t.Fatalf("expected 0 backoff for 0 maxDelay, got %v", d)
		}
		if !isRetryableEnrichError(nil, ErrTransientEnrich) {
			t.Fatal("expected nil ctx not to panic and still classify transient error")
		}
		if err := sleepEnrichWithContext(nil, 0, nil); err != nil {
			t.Fatalf("expected zero-delay nil-ctx sleep to return nil, got %v", err)
		}

		const maxWorkers = 3
		var active, peak atomic.Int32
		queries := make([]SearchQuery, 18)
		for i := range queries {
			queries[i] = SearchQuery{Title: fmt.Sprintf("Book %d", i)}
		}
		sum := RunBatchSearch(context.Background(), queries, func(_ context.Context, q SearchQuery) ([]MetadataCandidate, error) {
			cur := active.Add(1)
			for {
				p := peak.Load()
				if cur <= p || peak.CompareAndSwap(p, cur) {
					break
				}
			}
			time.Sleep(2 * time.Millisecond)
			active.Add(-1)
			return []MetadataCandidate{{Source: "google_books", Title: q.Title}}, nil
		}, BatchEnrichOptions{MaxWorkers: maxWorkers})
		if sum.SucceededItems != len(queries) || sum.FailedItems != 0 {
			t.Fatalf("unexpected batch summary: %+v", sum)
		}
		if peak.Load() > maxWorkers {
			t.Fatalf("worker pool exceeded MaxWorkers=%d: peak=%d", maxWorkers, peak.Load())
		}
	})

	t.Run("provider cancellation, langRestrict, empty wiki titles, and cover URL sanitization", func(t *testing.T) {
		var olCalls atomic.Int32
		var gotLangRestrict string
		var cancelOL context.CancelFunc
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/isbn/9780441172719.json":
				olCalls.Add(1)
				if cancelOL != nil {
					cancelOL()
				}
				w.WriteHeader(http.StatusInternalServerError)
			case "/search.json":
				olCalls.Add(1)
				_, _ = w.Write([]byte(`{"docs":[{"title":"Dune","cover_i":123}]}`))
			case "/books/v1/volumes":
				gotLangRestrict = r.URL.Query().Get("langRestrict")
				_, _ = w.Write([]byte(`{"items":[]}`))
			case "/fr/w/api.php":
				_, _ = w.Write([]byte(`["Dune",["","   ","Dune","  ","Dune 2","Dune 3"]]`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		olCtx, cancel := context.WithCancel(context.Background())
		cancelOL = cancel
		ol := &OpenLibraryClient{BaseURL: srv.URL, CoverBaseURL: "javascript:alert(1)", HTTPClient: srv.Client()}
		if _, err := ol.Search(olCtx, SearchQuery{ISBN: "9780441172719", Title: "Dune"}); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected OpenLibrary.Search to return context.Canceled, got %v", err)
		}
		if olCalls.Load() != 1 {
			t.Fatalf("expected OpenLibrary.Search not to fall through to searchDocs after cancel, calls=%d", olCalls.Load())
		}
		cands, err := ol.Search(context.Background(), SearchQuery{Title: "Dune"})
		if err != nil || len(cands) != 1 || cands[0].CoverURL != "" {
			t.Fatalf("expected unsafe CoverBaseURL stripped, got cands=%+v err=%v", cands, err)
		}

		gb := &GoogleBooksClient{BaseURL: srv.URL, HTTPClient: srv.Client()}
		if _, err := gb.Search(context.Background(), SearchQuery{Title: "Dune", Language: "12"}); err != nil {
			t.Fatalf("GoogleBooks search: %v", err)
		}
		if gotLangRestrict != "" {
			t.Fatalf("expected invalid langRestrict omitted, got %q", gotLangRestrict)
		}

		wiki := &WikipediaClient{BaseURLTemplate: srv.URL + "/%s", HTTPClient: srv.Client()}
		titles, err := wiki.openSearch(context.Background(), srv.URL+"/fr", "Dune")
		if err != nil {
			t.Fatalf("wiki.openSearch: %v", err)
		}
		if len(titles) != 3 || titles[0] != "Dune" || titles[1] != "Dune 2" || titles[2] != "Dune 3" {
			t.Fatalf("expected empty wiki titles filtered, got %v", titles)
		}

		ab := &AppleBooksClient{BaseURL: srv.URL, HTTPClient: srv.Client()}
		if _, err := ab.Search(olCtx, SearchQuery{Title: "Dune"}); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected AppleBooks.Search to return context.Canceled, got %v", err)
		}

		// Nil service guards must not panic.
		var nilSvc *Service
		nilSvc.Start(nil)
		nilSvc.Enqueue(nil, "item-1")
		if c, had := nilSvc.searchMatchesWithStatus(nil, SearchQuery{Title: "Dune"}); len(c) != 0 || had {
			t.Fatalf("expected empty result for nil Service, got %+v %v", c, had)
		}
		if err := nilSvc.EnrichItem(nil, "item-1"); err == nil {
			t.Fatal("expected error for nil Service EnrichItem")
		}
		if _, err := nilSvc.DownloadAndCacheCover(nil, "item-1", "https://example.com/a.jpg"); err == nil {
			t.Fatal("expected error for nil Service DownloadAndCacheCover")
		}
	})
}

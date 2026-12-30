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
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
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

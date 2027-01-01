package enrich

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

func TestEnrichHardenR99_RankAndDedupKeepsBestDuplicateAndIgnoresGatedShadow(t *testing.T) {
	t.Parallel()

	q := SearchQuery{
		Title:      "Sample Volume",
		SeriesName: "Alpha Series",
		Author:     "Author Two",
	}

	// Lower-scoring duplicate arriving first must not shadow a higher-scoring duplicate
	// with matching author, cover URL, and summary.
	lowDup := MetadataCandidate{
		Source:  "open_library",
		Title:   "Sample Volume",
		Authors: "Author One",
	}
	highDup := MetadataCandidate{
		Source:   "open_library",
		Title:    "Sample Volume",
		Authors:  "Author Two",
		CoverURL: "https://example.invalid/cover.jpg",
		Summary:  "Concise sample synopsis.",
	}

	r1 := rankAndDedup(q, []MetadataCandidate{lowDup, highDup})
	r2 := rankAndDedup(q, []MetadataCandidate{highDup, lowDup})
	if len(r1) != 1 || len(r2) != 1 {
		t.Fatalf("expected 1 deduplicated candidate, got r1=%d r2=%d", len(r1), len(r2))
	}
	if r1[0].Authors != "Author Two" || r1[0].CoverURL == "" || r1[0].Summary == "" {
		t.Fatalf("expected higher-scoring duplicate to win, got %+v", r1[0])
	}
	if r1[0].Score != r2[0].Score || r1[0].Authors != r2[0].Authors {
		t.Fatalf("expected order-independent dedup winner, got r1=%+v r2=%+v", r1[0], r2[0])
	}

	// A candidate that fails the relevance gate must not poison the dedup map for a
	// later candidate with the same key that passes the gate.
	qGate := SearchQuery{
		SeriesName: "Beta Series",
		Author:     "Target Writer",
	}
	gated := MetadataCandidate{
		Source:  "open_library",
		Title:   "Beta Series Anthology",
		Authors: "Other Writer",
	}
	matching := MetadataCandidate{
		Source:  "open_library",
		Title:   "Beta Series Anthology",
		Authors: "Target Writer",
	}
	got := rankAndDedup(qGate, []MetadataCandidate{gated, matching})
	if len(got) != 1 || got[0].Authors != "Target Writer" {
		t.Fatalf("expected gated duplicate not to shadow matching candidate, got %+v", got)
	}
}

func TestEnrichHardenR99_WikipediaSearchPrefersContextErrOnFinalLangCancel(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cancel()
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	client := &WikipediaClient{
		BaseURLTemplate: srv.URL + "/%s",
		HTTPClient:      srv.Client(),
	}
	_, err := client.Search(ctx, SearchQuery{Title: "Sample Title", Language: "en"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled when canceled during final Wikipedia call, got %v", err)
	}
}

func TestEnrichHardenR99_AppleBooksSearchPrefersContextErrOnRunSearchError(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cancel()
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	client := &AppleBooksClient{
		BaseURL:    srv.URL,
		HTTPClient: srv.Client(),
	}
	_, err := client.Search(ctx, SearchQuery{Title: "Sample Title", Language: "en"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled when canceled during AppleBooks request, got %v", err)
	}
}

func TestEnrichHardenR99_ConcurrentRankAndCancelRace(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			q := SearchQuery{Title: "Catalog Item", Author: "Writer B"}
			out := rankAndDedup(q, []MetadataCandidate{
				{Source: "open_library", Title: "Catalog Item", Authors: "Writer A"},
				{Source: "open_library", Title: "Catalog Item", Authors: "Writer B", Summary: "Summary text."},
			})
			if len(out) != 1 || out[0].Authors != "Writer B" {
				t.Errorf("worker %d: unexpected winner %+v", id, out)
			}
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			wClient := &WikipediaClient{BaseURLTemplate: srv.URL + "/%s", HTTPClient: srv.Client()}
			if _, err := wClient.Search(ctx, q); !errors.Is(err, context.Canceled) {
				t.Errorf("worker %d: expected context.Canceled, got %v", id, err)
			}
		}(i)
	}
	wg.Wait()
}

package enrich

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jpaquay/shelfbox/internal/db"
)

func TestEnrichHardenR79_InitialCoverTransientErrorMarksPending(t *testing.T) {
	t.Parallel()

	var coverHits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cover.jpg":
			coverHits.Add(1)
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		case "/books/v1/volumes":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"items":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	store := &cancelAwareEnrichStore{
		item: &db.Item{
			ID:             "item-r79-init-cover",
			Title:          "Sample Reference Book",
			CoverSourceURL: srv.URL + "/cover.jpg",
		},
	}
	svc := &Service{
		Store:       store,
		CoversDir:   t.TempDir(),
		GoogleBooks: &GoogleBooksClient{BaseURL: srv.URL, HTTPClient: srv.Client()},
		CoverClient: srv.Client(),
	}

	if err := svc.EnrichItem(context.Background(), "item-r79-init-cover"); err != nil {
		t.Fatalf("EnrichItem returned unexpected error: %v", err)
	}
	if coverHits.Load() == 0 {
		t.Fatal("expected initial cover URL to be requested")
	}
	if got := store.lastStatus.Load(); got != "pending" {
		t.Fatalf("expected status=pending on transient initial cover error, got %v (err=%v)", got, store.lastEnrichError.Load())
	}
}

func TestEnrichHardenR79_OpenLibraryPreservesTransientISBNErrorOverNonRetryableFallback(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/isbn/") {
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			return
		}
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer srv.Close()

	client := &OpenLibraryClient{BaseURL: srv.URL, CoverBaseURL: srv.URL, HTTPClient: srv.Client()}
	cands, err := client.Search(context.Background(), SearchQuery{
		ISBN:  "9780306406157",
		Title: "Sample Catalog Entry",
	})
	if len(cands) != 0 {
		t.Fatalf("expected no candidates, got %d", len(cands))
	}
	if err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("expected transient HTTP 503 ISBN error to be preserved over 404 fallback, got %v", err)
	}
}

func TestEnrichHardenR79_OpenLibraryPrefersContextErrOnCancelDuringFallback(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/isbn/") {
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			return
		}
		cancel()
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	client := &OpenLibraryClient{BaseURL: srv.URL, CoverBaseURL: srv.URL, HTTPClient: srv.Client()}
	cands, err := client.Search(ctx, SearchQuery{
		ISBN:  "9780306406157",
		Title: "Sample Catalog Entry",
	})
	if len(cands) != 0 {
		t.Fatalf("expected no candidates, got %d", len(cands))
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled when fallback cancels context, got %v", err)
	}
}

func TestEnrichHardenR79_ConcurrentInitialCoverAndOpenLibraryRace(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/cover.jpg":
			http.Error(w, "timeout", http.StatusRequestTimeout)
		case strings.HasPrefix(r.URL.Path, "/isbn/"):
			http.Error(w, "bad gateway", http.StatusBadGateway)
		case r.URL.Path == "/search.json":
			http.Error(w, "not found", http.StatusNotFound)
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"items":[]}`))
		}
	}))
	defer srv.Close()

	ol := &OpenLibraryClient{BaseURL: srv.URL, CoverBaseURL: srv.URL, HTTPClient: srv.Client()}
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			store := &cancelAwareEnrichStore{
				item: &db.Item{
					ID:             "item-r79-race",
					Title:          "Sample Book",
					CoverSourceURL: srv.URL + "/cover.jpg",
				},
			}
			svc := &Service{
				Store:       store,
				CoversDir:   t.TempDir(),
				GoogleBooks: &GoogleBooksClient{BaseURL: srv.URL, HTTPClient: srv.Client()},
				CoverClient: srv.Client(),
			}
			if err := svc.EnrichItem(context.Background(), "item-r79-race"); err != nil {
				t.Errorf("EnrichItem unexpected error: %v", err)
			}
			if got := store.lastStatus.Load(); got != "pending" {
				t.Errorf("expected pending status, got %v", got)
			}
			if _, err := ol.Search(context.Background(), SearchQuery{ISBN: "9780306406157", Title: "Sample Book"}); err == nil || !strings.Contains(err.Error(), "502") {
				t.Errorf("expected preserved 502 ISBN error, got %v", err)
			}
		}()
	}
	wg.Wait()
}

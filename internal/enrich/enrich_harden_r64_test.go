package enrich

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/aiclient"
	"google.golang.org/genai"
)

func TestEnrichHardenR64_OpenLibraryPreservesTransientISBNErrorOnEmptyFallback(t *testing.T) {
	t.Parallel()

	t.Run("transient_503_with_empty_search_fallback", func(t *testing.T) {
		t.Parallel()
		var isbnCalls, searchCalls atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/isbn/9780306406157.json":
				isbnCalls.Add(1)
				http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			case "/search.json":
				searchCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"docs":[]}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		ol := &OpenLibraryClient{BaseURL: srv.URL, CoverBaseURL: srv.URL, HTTPClient: srv.Client()}
		cands, err := ol.Search(context.Background(), SearchQuery{
			ISBN:  "9780306406157",
			Title: "Sample Volume R64",
		})
		if err == nil {
			t.Fatalf("expected transient error to be preserved, got cands=%v err=nil", cands)
		}
		if !isRetryableEnrichError(context.Background(), err) {
			t.Fatalf("expected retryable error, got %v", err)
		}
		if isbnCalls.Load() != 1 || searchCalls.Load() != 1 {
			t.Fatalf("unexpected call counts: isbn=%d search=%d", isbnCalls.Load(), searchCalls.Load())
		}
	})

	t.Run("transient_429_isbn_only_query", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "too many requests", http.StatusTooManyRequests)
		}))
		defer srv.Close()

		ol := &OpenLibraryClient{BaseURL: srv.URL, CoverBaseURL: srv.URL, HTTPClient: srv.Client()}
		_, err := ol.Search(context.Background(), SearchQuery{ISBN: "9780306406157"})
		if err == nil || !isRetryableEnrichError(context.Background(), err) {
			t.Fatalf("expected retryable HTTP 429 error on ISBN-only query, got %v", err)
		}
	})

	t.Run("permanent_404_with_empty_search_stays_nil_error", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/search.json" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"docs":[]}`))
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		ol := &OpenLibraryClient{BaseURL: srv.URL, CoverBaseURL: srv.URL, HTTPClient: srv.Client()}
		cands, err := ol.Search(context.Background(), SearchQuery{
			ISBN:  "9780306406157",
			Title: "Missing Sample Volume",
		})
		if err != nil || len(cands) != 0 {
			t.Fatalf("expected (nil, nil) on 404 + empty search, got cands=%v err=%v", cands, err)
		}
	})

	t.Run("transient_503_with_healthy_search_returns_candidates", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/search.json" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"docs":[{"title":"Sample Volume R64"}]}`))
				return
			}
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		}))
		defer srv.Close()

		ol := &OpenLibraryClient{BaseURL: srv.URL, CoverBaseURL: srv.URL, HTTPClient: srv.Client()}
		cands, err := ol.Search(context.Background(), SearchQuery{
			ISBN:  "9780306406157",
			Title: "Sample Volume R64",
		})
		if err != nil || len(cands) != 1 {
			t.Fatalf("expected 1 fallback candidate with nil error, got cands=%v err=%v", cands, err)
		}
	})
}

func TestEnrichHardenR64_OnSearchQueriesReceivesParentContext(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id": "int-r64",
			"status": "completed",
			"usage": {"grounding_tool_count": [{"type": "google_search", "count": 2}]},
			"steps": [{"type": "model_output", "content": [{"type": "text", "text": "A brief sample synopsis."}]}]
		}`))
	}))
	defer srv.Close()

	var (
		mu             sync.Mutex
		cbHasDeadline  bool
		cbQueriesTotal int
	)

	target := aiclient.ForAPIKey("dummy-key-r64")
	g := &GeminiSummaryFallback{
		ServerTarget: target,
		OnSearchQueries: func(cbCtx context.Context, count int) {
			_, hasDL := cbCtx.Deadline()
			mu.Lock()
			cbHasDeadline = hasDL
			cbQueriesTotal += count
			mu.Unlock()
		},
		clientFactory: func(ctx context.Context, target aiclient.Target) (*genai.Client, error) {
			return genai.NewClient(ctx, &genai.ClientConfig{
				Backend: genai.BackendGeminiAPI,
				APIKey:  target.APIKey,
				HTTPOptions: genai.HTTPOptions{
					BaseURL: srv.URL,
				},
			})
		},
	}

	got, err := g.FetchSummaryForTarget(context.Background(), SearchQuery{Title: "Sample Book R64"}, target, "dummy-model-r64")
	if err != nil {
		t.Fatalf("FetchSummaryForTarget error: %v", err)
	}
	if got != "A brief sample synopsis." {
		t.Fatalf("unexpected synopsis: %q", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if cbHasDeadline {
		t.Fatal("expected OnSearchQueries to receive caller parent context without internal timeout deadline")
	}
	if cbQueriesTotal != 2 {
		t.Fatalf("expected OnSearchQueries count=2, got %d", cbQueriesTotal)
	}
}

func TestEnrichHardenR64_ConcurrentOpenLibraryTransientISBNRace(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/search.json" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"docs":[]}`))
			return
		}
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	ol := &OpenLibraryClient{BaseURL: srv.URL, CoverBaseURL: srv.URL, HTTPClient: &http.Client{Timeout: 2 * time.Second}}
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := ol.Search(context.Background(), SearchQuery{ISBN: "9780306406157", Title: "Sample Volume"})
			if err == nil || !isRetryableEnrichError(context.Background(), err) {
				t.Errorf("expected retryable error, got %v", err)
			}
		}()
	}
	wg.Wait()
}

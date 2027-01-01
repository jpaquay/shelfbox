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
	"time"
)

func TestEnrichHardenR84_IsRetryableRejectsAuthErrorsWithTransientText(t *testing.T) {
	t.Parallel()

	nonRetryable := []string{
		"HTTP 401 unauthorized: request timeout",
		"HTTP 403 forbidden: temporary quota block",
		"status 401 api_key_invalid: service unavailable",
		"status 403 permission_denied: too many requests",
		"api key not valid: i/o timeout",
	}
	for _, msg := range nonRetryable {
		if isRetryableEnrichError(context.Background(), errors.New(msg)) {
			t.Fatalf("expected auth error %q to be non-retryable", msg)
		}
	}

	retryable := []string{
		"HTTP 408 request timeout",
		"HTTP 429 too many requests",
		"HTTP 503 service unavailable",
	}
	for _, msg := range retryable {
		if !isRetryableEnrichError(context.Background(), errors.New(msg)) {
			t.Fatalf("expected transient error %q to be retryable", msg)
		}
	}
}

func TestEnrichHardenR84_OpenLibrarySkipsEmptyTitleDocsAndFallsBack(t *testing.T) {
	t.Parallel()

	var (
		mu      sync.Mutex
		queries []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/search.json" {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query().Get("q")
		mu.Lock()
		queries = append(queries, q)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(q, "Alpha") {
			// Return non-empty docs slice whose entries all have empty/control-only titles.
			_, _ = w.Write([]byte(`{"docs":[{"title":"   "},{"title":"\n\t"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"docs":[{"title":"Sample Chronicle 1","author_name":["Author One"],"first_publish_year":2022}]}`))
	}))
	defer srv.Close()

	client := &OpenLibraryClient{BaseURL: srv.URL, HTTPClient: srv.Client()}
	cands, err := client.Search(context.Background(), SearchQuery{
		Title:  "Sample Chronicle",
		Author: "Author Alpha",
	})
	if err != nil {
		t.Fatalf("unexpected Search error: %v", err)
	}
	if len(cands) != 1 || cands[0].Title != "Sample Chronicle 1" {
		t.Fatalf("expected fallback candidate after empty-title docs, got %+v", cands)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(queries) < 2 {
		t.Fatalf("expected fallback query to be issued, got queries=%v", queries)
	}
}

func TestEnrichHardenR84_TitleMatchesVolumeSpacedRangesAndQualifiers(t *testing.T) {
	t.Parallel()

	cases := []struct {
		title string
		vol   string
		want  bool
	}{
		{"sample series 1 - 2", "1", false},
		{"sample series 1 - 2", "2", false},
		{"sample series 1 / 2", "1", false},
		{"sample series 1 / 2", "2", false},
		{"sample series 1 - prologue", "1", true},
		{"sample series 1 bis: special", "1", false},
		{"sample series 1-bis", "1", false},
		{"sample series 1 ter)", "1", false},
		{"sample series 1 quater.", "1", false},
		{"sample series 1 bis", "1 bis", true},
		{"sample series 1 - biscuit tale", "1", true},
	}
	for _, tc := range cases {
		if got := titleMatchesVolume(tc.title, tc.vol); got != tc.want {
			t.Errorf("titleMatchesVolume(%q, %q) = %v, want %v", tc.title, tc.vol, got, tc.want)
		}
	}
}

func TestEnrichHardenR84_ConcurrentBatchAuthFailAndOpenLibraryRace(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(q, "Author Beta") {
			_, _ = w.Write([]byte(`{"docs":[{"title":""}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"docs":[{"title":"Volume Entry 2"}]}`))
	}))
	defer srv.Close()

	ol := &OpenLibraryClient{BaseURL: srv.URL, HTTPClient: srv.Client()}
	var authCalls atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			cands, err := ol.Search(context.Background(), SearchQuery{
				Title:  "Volume Entry",
				Author: "Author Beta",
			})
			if err != nil || len(cands) != 1 {
				t.Errorf("goroutine %d: unexpected OpenLibrary result len=%d err=%v", id, len(cands), err)
			}
			sum := RunBatchSearch(context.Background(), []SearchQuery{{Title: "Item A"}}, func(_ context.Context, _ SearchQuery) ([]MetadataCandidate, error) {
				authCalls.Add(1)
				return nil, errors.New("HTTP 403 forbidden: temporary failure")
			}, BatchEnrichOptions{
				MaxAttempts: 4,
				MaxWorkers:  2,
				Sleep:       func(_ context.Context, _ time.Duration) error { return nil },
			})
			if sum.FailedItems != 1 || sum.TotalRetries != 0 {
				t.Errorf("goroutine %d: expected no retries on HTTP 403, got %+v", id, sum)
			}
		}(i)
	}
	wg.Wait()
	if authCalls.Load() != 8 {
		t.Fatalf("expected exactly 8 calls with zero retries, got %d", authCalls.Load())
	}
}

package enrich

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/db"
)

func TestEnrichHardenR74_IsRetryableHTTP408(t *testing.T) {
	t.Parallel()

	if !isRetryableEnrichError(context.Background(), errors.New("upstream HTTP 408 request timeout")) {
		t.Fatal("expected HTTP 408 error to be classified as retryable")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if isRetryableEnrichError(ctx, errors.New("upstream HTTP 408 request timeout")) {
		t.Fatal("expected canceled context to override HTTP 408 retryability")
	}
}

func TestEnrichHardenR74_RunBatchSearchPrefersContextErrOnCancelDuringFn(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	var attempts atomic.Int64
	sum := RunBatchSearch(ctx, []SearchQuery{{Title: "Sample Volume"}}, func(_ context.Context, _ SearchQuery) ([]MetadataCandidate, error) {
		attempts.Add(1)
		cancel()
		return nil, errors.New("upstream HTTP 503 service unavailable")
	}, BatchEnrichOptions{
		MaxAttempts: 3,
		Sleep: func(_ context.Context, _ time.Duration) error {
			t.Fatal("sleep must not be invoked after context cancellation")
			return nil
		},
	})

	if sum.FailedItems != 1 || len(sum.Results) != 1 {
		t.Fatalf("unexpected batch summary: %+v", sum)
	}
	if !errors.Is(sum.Results[0].Err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", sum.Results[0].Err)
	}
	if attempts.Load() != 1 || sum.Results[0].Retries != 0 {
		t.Fatalf("expected 1 attempt and 0 retries, got attempts=%d retries=%d", attempts.Load(), sum.Results[0].Retries)
	}
}

func TestEnrichHardenR74_EnrichItemTransientCoverDownloadMarksPending(t *testing.T) {
	t.Parallel()

	var coverHits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/books/v1/volumes":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"items":[{"volumeInfo":{"title":"Sample Catalog Volume","imageLinks":{"thumbnail":"%s/cover.jpg"}}}]}`, "http://"+r.Host)
		case "/cover.jpg":
			coverHits.Add(1)
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	store := &cancelAwareEnrichStore{
		item: &db.Item{
			ID:    "item-r74-cover",
			Title: "Sample Catalog Volume",
		},
	}
	svc := &Service{
		Store:       store,
		CoversDir:   t.TempDir(),
		GoogleBooks: &GoogleBooksClient{BaseURL: srv.URL, HTTPClient: srv.Client()},
		CoverClient: srv.Client(),
	}

	if err := svc.EnrichItem(context.Background(), "item-r74-cover"); err != nil {
		t.Fatalf("EnrichItem returned unexpected error: %v", err)
	}
	if coverHits.Load() == 0 {
		t.Fatal("expected cover download endpoint to be attempted")
	}
	if got := store.lastStatus.Load(); got != "pending" {
		t.Fatalf("expected status=pending on transient cover download error, got %v (err=%v)", got, store.lastEnrichError.Load())
	}
}

func TestEnrichHardenR74_ConcurrentBatchCancelRace(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	queries := make([]SearchQuery, 12)
	for i := range queries {
		queries[i] = SearchQuery{Title: "Sample Entry"}
	}
	var calls atomic.Int64
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		sum := RunBatchSearch(ctx, queries, func(_ context.Context, _ SearchQuery) ([]MetadataCandidate, error) {
			if calls.Add(1) == 2 {
				cancel()
			}
			return nil, errors.New("upstream HTTP 408 request timeout")
		}, BatchEnrichOptions{
			MaxAttempts: 3,
			MaxWorkers:  4,
			Sleep: func(sCtx context.Context, _ time.Duration) error {
				return sCtx.Err()
			},
		})
		if sum.SucceededItems != 0 || sum.FailedItems != len(queries) {
			t.Errorf("unexpected summary counts: succeeded=%d failed=%d", sum.SucceededItems, sum.FailedItems)
		}
	}()
	wg.Wait()
}

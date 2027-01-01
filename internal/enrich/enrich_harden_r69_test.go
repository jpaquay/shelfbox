package enrich

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/db"
)

type blockingStoreR69 struct {
	db.Store
	entered chan struct{}
	once    sync.Once
	ctxErr  atomic.Value
}

func (s *blockingStoreR69) GetItem(ctx context.Context, _ string) (*db.Item, error) {
	s.once.Do(func() {
		if s.entered != nil {
			close(s.entered)
		}
	})
	<-ctx.Done()
	s.ctxErr.Store(ctx.Err())
	return nil, ctx.Err()
}

func TestEnrichHardenR69_StopCancelsInFlightEnrichItemPromptly(t *testing.T) {
	t.Parallel()

	store := &blockingStoreR69{entered: make(chan struct{})}
	svc := NewService(store, t.TempDir(), "", "")
	svc.Start(context.Background())
	svc.Enqueue(context.Background(), "item-r69-blocking")

	select {
	case <-store.entered:
	case <-time.After(2 * time.Second):
		svc.Stop()
		t.Fatal("worker did not enter GetItem in time")
	}

	done := make(chan struct{})
	go func() {
		svc.Stop()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Service.Stop blocked on in-flight EnrichItem instead of canceling worker context")
	}

	gotErr, _ := store.ctxErr.Load().(error)
	if gotErr != context.Canceled {
		t.Fatalf("expected in-flight GetItem to observe context.Canceled, got %v", gotErr)
	}
}

func TestEnrichHardenR69_StartStopZeroValueStopChDoesNotHang(t *testing.T) {
	t.Parallel()

	var svc Service
	svc.Start(nil)

	done := make(chan struct{})
	go func() {
		svc.Stop()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("zero-value Service.Stop hung with nil stopCh")
	}
}

func TestEnrichHardenR69_WikipediaPreservesTransientErrorAcrossFallbackLangs(t *testing.T) {
	t.Parallel()

	t.Run("opensearch_transient_then_404", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasPrefix(r.URL.Path, "/fr/w/api.php"):
				http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			case strings.HasPrefix(r.URL.Path, "/en/w/api.php"):
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`["sample",[], [], []]`))
			case strings.HasPrefix(r.URL.Path, "/nl/w/api.php"):
				http.NotFound(w, r)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		client := &WikipediaClient{
			BaseURLTemplate: srv.URL + "/%s",
			HTTPClient:      srv.Client(),
		}
		_, err := client.Search(context.Background(), SearchQuery{Title: "Sample Volume R69", Language: "fr"})
		if err == nil || !isRetryableEnrichError(context.Background(), err) {
			t.Fatalf("expected retryable HTTP 503 error to be preserved, got %v", err)
		}
	})

	t.Run("summary_transient_then_404", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasPrefix(r.URL.Path, "/fr/w/api.php"):
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`["sample",["First_Title","Second_Title"], [], []]`))
			case strings.Contains(r.URL.Path, "First_Title"):
				http.Error(w, "too many requests", http.StatusTooManyRequests)
			case strings.Contains(r.URL.Path, "Second_Title"):
				http.NotFound(w, r)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		client := &WikipediaClient{
			BaseURLTemplate: srv.URL + "/%s",
			HTTPClient:      srv.Client(),
		}
		_, err := client.Search(context.Background(), SearchQuery{Title: "Sample Volume R69", Language: "fr"})
		if err == nil || !isRetryableEnrichError(context.Background(), err) {
			t.Fatalf("expected retryable HTTP 429 error to be preserved, got %v", err)
		}
	})

	t.Run("non_retryable_then_transient_prefers_transient", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasPrefix(r.URL.Path, "/fr/w/api.php"):
				http.NotFound(w, r)
			case strings.HasPrefix(r.URL.Path, "/en/w/api.php"):
				http.Error(w, "bad gateway", http.StatusBadGateway)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		client := &WikipediaClient{
			BaseURLTemplate: srv.URL + "/%s",
			HTTPClient:      srv.Client(),
		}
		_, err := client.Search(context.Background(), SearchQuery{Title: "Sample Volume R69", Language: "fr"})
		if err == nil || !isRetryableEnrichError(context.Background(), err) {
			t.Fatalf("expected retryable HTTP 502 error to be returned, got %v", err)
		}
	})
}

func TestEnrichHardenR69_ConcurrentWikipediaAndLifecycleRace(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/fr/") {
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	client := &WikipediaClient{
		BaseURLTemplate: srv.URL + "/%s",
		HTTPClient:      srv.Client(),
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				_, err := client.Search(context.Background(), SearchQuery{Title: "Sample Catalog Entry", Language: "fr"})
				if err == nil || !isRetryableEnrichError(context.Background(), err) {
					t.Errorf("expected retryable error, got %v", err)
				}
			}
		}()
	}
	wg.Wait()
}

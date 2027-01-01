package enrich

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jpaquay/shelfbox/internal/db"
)

type cancelAwareEnrichStore struct {
	db.Store
	item            *db.Item
	getCacheCalls   atomic.Int64
	putCacheCalls   atomic.Int64
	setEnrichCalls  atomic.Int64
	lastStatus      atomic.Value
	lastEnrichError atomic.Value
}

func (s *cancelAwareEnrichStore) GetItem(_ context.Context, _ string) (*db.Item, error) {
	if s.item == nil {
		return nil, errors.New("not found")
	}
	cp := *s.item
	return &cp, nil
}

func (s *cancelAwareEnrichStore) GetCatalogCache(_ context.Context, _, _ string) (*db.CatalogCacheEntry, error) {
	s.getCacheCalls.Add(1)
	return nil, nil
}

func (s *cancelAwareEnrichStore) PutCatalogCache(_ context.Context, _ db.CatalogCacheEntry) error {
	s.putCacheCalls.Add(1)
	return nil
}

func (s *cancelAwareEnrichStore) SetItemEnrichment(_ context.Context, _, _, _, _, _, _, _ string, _, _ *int, status, errMsg string) error {
	s.setEnrichCalls.Add(1)
	s.lastStatus.Store(status)
	s.lastEnrichError.Store(errMsg)
	return nil
}

func TestEnrichHardenR59_EnrichItemCancelDuringSearchDoesNotPersistFailure(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		cancel()
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	store := &cancelAwareEnrichStore{
		item: &db.Item{
			ID:     "item-r59-1",
			Title:  "Sample Catalog Volume",
			ISBN13: "9781234567890",
		},
	}
	svc := &Service{
		Store:       store,
		GoogleBooks: &GoogleBooksClient{BaseURL: srv.URL, HTTPClient: srv.Client()},
		OpenLibrary: &OpenLibraryClient{BaseURL: srv.URL, HTTPClient: srv.Client()},
		AppleBooks:  &AppleBooksClient{BaseURL: srv.URL, HTTPClient: srv.Client()},
		Wikipedia:   &WikipediaClient{BaseURLTemplate: srv.URL + "/%s", HTTPClient: srv.Client()},
	}

	err := svc.EnrichItem(ctx, "item-r59-1")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("EnrichItem canceled during search = %v, want context.Canceled", err)
	}
	if got := store.setEnrichCalls.Load(); got != 0 {
		t.Fatalf("expected 0 SetItemEnrichment calls on canceled ctx, got %d (status=%v err=%v)",
			got, store.lastStatus.Load(), store.lastEnrichError.Load())
	}
	if got := store.putCacheCalls.Load(); got != 0 {
		t.Fatalf("expected 0 PutCatalogCache calls on canceled ctx, got %d", got)
	}
}

func TestEnrichHardenR59_EnrichItemCancelDuringInitialCoverDownloadExitsEarly(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	rt := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		cancel()
		return nil, context.Canceled
	})

	store := &cancelAwareEnrichStore{
		item: &db.Item{
			ID:             "item-r59-2",
			Title:          "Sample Book Two",
			ISBN13:         "9781234567890",
			CoverSourceURL: "https://example.invalid/cover.jpg",
		},
	}
	svc := &Service{
		Store:       store,
		CoverClient: &http.Client{Transport: rt},
	}

	err := svc.EnrichItem(ctx, "item-r59-2")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("EnrichItem canceled during initial cover download = %v, want context.Canceled", err)
	}
	if got := store.getCacheCalls.Load(); got != 0 {
		t.Fatalf("expected 0 GetCatalogCache calls after initial cover cancel, got %d", got)
	}
	if got := store.setEnrichCalls.Load(); got != 0 {
		t.Fatalf("expected 0 SetItemEnrichment calls after initial cover cancel, got %d", got)
	}
}

func TestEnrichHardenR59_ConcurrentCancelEnrichItemRace(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"items":[{"volumeInfo":{"title":"Sample Volume","description":"A sample book synopsis."}}]}`))
	}))
	defer srv.Close()

	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			store := &cancelAwareEnrichStore{
				item: &db.Item{
					ID:    "item-r59-race",
					Title: "Sample Volume",
				},
			}
			svc := &Service{
				Store:       store,
				GoogleBooks: &GoogleBooksClient{BaseURL: srv.URL, HTTPClient: srv.Client()},
			}
			ctx, cancel := context.WithCancel(context.Background())
			if idx%2 == 0 {
				cancel()
			} else {
				defer cancel()
			}
			err := svc.EnrichItem(ctx, "item-r59-race")
			if idx%2 == 0 {
				if !errors.Is(err, context.Canceled) {
					t.Errorf("worker %d: expected context.Canceled, got %v", idx, err)
				}
				if store.setEnrichCalls.Load() != 0 {
					t.Errorf("worker %d: unexpected SetItemEnrichment on canceled ctx", idx)
				}
			} else if err != nil {
				t.Errorf("worker %d: unexpected error: %v", idx, err)
			}
		}(i)
	}
	wg.Wait()
}

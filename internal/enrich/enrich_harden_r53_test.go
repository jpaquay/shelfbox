package enrich

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/aiclient"
	"github.com/jpaquay/shelfbox/internal/db"
	"google.golang.org/genai"
)

type countingGetItemStore struct {
	db.Store
	calls atomic.Int64
	item  *db.Item
}

func (s *countingGetItemStore) GetItem(_ context.Context, _ string) (*db.Item, error) {
	s.calls.Add(1)
	if s.item == nil {
		return nil, errors.New("not found")
	}
	cp := *s.item
	return &cp, nil
}

func TestEnrichHardenR53_BuildSummaryRequestClampsMaxOutputTokens(t *testing.T) {
	t.Parallel()

	g := &GeminiSummaryFallback{
		SummaryMaxOutputTokens: 999999,
	}
	req := g.buildSummaryRequest(SearchQuery{Title: "Sample Book R53"}, "dummy-model-r53")
	if req.GenerationConfig == nil || req.GenerationConfig.MaxOutputTokens == nil {
		t.Fatalf("expected GenerationConfig.MaxOutputTokens to be set")
	}
	if got := *req.GenerationConfig.MaxOutputTokens; got != maxGeminiSummaryOutputTokens {
		t.Fatalf("MaxOutputTokens = %d, want %d", got, maxGeminiSummaryOutputTokens)
	}
}

func TestEnrichHardenR53_FetchSummaryAppliesDefaultDeadlineWhenUnbounded(t *testing.T) {
	t.Parallel()

	deadlineSet := make(chan time.Duration, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"int-r53","status":"completed","steps":[{"type":"model_output","content":[{"type":"text","text":"A concise sample synopsis."}]}]}`))
	}))
	defer srv.Close()

	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		dl, ok := req.Context().Deadline()
		if !ok {
			t.Errorf("expected request context to carry a default deadline")
		} else {
			select {
			case deadlineSet <- time.Until(dl):
			default:
			}
		}
		return http.DefaultTransport.RoundTrip(req)
	})

	target := aiclient.ForAPIKey("dummy-key-r53")
	g := &GeminiSummaryFallback{
		ServerTarget: target,
		clientFactory: func(ctx context.Context, target aiclient.Target) (*genai.Client, error) {
			return genai.NewClient(ctx, &genai.ClientConfig{
				Backend:    genai.BackendGeminiAPI,
				APIKey:     target.APIKey,
				HTTPClient: &http.Client{Transport: rt},
				HTTPOptions: genai.HTTPOptions{
					BaseURL: srv.URL,
				},
			})
		},
	}

	got, err := g.FetchSummaryForTarget(context.Background(), SearchQuery{Title: "Sample Book R53"}, target, "dummy-model-r53")
	if err != nil {
		t.Fatalf("FetchSummaryForTarget error: %v", err)
	}
	if got != "A concise sample synopsis." {
		t.Fatalf("FetchSummaryForTarget = %q, want %q", got, "A concise sample synopsis.")
	}

	select {
	case rem := <-deadlineSet:
		if rem <= 0 || rem > defaultGeminiSummaryTimeout+time.Second {
			t.Fatalf("unexpected default deadline remaining: %v (want <= %v)", rem, defaultGeminiSummaryTimeout)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for roundTripper deadline observation")
	}
}

func TestEnrichHardenR53_EnrichItemFailsFastOnCanceledContext(t *testing.T) {
	t.Parallel()

	store := &countingGetItemStore{}
	svc := NewService(store, t.TempDir(), "dummy-key-r53", "")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := svc.EnrichItem(ctx, "item-r53")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("EnrichItem canceled err = %v, want context.Canceled", err)
	}
	if got := store.calls.Load(); got != 0 {
		t.Fatalf("expected 0 store.GetItem calls on canceled ctx, got %d", got)
	}
}

func TestEnrichHardenR53_StartSkipsQueuedJobsAfterStopRace(t *testing.T) {
	t.Parallel()

	for iter := 0; iter < 10; iter++ {
		store := &countingGetItemStore{}
		svc := NewService(store, t.TempDir(), "dummy-key-r53", "")

		// Pre-fill queue before starting and immediately stopping workers.
		for i := 0; i < 64; i++ {
			svc.Enqueue(context.Background(), "item-r53")
		}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			svc.Start(ctx)
		}()
		go func() {
			defer wg.Done()
			svc.Stop()
		}()
		wg.Wait()
		svc.Stop()

		if got := store.calls.Load(); got != 0 {
			t.Fatalf("iter %d: expected 0 GetItem calls with pre-canceled ctx, got %d", iter, got)
		}
	}
}

package vision

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jpaquay/shelfbox/internal/aiclient"
	"github.com/jpaquay/shelfbox/internal/config"
	"google.golang.org/genai"
	"google.golang.org/genai/interactions/models/interactions"
)

func dummyValidGeminiKeyR119(suffix string) string {
	prefix := "AI" + "za"
	body := suffix + strings.Repeat("Z", 36)
	return prefix + body[:35]
}

func TestGeminiAnalyzerNilGuardsAndClientCacheRaceR119(t *testing.T) {
	t.Parallel()

	var nilAn *GeminiAnalyzer
	if _, err := nilAn.resolveTarget("dummy-key-r119"); !errors.Is(err, ErrMissingAPIKey) {
		t.Fatalf("nil resolveTarget err = %v, want ErrMissingAPIKey", err)
	}
	if _, err := nilAn.getClient(aiclient.ForAPIKey("dummy-key-r119"), ""); !errors.Is(err, ErrMissingAPIKey) {
		t.Fatalf("nil getClient err = %v, want ErrMissingAPIKey", err)
	}
	if _, err := nilAn.AnalyzeBookshelf(context.Background(), nil, "image/jpeg", "", "", ""); !errors.Is(err, ErrMissingAPIKey) {
		t.Fatalf("nil AnalyzeBookshelf err = %v, want ErrMissingAPIKey", err)
	}
	if _, err := nilAn.AnalyzeBookshelfWithProgress(context.Background(), nil, "image/jpeg", "", "", "", nil); !errors.Is(err, ErrMissingAPIKey) {
		t.Fatalf("nil AnalyzeBookshelfWithProgress err = %v, want ErrMissingAPIKey", err)
	}
	if _, err := nilAn.IdentifySingleItemDetailed(context.Background(), nil, "image/jpeg", "", ""); !errors.Is(err, ErrMissingAPIKey) {
		t.Fatalf("nil IdentifySingleItemDetailed err = %v, want ErrMissingAPIKey", err)
	}
	if _, err := nilAn.TriageSingleItem(context.Background(), nil, "image/jpeg", ""); !errors.Is(err, ErrMissingAPIKey) {
		t.Fatalf("nil TriageSingleItem err = %v, want ErrMissingAPIKey", err)
	}
	if _, err := nilAn.runVisionInteractionWithConfig(context.Background(), "p", nil, nil, "image/jpeg", "", "", interactions.MediaResolutionLow, interactions.ThinkingLevelLow, 10); !errors.Is(err, ErrMissingAPIKey) {
		t.Fatalf("nil runVisionInteractionWithConfig err = %v, want ErrMissingAPIKey", err)
	}

	// DefaultAPIKey fallback and unconfigured ErrMissingAPIKey.
	anNoKey := &GeminiAnalyzer{}
	if _, err := anNoKey.resolveTarget(""); !errors.Is(err, ErrMissingAPIKey) {
		t.Fatalf("unconfigured resolveTarget err = %v, want ErrMissingAPIKey", err)
	}
	anDef := &GeminiAnalyzer{DefaultAPIKey: "dummy-default-r119"}
	if tgt, err := anDef.resolveTarget(""); err != nil || tgt.APIKey != "dummy-default-r119" {
		t.Fatalf("DefaultAPIKey resolveTarget = (%+v, %v)", tgt, err)
	}

	// Concurrent client cache reuse and eviction past maxCachedVisionClients under -race.
	var factoryCalls atomic.Int64
	anCache := &GeminiAnalyzer{
		clientFactory: func(_ context.Context, _ aiclient.Target, _ ...genai.HTTPOptions) (*genai.Client, error) {
			factoryCalls.Add(1)
			return &genai.Client{}, nil
		},
	}
	var wg sync.WaitGroup
	sharedTarget := aiclient.ForAPIKey("dummy-shared-r119")
	for i := 0; i < 24; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := anCache.getClient(sharedTarget, "v1beta")
			if err != nil || c == nil {
				t.Errorf("shared getClient failed: (%v, %v)", c, err)
			}
		}()
	}
	wg.Wait()
	if got := factoryCalls.Load(); got == 0 {
		t.Fatal("expected at least one factory call")
	}

	for i := 0; i < maxCachedVisionClients+10; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			_, err := anCache.getClient(aiclient.ForAPIKey(fmt.Sprintf("dummy-evict-%d", id)), "")
			if err != nil {
				t.Errorf("eviction getClient(%d) failed: %v", id, err)
			}
		}(i)
	}
	wg.Wait()

	// Factory error propagates cleanly.
	anErr := &GeminiAnalyzer{
		clientFactory: func(_ context.Context, _ aiclient.Target, _ ...genai.HTTPOptions) (*genai.Client, error) {
			return nil, errors.New("vision factory error")
		},
	}
	if _, err := anErr.getClient(sharedTarget, ""); err == nil {
		t.Fatal("expected factory error")
	}
}

func TestIdentifySingleItemAndAnalyzeDetailedR119(t *testing.T) {
	t.Parallel()

	// IdentifySingleItem returns error when triage says not_books.
	anNotBooks := &GeminiAnalyzer{
		runSingleTriageFunc: func(_ context.Context, _ []byte, _, _ string) (*SingleItemTriage, error) {
			return &SingleItemTriage{ContainsBookProb: 0.05, ShotSubject: "multi_book_shelf"}, nil
		},
	}
	if _, err := anNotBooks.IdentifySingleItem(context.Background(), []byte("fake-jpeg"), "image/jpeg", "dummy-key-r119", ""); !errors.Is(err, ErrNoBooksDetected) {
		t.Fatalf("expected ErrNoBooksDetected, got %v", err)
	}

	// IdentifySingleItem returns book on valid fast-path response.
	anOK := &GeminiAnalyzer{
		runSingleTriageFunc: func(_ context.Context, _ []byte, _, _ string) (*SingleItemTriage, error) {
			return &SingleItemTriage{
				ContainsBookProb: 0.99,
				ShotSubject:      "front_cover",
				TextLegibility:   "clear_large",
				HasVisibleISBN:   0.95,
			}, nil
		},
		runVisionFunc: func(_ context.Context, _ string, _ map[string]any, _ []byte, _, _, _ string, _ interactions.MediaResolution, _ interactions.ThinkingLevel, _ int) (string, error) {
			return `{"items":[{"title":"Dune","authors":"Frank Herbert","isbn":"9780441172719","confidence":"high","box_2d":[10,10,900,900]}]}`, nil
		},
	}
	book, err := anOK.IdentifySingleItem(nil, []byte("fake-jpeg"), "image/jpeg", "dummy-key-r119", "")
	if err != nil {
		t.Fatalf("IdentifySingleItem error: %v", err)
	}
	if book == nil || book.Title != "Dune" {
		t.Fatalf("unexpected book: %+v", book)
	}

	// AnalyzeBookshelf returns error on canceled context.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := anOK.AnalyzeBookshelf(canceledCtx, []byte("fake"), "image/jpeg", "dummy-key-r119", "", ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from AnalyzeBookshelf, got %v", err)
	}

	// AnalyzeBookshelfWithProgress falls back to single-pass on undecodable image bytes.
	var stages []string
	var stagesMu sync.Mutex
	anFallback := &GeminiAnalyzer{
		clientFactory: func(_ context.Context, _ aiclient.Target, _ ...genai.HTTPOptions) (*genai.Client, error) {
			return nil, errors.New("triage temporary failure")
		},
		runVisionFunc: func(_ context.Context, _ string, _ map[string]any, _ []byte, _, _, _ string, _ interactions.MediaResolution, _ interactions.ThinkingLevel, _ int) (string, error) {
			return `{"items":[{"title":"Foundation","confidence":"high","box_2d":[0,0,500,500]}]}`, nil
		},
	}
	res, err := anFallback.AnalyzeBookshelfWithProgress(context.Background(), []byte("not-an-image"), "image/jpeg", "dummy-key-r119", "", ScanModeFullShelf, func(p ScanProgress) {
		stagesMu.Lock()
		stages = append(stages, p.Stage)
		stagesMu.Unlock()
	})
	if err != nil {
		t.Fatalf("AnalyzeBookshelfWithProgress error: %v", err)
	}
	if res == nil || len(res.Books) != 1 || res.Books[0].Title != "Foundation" {
		t.Fatalf("unexpected ScanResult: %+v", res)
	}
	stagesMu.Lock()
	hasReading := false
	for _, st := range stages {
		if st == "reading" {
			hasReading = true
		}
	}
	stagesMu.Unlock()
	if !hasReading {
		t.Fatalf("expected reading progress stage, got %v", stages)
	}

	// executeTile honors runTileWithResFunc and defaults empty resolution.
	var seenRes interactions.MediaResolution
	anTile := &GeminiAnalyzer{
		runTileWithResFunc: func(_ context.Context, _ string, _ []byte, _, _ string, r interactions.MediaResolution) (string, error) {
			seenRes = r
			return `{"books":[]}`, nil
		},
	}
	if _, err := anTile.executeTile(context.Background(), "prompt", []byte("crop"), "dummy-key-r119", "", ""); err != nil {
		t.Fatalf("executeTile error: %v", err)
	}
	if seenRes == "" {
		t.Fatal("expected executeTile to populate default MediaResolution")
	}

	// Concurrent runVisionInteractionWithConfig against nil-interactions client returns clean error.
	anNilClient := &GeminiAnalyzer{
		clientFactory: func(_ context.Context, _ aiclient.Target, _ ...genai.HTTPOptions) (*genai.Client, error) {
			return &genai.Client{}, nil
		},
	}
	if _, err := anNilClient.runVisionInteractionWithConfig(context.Background(), "p", nil, []byte("x"), "image/jpeg", "dummy-key-r119", config.DefaultVisionModel, interactions.MediaResolutionLow, interactions.ThinkingLevelLow, 16); err == nil {
		t.Fatal("expected error for nil interactions client")
	}
}

func TestProbeGeminiAPIKeyClassificationAndRaceR119(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case strings.Contains(path, config.DefaultVisionModel):
			mode := r.Header.Get("x-goog-api-key")
			switch {
			case strings.Contains(mode, "INV"):
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"message":"API key not valid","status":"INVALID_ARGUMENT"}}`))
			case strings.Contains(mode, "RST"):
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"message":"referer blocked","status":"PERMISSION_DENIED"}}`))
			case strings.Contains(mode, "QTA"):
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":{"message":"quota exceeded","status":"RESOURCE_EXHAUSTED"}}`))
			case strings.Contains(mode, "ERR"):
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`not-json`))
			default:
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"candidates":[]}`))
			}
		case strings.Contains(path, config.DefaultPaidVisionModel):
			if strings.Contains(r.Header.Get("x-goog-api-key"), "PAID") {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"candidates":[]}`))
				return
			}
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"message":"tier required"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	tests := []struct {
		name     string
		key      string
		wantCode string
		wantTier string
	}{
		{"invalid_format", "short", "INVALID_FORMAT", ""},
		{"invalid_key", dummyValidGeminiKeyR119("INV"), "INVALID_KEY", ""},
		{"restricted_key", dummyValidGeminiKeyR119("RST"), "KEY_RESTRICTED", ""},
		{"quota_exceeded", dummyValidGeminiKeyR119("QTA"), "QUOTA_EXCEEDED", ""},
		{"probe_failed_fallback", dummyValidGeminiKeyR119("ERR"), "PROBE_FAILED", ""},
		{"free_tier", dummyValidGeminiKeyR119("FREE"), "OK", "free"},
		{"paid_tier", dummyValidGeminiKeyR119("PAID"), "OK", "paid"},
	}

	var wg sync.WaitGroup
	for _, tc := range tests {
		tc := tc
		wg.Add(1)
		go func() {
			defer wg.Done()
			res := ProbeGeminiAPIKey(context.Background(), tc.key, srv.URL)
			if res.Code != tc.wantCode {
				t.Errorf("%s: code=%q, want %q (msg=%q)", tc.name, res.Code, tc.wantCode, res.Message)
			}
			if res.Tier != tc.wantTier {
				t.Errorf("%s: tier=%q, want %q", tc.name, res.Tier, tc.wantTier)
			}
		}()
	}
	wg.Wait()

	// Offline unreachable port triggers NETWORK_ERROR with redacted message.
	closedSrv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closedURL := closedSrv.URL
	closedSrv.Close()
	netRes := ProbeGeminiAPIKey(context.Background(), dummyValidGeminiKeyR119("NET"), closedURL)
	if netRes.Valid || netRes.Code != "NETWORK_ERROR" {
		t.Fatalf("expected NETWORK_ERROR on closed server, got %+v", netRes)
	}
}

func TestVisionBoxOverlapHelpersR119(t *testing.T) {
	t.Parallel()

	// horizOverlapRatio edge cases.
	if got := horizOverlapRatio([4]int{0, 10, 100, 20}, [4]int{0, 30, 100, 50}); got != 0 {
		t.Fatalf("disjoint horizOverlapRatio = %v, want 0", got)
	}
	if got := horizOverlapRatio([4]int{0, 10, 100, 10}, [4]int{0, 10, 100, 20}); got != 0 {
		t.Fatalf("zero-width horizOverlapRatio = %v, want 0", got)
	}
	if got := horizOverlapRatio([4]int{0, 10, 100, 50}, [4]int{0, 20, 100, 40}); got != 1.0 {
		t.Fatalf("contained horizOverlapRatio = %v, want 1.0", got)
	}

	// boxesSamePhysicalBook vertical mismatch, high overlap, and shifted metadata match.
	a := tileDetection{Book: DetectedBook{Title: "Tintin", Box2D: [4]int{100, 100, 400, 140}}}
	bFarV := tileDetection{Book: DetectedBook{Title: "Tintin", Box2D: [4]int{600, 100, 900, 140}}}
	if boxesSamePhysicalBook(a, bFarV) {
		t.Fatal("expected vertical mismatch not to match same book")
	}
	bHighOverlap := tileDetection{Book: DetectedBook{Title: "Other", Box2D: [4]int{100, 110, 400, 145}}}
	if !boxesSamePhysicalBook(a, bHighOverlap) {
		t.Fatal("expected high overlap to match same physical book")
	}
	bShiftedMeta := tileDetection{Book: DetectedBook{Title: "Tintin", Box2D: [4]int{105, 145, 395, 185}}}
	if !boxesSamePhysicalBook(a, bShiftedMeta) {
		t.Fatal("expected shifted identical metadata to match same physical book")
	}
}

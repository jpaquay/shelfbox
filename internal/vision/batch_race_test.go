package vision

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/genai/interactions/models/apierrors"
)

func TestRunBatchExtractionConcurrentCallsAndDedupDeterminism(t *testing.T) {
	items := []BatchItemRequest{
		{ID: "tile-1", Metadata: map[string]string{"row": "1"}},
		{ID: "tile-2", Metadata: map[string]string{"row": "1"}},
		{ID: "tile-3", Metadata: map[string]string{"row": "2"}},
		{ID: "tile-3"}, // duplicate ID must not collide because batch tracks by index
		{ID: ""},       // empty ID handled cleanly
		{ID: "tile-perm-fail"},
		{ID: "tile-bad-json"},
	}

	responses := []string{
		`{"items":[
			{"box_2d":[10,10,200,80],"title":"Aste\u0301rix le Gaulois","series_name":"Astérix","volume_number":"I","isbn":"978-2-01-210133-9","confidence_score":0.6999},
			{"box_2d":[10,90,200,160],"title":"Dune","authors":"Frank Herbert","isbn":"978-0-441-17271-9","confidence":"high"}
		]}`,
		`{"items":[
			{"box_2d":[12,12,202,82],"title":"Astérix le Gaulois","series_name":"Aste\u0301rix","volume_number":"Tome 01","publisher":"Dargaud","isbn":"978-2-01-210133-3","confidence_score":0.70},
			{"box_2d":[12,92,202,162],"title":"Dune","authors":"Frank Herbert","publisher":"Ace","isbn":"978-0-441-17271-0","confidence":"medium"}
		]}`,
		`{"items":[
			{"box_2d":[300,10,500,80],"title":"Candide","authors":"Voltaire","confidence":"NaN"}
		]}`,
		`{"items":[
			{"box_2d":[300,10,500,80],"title":"Candide","authors":"Voltaire","confidence_score":0.95}
		]}`,
		`{"items":[
			{"box_2d":[300,100,500,170],"title":"Le Petit Prince","authors":"Saint-Exupéry","confidence":"low"}
		]}`,
	}

	const workers = 8
	summaries := make([]BatchSummary, workers)
	var wg sync.WaitGroup

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			var attemptsMu sync.Mutex
			seen := make(map[int]int)
			summaries[idx] = RunBatchExtraction(context.Background(), items, func(_ context.Context, item BatchItemRequest) (string, error) {
				switch item.ID {
				case "tile-perm-fail":
					return "", &apierrors.APIError{StatusCode: 400, Message: "bad request"}
				case "tile-bad-json":
					return `{"items": "not-an-array"}`, nil
				case "tile-1":
					attemptsMu.Lock()
					seen[1]++
					c := seen[1]
					attemptsMu.Unlock()
					if c == 1 {
						return "", &apierrors.APIError{StatusCode: 429, Message: "rate limit"}
					}
					return responses[0], nil
				case "tile-2":
					return responses[1], nil
				case "tile-3":
					attemptsMu.Lock()
					seen[3]++
					c := seen[3]
					attemptsMu.Unlock()
					if c == 1 {
						return responses[2], nil
					}
					return responses[3], nil
				default:
					return responses[4], nil
				}
			}, BatchOptions{
				MaxAttempts: 3,
				BaseDelay:   5 * time.Millisecond,
				MaxDelay:    20 * time.Millisecond,
				Sleep:       func(_ context.Context, _ time.Duration) error { return nil },
			})
		}(w)
	}
	wg.Wait()

	ref := summaries[0]
	if ref.TotalItems != len(items) || ref.SucceededItems != 5 || ref.FailedItems != 2 || !ref.PartialFailure {
		t.Fatalf("unexpected reference summary counts: %+v", ref)
	}
	if ref.TotalRetries != 1 {
		t.Fatalf("expected 1 total retry, got %d", ref.TotalRetries)
	}
	if len(ref.Deduplicated) != 4 {
		t.Fatalf("expected 4 deduplicated books, got %d (%+v)", len(ref.Deduplicated), ref.Deduplicated)
	}
	// Astérix (0.70 accepted), Dune (high accepted), Candide (0.95 accepted), Le Petit Prince (low needs_review).
	if ref.AcceptedCount != 3 || ref.NeedsReviewCount != 1 {
		t.Fatalf("expected 3 accepted / 1 needs_review, got %d / %d", ref.AcceptedCount, ref.NeedsReviewCount)
	}
	assertSchemaCompliance(t, "race_dedup", ref.Deduplicated)

	// Verify complementary field merge & warning propagation across deduped entries.
	byTitle := make(map[string]RoutedDetection)
	for _, rd := range ref.Deduplicated {
		byTitle[NormalizeText(rd.Book.Title)] = rd
	}
	ast := byTitle[NormalizeText("Astérix le Gaulois")]
	if ast.ReviewStatus != ReviewStatusAccepted || ast.Book.Publisher != "Dargaud" || ast.Book.ISBN != "9782012101333" {
		t.Fatalf("unexpected merged Astérix entry: %+v", ast)
	}
	dune := byTitle["dune"]
	if dune.ReviewStatus != ReviewStatusAccepted || dune.Book.Publisher != "Ace" || dune.Book.ISBN != "9780441172719" {
		t.Fatalf("unexpected merged Dune entry: %+v", dune)
	}
	candide := byTitle["candide"]
	if candide.ReviewStatus != ReviewStatusAccepted || !hasWarning(candide.Warnings, "invalid_confidence") {
		t.Fatalf("expected accepted Candide with merged invalid_confidence warning, got %+v", candide)
	}

	// All concurrent goroutines must match identically.
	for i := 1; i < workers; i++ {
		if !reflect.DeepEqual(summaries[i].Deduplicated, ref.Deduplicated) {
			t.Fatalf("worker %d produced non-deterministic dedup output", i)
		}
		if summaries[i].AcceptedCount != ref.AcceptedCount || summaries[i].NeedsReviewCount != ref.NeedsReviewCount {
			t.Fatalf("worker %d routing counts diverged: %+v vs %+v", i, summaries[i], ref)
		}
	}
}

func TestRunBatchExtractionEdgeCasesAndBackoffBounds(t *testing.T) {
	// 1. Empty slice returns non-nil empty Results and Deduplicated.
	empty := RunBatchExtraction(context.Background(), nil, nil, BatchOptions{})
	if empty.TotalItems != 0 || empty.FailedItems != 0 || empty.PartialFailure || empty.Results == nil || empty.Deduplicated == nil {
		t.Fatalf("unexpected empty summary: %+v", empty)
	}

	// 2. Pre-canceled context never invokes fn.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var invoked atomic.Int64
	canceledSum := RunBatchExtraction(ctx, []BatchItemRequest{{ID: "a"}, {ID: "b"}}, func(_ context.Context, _ BatchItemRequest) (string, error) {
		invoked.Add(1)
		return `{"items":[]}`, nil
	}, BatchOptions{})
	if invoked.Load() != 0 || canceledSum.FailedItems != 2 {
		t.Fatalf("expected 0 calls and 2 failures on pre-canceled ctx, got calls=%d sum=%+v", invoked.Load(), canceledSum)
	}
	for _, r := range canceledSum.Results {
		if !errors.Is(r.Err, context.Canceled) || r.Attempts != 0 {
			t.Fatalf("expected context.Canceled with 0 attempts, got %+v", r)
		}
	}

	// 3. Negative/inverted BatchOptions normalize cleanly and deterministicBackoff never overflows.
	norm := (BatchOptions{MaxAttempts: -2, BaseDelay: -10, MaxDelay: -1}).normalized()
	if norm.MaxAttempts <= 0 || norm.BaseDelay <= 0 || norm.MaxDelay < norm.BaseDelay {
		t.Fatalf("invalid normalized options: %+v", norm)
	}
	if d := deterministicBackoff(100, 10*time.Millisecond, 50*time.Millisecond); d != 50*time.Millisecond {
		t.Fatalf("expected capped backoff 50ms, got %v", d)
	}
	if d := deterministicBackoff(10, time.Nanosecond, time.Nanosecond); d != time.Nanosecond {
		t.Fatalf("expected 1ns backoff without overflow, got %v", d)
	}

	// 4. OnRetry hook fires with monotonic capped delays.
	var retryDelays []time.Duration
	var retryAttempts []int
	retrySum := RunBatchExtraction(context.Background(), []BatchItemRequest{{ID: "r"}}, func(_ context.Context, _ BatchItemRequest) (string, error) {
		return "", &apierrors.APIError{StatusCode: 503, Message: "unavailable"}
	}, BatchOptions{
		MaxAttempts: 4,
		BaseDelay:   10 * time.Millisecond,
		MaxDelay:    25 * time.Millisecond,
		Sleep:       func(_ context.Context, _ time.Duration) error { return nil },
		OnRetry: func(id string, attempt int, _ error, delay time.Duration) {
			if id != "r" {
				t.Errorf("unexpected item id %q", id)
			}
			retryAttempts = append(retryAttempts, attempt)
			retryDelays = append(retryDelays, delay)
		},
	})
	if retrySum.FailedItems != 1 || retrySum.TotalRetries != 3 {
		t.Fatalf("unexpected exhausted summary: %+v", retrySum)
	}
	wantAttempts := []int{1, 2, 3}
	wantDelays := []time.Duration{10 * time.Millisecond, 20 * time.Millisecond, 25 * time.Millisecond}
	if !reflect.DeepEqual(retryAttempts, wantAttempts) || !reflect.DeepEqual(retryDelays, wantDelays) {
		t.Fatalf("unexpected retry sequence: attempts=%v delays=%v", retryAttempts, retryDelays)
	}

	// 5. Concurrent executeTileWithRetry calls under -race with injected sleep hook.
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			an := NewGeminiAnalyzer("AIzaSyTestKey123456789012345678901234", "")
			an.TileMaxRetries = 2
			an.TileRetryBaseDelay = 5 * time.Millisecond
			an.SleepFunc = func(_ context.Context, _ time.Duration) error { return nil }
			n := 0
			an.runTileFunc = func(_ context.Context, _ string, _ []byte, _, _ string) (string, error) {
				n++
				if n == 1 {
					return "", errors.New("status 429 too many requests")
				}
				return `{"items":[]}`, nil
			}
			out, retries, err := an.executeTileWithRetry(context.Background(), "p", []byte("img"), "", "", "", nil)
			if err != nil || out != `{"items":[]}` || retries != 1 {
				t.Errorf("unexpected tile retry outcome: out=%q retries=%d err=%v", out, retries, err)
			}
		}()
	}
	wg.Wait()
}

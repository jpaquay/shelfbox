package vision

import (
	"context"
	"errors"
	"sync"
	"time"
)

const (
	defaultBatchMaxAttempts = 3
	maxBatchMaxAttempts     = 10
	defaultBatchBaseDelay   = 100 * time.Millisecond
	defaultBatchMaxDelay    = 5 * time.Second
	maxBatchMaxDelay        = 30 * time.Second
	maxBatchExtractionItems = 100
	maxBatchExtractionTotal = 2000
	maxBatchVisionWorkers   = 4
)

// BatchItemRequest represents one spine-vision extraction unit in a batch.
type BatchItemRequest struct {
	ID       string
	Metadata map[string]string
}

// BatchOptions configures bounded retries, injected sleep hooks, and retry classification.
type BatchOptions struct {
	// MaxAttempts is the total attempt cap per item (initial attempt + retries).
	// Values <= 0 default to 3.
	MaxAttempts int
	// BaseDelay is the initial exponential backoff delay. Values <= 0 default to 100ms.
	BaseDelay time.Duration
	// MaxDelay caps the exponential backoff delay. Values <= 0 default to 5s.
	MaxDelay time.Duration
	// MaxWorkers bounds optional concurrent extraction (<= 1 runs sequentially, capped at 4).
	MaxWorkers int
	// Sleep optionally overrides backoff waiting for deterministic offline tests.
	Sleep func(ctx context.Context, d time.Duration) error
	// IsRetryable classifies whether an error warrants another attempt.
	// Defaults to isRetryableTileError.
	IsRetryable func(ctx context.Context, err error) bool
	// OnRetry is invoked before each retry sleep.
	OnRetry func(itemID string, attempt int, err error, delay time.Duration)
}

// BatchItemResult captures the isolated outcome of one batch item.
type BatchItemResult struct {
	ID          string              `json:"id"`
	Books       []RoutedDetection   `json:"books,omitempty"`
	Accepted    []RoutedDetection   `json:"accepted,omitempty"`
	NeedsReview []RoutedDetection   `json:"needs_review,omitempty"`
	Warnings    []ValidationWarning `json:"warnings,omitempty"`
	Attempts    int                 `json:"attempts"`
	Retries     int                 `json:"retries"`
	Err         error               `json:"-"`
	Error       string              `json:"error,omitempty"`
}

// BatchSummary aggregates per-item results and cross-item deduplicated detections.
type BatchSummary struct {
	TotalItems       int               `json:"total_items"`
	SucceededItems   int               `json:"succeeded_items"`
	FailedItems      int               `json:"failed_items"`
	TotalRetries     int               `json:"total_retries"`
	PartialFailure   bool              `json:"partial_failure"`
	Results          []BatchItemResult `json:"results"`
	Deduplicated     []RoutedDetection `json:"deduplicated"`
	AcceptedCount    int               `json:"accepted_count"`
	NeedsReviewCount int               `json:"needs_review_count"`
	WarningCount     int               `json:"warning_count"`
}

func (o BatchOptions) normalized() BatchOptions {
	if o.MaxAttempts <= 0 {
		o.MaxAttempts = defaultBatchMaxAttempts
	} else if o.MaxAttempts > maxBatchMaxAttempts {
		o.MaxAttempts = maxBatchMaxAttempts
	}
	if o.BaseDelay <= 0 {
		o.BaseDelay = defaultBatchBaseDelay
	} else if o.BaseDelay > maxBatchMaxDelay {
		o.BaseDelay = maxBatchMaxDelay
	}
	if o.MaxDelay <= 0 {
		o.MaxDelay = defaultBatchMaxDelay
	} else if o.MaxDelay > maxBatchMaxDelay {
		o.MaxDelay = maxBatchMaxDelay
	}
	if o.MaxDelay < o.BaseDelay {
		o.MaxDelay = o.BaseDelay
	}
	if o.MaxWorkers > maxBatchVisionWorkers {
		o.MaxWorkers = maxBatchVisionWorkers
	}
	if o.IsRetryable == nil {
		o.IsRetryable = isRetryableTileError
	}
	return o
}

func deterministicBackoff(attempt int, baseDelay, maxDelay time.Duration) time.Duration {
	if baseDelay <= 0 || maxDelay <= 0 {
		return 0
	}
	if maxDelay < baseDelay {
		return maxDelay
	}
	if attempt <= 0 {
		return baseDelay
	}
	delay := baseDelay
	for i := 0; i < attempt; i++ {
		if delay >= maxDelay/2 {
			return maxDelay
		}
		delay *= 2
	}
	return min(delay, maxDelay)
}

// RunBatchExtraction executes fn across items with bounded retries, injected sleep hooks,
// context cancellation, strict JSON schema validation, partial-failure isolation,
// and deterministic cross-item deduplication.
func RunBatchExtraction(
	ctx context.Context,
	items []BatchItemRequest,
	fn func(ctx context.Context, item BatchItemRequest) (string, error),
	opts BatchOptions,
) BatchSummary {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg := opts.normalized()
	summary := BatchSummary{
		TotalItems:   len(items),
		Results:      make([]BatchItemResult, len(items)),
		Deduplicated: make([]RoutedDetection, 0),
	}

	limit := len(items)
	if limit > maxBatchExtractionItems {
		for i := maxBatchExtractionItems; i < len(items); i++ {
			err := errors.New("batch extraction exceeds maximum item limit")
			summary.Results[i] = BatchItemResult{
				ID:    items[i].ID,
				Err:   err,
				Error: err.Error(),
			}
			summary.FailedItems++
		}
		limit = maxBatchExtractionItems
	}

	processOne := func(i int) BatchItemResult {
		item := items[i]
		res := BatchItemResult{ID: item.ID}
		if fn == nil {
			res.Err = errors.New("batch extraction function is nil")
			res.Error = res.Err.Error()
			return res
		}

		var (
			rawOut string
			err    error
		)
		for attempt := 0; attempt < cfg.MaxAttempts; attempt++ {
			if ctxErr := ctx.Err(); ctxErr != nil {
				err = ctxErr
				break
			}
			res.Attempts = attempt + 1
			rawOut, err = fn(ctx, item)
			if err == nil {
				break
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				err = ctxErr
				break
			}
			if attempt+1 >= cfg.MaxAttempts || !cfg.IsRetryable(ctx, err) {
				break
			}
			delay := deterministicBackoff(attempt, cfg.BaseDelay, cfg.MaxDelay)
			res.Retries++
			if cfg.OnRetry != nil {
				cfg.OnRetry(item.ID, attempt+1, err, delay)
			}
			if sleepErr := sleepWithContext(ctx, delay, cfg.Sleep); sleepErr != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					err = ctxErr
				} else {
					err = sleepErr
				}
				break
			}
		}

		if err != nil {
			res.Err = err
			res.Error = err.Error()
			return res
		}

		// Parse strictly without redundant inner cross-item dedup/sort; batch aggregates once below.
		parsed, parseErr := parseVisionResponseStrict(rawOut, false)
		if parseErr != nil {
			res.Err = parseErr
			res.Error = parseErr.Error()
			return res
		}

		res.Books = parsed.Items
		res.Accepted = parsed.Accepted
		res.NeedsReview = parsed.NeedsReview
		res.Warnings = parsed.Warnings
		return res
	}

	workers := cfg.MaxWorkers
	if workers <= 1 || limit <= 1 {
		for i := 0; i < limit; i++ {
			summary.Results[i] = processOne(i)
		}
	} else {
		if workers > limit {
			workers = limit
		}
		sem := make(chan struct{}, workers)
		var wg sync.WaitGroup
		for i := 0; i < limit; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				if ctxErr := ctx.Err(); ctxErr != nil {
					summary.Results[idx] = BatchItemResult{
						ID:    items[idx].ID,
						Err:   ctxErr,
						Error: ctxErr.Error(),
					}
					return
				}
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-ctx.Done():
					ctxErr := ctx.Err()
					summary.Results[idx] = BatchItemResult{
						ID:    items[idx].ID,
						Err:   ctxErr,
						Error: ctxErr.Error(),
					}
					return
				}
				summary.Results[idx] = processOne(idx)
			}(i)
		}
		wg.Wait()
	}

	var allRouted []RoutedDetection
	for i := 0; i < limit; i++ {
		res := summary.Results[i]
		summary.TotalRetries += res.Retries
		if res.Err != nil {
			summary.FailedItems++
			continue
		}
		summary.WarningCount += len(res.Warnings)
		summary.SucceededItems++
		rem := maxBatchExtractionTotal - len(allRouted)
		if rem > 0 {
			if len(res.Books) > rem {
				allRouted = append(allRouted, res.Books[:rem]...)
			} else {
				allRouted = append(allRouted, res.Books...)
			}
		}
	}

	deduped := DeduplicateRoutedDetections(allRouted)
	SortRoutedDetectionsByShelf(deduped)
	summary.Deduplicated = deduped
	for _, rd := range deduped {
		if rd.ReviewStatus == ReviewStatusAccepted {
			summary.AcceptedCount++
		} else {
			summary.NeedsReviewCount++
		}
	}
	summary.PartialFailure = summary.FailedItems > 0 && summary.SucceededItems > 0
	return summary
}

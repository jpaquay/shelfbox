package vision

import (
	"context"
	"errors"
	"time"
)

const (
	defaultBatchMaxAttempts = 3
	maxBatchMaxAttempts     = 10
	defaultBatchBaseDelay   = 100 * time.Millisecond
	defaultBatchMaxDelay    = 5 * time.Second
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
	}
	if o.MaxDelay <= 0 {
		o.MaxDelay = defaultBatchMaxDelay
	}
	if o.MaxDelay < o.BaseDelay {
		o.MaxDelay = o.BaseDelay
	}
	if o.IsRetryable == nil {
		o.IsRetryable = isRetryableTileError
	}
	return o
}

func deterministicBackoff(attempt int, baseDelay, maxDelay time.Duration) time.Duration {
	if attempt <= 0 {
		return min(baseDelay, maxDelay)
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

	var allRouted []RoutedDetection
	for i, item := range items {
		res := BatchItemResult{ID: item.ID}
		if fn == nil {
			res.Err = errors.New("batch extraction function is nil")
			res.Error = res.Err.Error()
			summary.Results[i] = res
			summary.FailedItems++
			continue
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
			if attempt+1 >= cfg.MaxAttempts || !cfg.IsRetryable(ctx, err) {
				break
			}
			delay := deterministicBackoff(attempt, cfg.BaseDelay, cfg.MaxDelay)
			res.Retries++
			if cfg.OnRetry != nil {
				cfg.OnRetry(item.ID, attempt+1, err, delay)
			}
			if sleepErr := sleepWithContext(ctx, delay, cfg.Sleep); sleepErr != nil {
				err = sleepErr
				break
			}
		}

		summary.TotalRetries += res.Retries
		if err != nil {
			res.Err = err
			res.Error = err.Error()
			summary.Results[i] = res
			summary.FailedItems++
			continue
		}

		parsed, parseErr := ParseVisionResponseStrict(rawOut)
		if parseErr != nil {
			res.Err = parseErr
			res.Error = parseErr.Error()
			summary.Results[i] = res
			summary.FailedItems++
			continue
		}

		res.Books = parsed.Items
		res.Accepted = parsed.Accepted
		res.NeedsReview = parsed.NeedsReview
		res.Warnings = parsed.Warnings
		summary.WarningCount += len(parsed.Warnings)
		summary.Results[i] = res
		summary.SucceededItems++
		allRouted = append(allRouted, parsed.Items...)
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

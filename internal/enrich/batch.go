package enrich

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"google.golang.org/genai"
	"google.golang.org/genai/interactions/models/apierrors"
)

const (
	defaultEnrichMaxAttempts = 3
	maxEnrichMaxAttempts     = 10
	defaultEnrichBaseDelay   = 100 * time.Millisecond
	defaultEnrichMaxDelay    = 5 * time.Second
	maxEnrichMaxDelay        = 30 * time.Second
	maxBatchEnrichQueries    = 200
	maxBatchEnrichWorkers    = 4
)

// BatchEnrichOptions configures bounded retries and injected sleep hooks for batch enrichment.
type BatchEnrichOptions struct {
	MaxAttempts int
	BaseDelay   time.Duration
	MaxDelay    time.Duration
	// MaxWorkers bounds optional concurrent query execution (<= 1 runs sequentially, capped at 4).
	MaxWorkers  int
	Sleep       func(ctx context.Context, d time.Duration) error
	IsRetryable func(ctx context.Context, err error) bool
	OnRetry     func(index int, attempt int, err error, delay time.Duration)
}

// BatchEnrichResult captures the isolated enrichment outcome for a single query.
type BatchEnrichResult struct {
	Index      int                 `json:"index"`
	Query      SearchQuery         `json:"query"`
	Candidates []MetadataCandidate `json:"candidates,omitempty"`
	Attempts   int                 `json:"attempts"`
	Retries    int                 `json:"retries"`
	Err        error               `json:"-"`
	Error      string              `json:"error,omitempty"`
}

// BatchEnrichSummary aggregates isolated batch enrichment outcomes.
type BatchEnrichSummary struct {
	TotalItems     int                 `json:"total_items"`
	SucceededItems int                 `json:"succeeded_items"`
	FailedItems    int                 `json:"failed_items"`
	TotalRetries   int                 `json:"total_retries"`
	PartialFailure bool                `json:"partial_failure"`
	Results        []BatchEnrichResult `json:"results"`
}

// ErrTransientEnrich marks a transient enrichment failure eligible for bounded retry.
var ErrTransientEnrich = errors.New("transient enrichment error")

func (o BatchEnrichOptions) normalized() BatchEnrichOptions {
	if o.MaxAttempts <= 0 {
		o.MaxAttempts = defaultEnrichMaxAttempts
	} else if o.MaxAttempts > maxEnrichMaxAttempts {
		o.MaxAttempts = maxEnrichMaxAttempts
	}
	if o.BaseDelay <= 0 {
		o.BaseDelay = defaultEnrichBaseDelay
	} else if o.BaseDelay > maxEnrichMaxDelay {
		o.BaseDelay = maxEnrichMaxDelay
	}
	if o.MaxDelay <= 0 {
		o.MaxDelay = defaultEnrichMaxDelay
	} else if o.MaxDelay > maxEnrichMaxDelay {
		o.MaxDelay = maxEnrichMaxDelay
	}
	if o.MaxDelay < o.BaseDelay {
		o.MaxDelay = o.BaseDelay
	}
	if o.MaxWorkers > maxBatchEnrichWorkers {
		o.MaxWorkers = maxBatchEnrichWorkers
	}
	if o.IsRetryable == nil {
		o.IsRetryable = isRetryableEnrichError
	}
	return o
}

func isRetryableEnrichError(ctx context.Context, err error) bool {
	if err == nil || (ctx != nil && ctx.Err() != nil) {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	var interactionsErr *apierrors.APIError
	if errors.As(err, &interactionsErr) && interactionsErr != nil {
		return isRetryableEnrichHTTPStatus(interactionsErr.StatusCode)
	}
	var genaiErr genai.APIError
	if errors.As(err, &genaiErr) {
		return isRetryableEnrichHTTPStatus(genaiErr.Code)
	}
	var genaiErrPtr *genai.APIError
	if errors.As(err, &genaiErrPtr) && genaiErrPtr != nil {
		return isRetryableEnrichHTTPStatus(genaiErrPtr.Code)
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrTransientEnrich) {
		return true
	}
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "http 401") ||
		strings.Contains(lower, "http 403") ||
		strings.Contains(lower, "status 401") ||
		strings.Contains(lower, "status 403") ||
		strings.Contains(lower, "api_key_invalid") ||
		strings.Contains(lower, "api key not valid") ||
		strings.Contains(lower, "permission_denied") {
		return false
	}
	return strings.Contains(lower, "http 408") ||
		strings.Contains(lower, "status 408") ||
		strings.Contains(lower, "request timeout") ||
		strings.Contains(lower, "http 429") ||
		strings.Contains(lower, "status 429") ||
		strings.Contains(lower, "http 500") ||
		strings.Contains(lower, "status 500") ||
		strings.Contains(lower, "http 502") ||
		strings.Contains(lower, "status 502") ||
		strings.Contains(lower, "http 503") ||
		strings.Contains(lower, "status 503") ||
		strings.Contains(lower, "http 504") ||
		strings.Contains(lower, "status 504") ||
		strings.Contains(lower, "timeout") ||
		strings.Contains(lower, "temporary") ||
		strings.Contains(lower, "too many requests") ||
		strings.Contains(lower, "resource_exhausted") ||
		strings.Contains(lower, "service unavailable") ||
		strings.Contains(lower, "overloaded")
}

func isRetryableEnrichHTTPStatus(code int) bool {
	switch code {
	case 408, 429, 500, 502, 503, 504:
		return true
	default:
		return false
	}
}

func enrichBackoff(attempt int, baseDelay, maxDelay time.Duration) time.Duration {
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

func sleepEnrichWithContext(ctx context.Context, delay time.Duration, sleepFn func(context.Context, time.Duration) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if delay <= 0 {
		return nil
	}
	if sleepFn != nil {
		return sleepFn(ctx, delay)
	}
	timer := time.NewTimer(delay)
	select {
	case <-ctx.Done():
		timer.Stop()
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// RunBatchSearch executes fn across queries with bounded retries, injected sleep hooks,
// context cancellation, and per-item error isolation.
func RunBatchSearch(
	ctx context.Context,
	queries []SearchQuery,
	fn func(ctx context.Context, q SearchQuery) ([]MetadataCandidate, error),
	opts BatchEnrichOptions,
) BatchEnrichSummary {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg := opts.normalized()
	summary := BatchEnrichSummary{
		TotalItems: len(queries),
		Results:    make([]BatchEnrichResult, len(queries)),
	}

	limit := len(queries)
	if limit > maxBatchEnrichQueries {
		for i := maxBatchEnrichQueries; i < len(queries); i++ {
			err := errors.New("batch search exceeds maximum query limit")
			summary.Results[i] = BatchEnrichResult{
				Index: i,
				Query: queries[i],
				Err:   err,
				Error: err.Error(),
			}
			summary.FailedItems++
		}
		limit = maxBatchEnrichQueries
	}

	processOne := func(i int) BatchEnrichResult {
		q := queries[i]
		res := BatchEnrichResult{Index: i, Query: q}
		if fn == nil {
			res.Err = errors.New("batch search function is nil")
			res.Error = res.Err.Error()
			return res
		}

		var (
			cands []MetadataCandidate
			err   error
		)
		for attempt := 0; attempt < cfg.MaxAttempts; attempt++ {
			if ctxErr := ctx.Err(); ctxErr != nil {
				err = ctxErr
				break
			}
			res.Attempts = attempt + 1
			cands, err = fn(ctx, q)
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
			delay := enrichBackoff(attempt, cfg.BaseDelay, cfg.MaxDelay)
			res.Retries++
			if cfg.OnRetry != nil {
				cfg.OnRetry(i, attempt+1, err, delay)
			}
			if sleepErr := sleepEnrichWithContext(ctx, delay, cfg.Sleep); sleepErr != nil {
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
		res.Candidates = rankAndDedup(q, cands)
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
		jobs := make(chan int, limit)
		for i := 0; i < limit; i++ {
			jobs <- i
		}
		close(jobs)
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for idx := range jobs {
					summary.Results[idx] = processOne(idx)
				}
			}()
		}
		wg.Wait()
	}

	for i := 0; i < limit; i++ {
		res := summary.Results[i]
		summary.TotalRetries += res.Retries
		if res.Err != nil {
			summary.FailedItems++
		} else {
			summary.SucceededItems++
		}
	}

	summary.PartialFailure = summary.FailedItems > 0 && summary.SucceededItems > 0
	return summary
}

// BatchSearchMatches enriches multiple queries with bounded retry on transient upstream
// errors and isolates failures per query so healthy items still return candidates.
func (s *Service) BatchSearchMatches(ctx context.Context, queries []SearchQuery, opts BatchEnrichOptions) BatchEnrichSummary {
	return RunBatchSearch(ctx, queries, func(callCtx context.Context, q SearchQuery) ([]MetadataCandidate, error) {
		if s == nil {
			return nil, errors.New("enrich service is nil")
		}
		cands, hadTransient := s.searchMatchesWithStatus(callCtx, q)
		if len(cands) == 0 && callCtx.Err() != nil {
			return nil, callCtx.Err()
		}
		if len(cands) == 0 && hadTransient {
			return nil, ErrTransientEnrich
		}
		return cands, nil
	}, opts)
}

package enrich

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestEnrichEdgesR40_BatchAndRetryRaceAndBounds(t *testing.T) {
	t.Parallel()

	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			errs := []error{
				nil,
				context.Canceled,
				context.DeadlineExceeded,
				errors.New("rate limit exceeded (429)"),
				errors.New("HTTP 503 Service Unavailable"),
				errors.New("connection reset by peer"),
				errors.New("malformed JSON body"),
			}
			for _, err := range errs {
				_ = isRetryableEnrichError(context.Background(), err)
			}

			dur := enrichBackoff(n%10, time.Second, 5*time.Second)
			if dur < 0 {
				t.Errorf("negative backoff: %v", dur)
			}
		}(i)
	}
	wg.Wait()
}

func TestEnrichEdgesR40_TruncateAndSanitizeExtremeInputs(t *testing.T) {
	t.Parallel()

	longStr := string(make([]byte, 5000))
	for i := range longStr {
		longStr = longStr[:i] + "a" + longStr[i+1:]
	}
	truncated := truncateEnrichField(longStr, 100)
	if len(truncated) > 120 {
		t.Errorf("truncateEnrichField failed to bound length: len=%d", len(truncated))
	}

	badURLs := []string{
		"",
		"   ",
		"http://127.0.0.1/cover.jpg",
		"http://10.0.0.1/cover.jpg",
		"http://[fd00::1]/cover.jpg",
		"ftp://example.com/cover.jpg",
		"javascript:alert(1)",
		"https://example.com/cover?.jpg",
	}
	for _, u := range badURLs {
		sanitized := sanitizeCoverURL(u)
		if sanitized != "" && (len(sanitized) > 8 && sanitized[:4] != "http") {
			t.Errorf("sanitizeCoverURL(%q) = %q", u, sanitized)
		}
	}
}

func TestEnrichEdgesR40_BatchSearchCancellationRace(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()

	queries := []SearchQuery{
		{Title: "Book 1"},
		{Title: "Book 2"},
		{Title: "Book 3"},
	}

	fn := func(ctx context.Context, q SearchQuery) ([]MetadataCandidate, error) {
		time.Sleep(20 * time.Millisecond)
		return []MetadataCandidate{{Title: q.Title}}, nil
	}

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = RunBatchSearch(ctx, queries, fn, BatchEnrichOptions{})
		}()
	}
	wg.Wait()
}

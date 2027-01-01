package vision

import (
	"context"
	"errors"
	"math"
	"sync"
	"testing"
	"time"
)

func TestVisionEdgesR40_EstimateBooksAndRetryableTileError(t *testing.T) {
	t.Parallel()

	inputs := []float64{0, -1, 10.5, math.NaN(), math.Inf(1), math.Inf(-1), 1e9}
	for _, val := range inputs {
		res := estimateTotalBooks(val)
		if res < 0 {
			t.Errorf("estimateTotalBooks(%v) = %v (negative)", val, res)
		}
	}

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			errs := []error{nil, context.Canceled, context.DeadlineExceeded, errors.New("rate limit 429"), errors.New("internal server error 500")}
			for _, err := range errs {
				_ = isRetryableTileError(context.Background(), err)
			}
		}(i)
	}
	wg.Wait()
}

func TestVisionEdgesR40_BatchExtractionRaceAndBounds(t *testing.T) {
	t.Parallel()

	analyzer := NewGeminiAnalyzer("dummy-key-r40", "")

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer cancel()
			_, _ = analyzer.TriageImage(ctx, []byte("fake-image-bytes"), "image/jpeg", "")
		}()
	}
	wg.Wait()
}

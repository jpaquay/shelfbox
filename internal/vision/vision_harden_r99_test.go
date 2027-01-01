package vision

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"google.golang.org/genai/interactions/models/apierrors"
)

func TestVisionHardenR99_TypedNilAPIErrorDoesNotPanic(t *testing.T) {
	t.Parallel()

	var nilAPIErr *apierrors.APIError
	wrapped := fmt.Errorf("upstream failure: %w", nilAPIErr)

	if isRetryableTileError(context.Background(), wrapped) {
		t.Fatalf("expected typed-nil *apierrors.APIError to be non-retryable without panicking")
	}
	if isNonRetryableVisionAuthErr(wrapped) {
		t.Fatalf("expected typed-nil *apierrors.APIError not to be classified as auth error")
	}
	delay := computeRetryDelay(wrapped, 0, 10*time.Millisecond)
	if delay < 10*time.Millisecond || delay > maxTileRetryDelay {
		t.Fatalf("unexpected retry delay for typed-nil *apierrors.APIError: %v", delay)
	}
}

func TestVisionHardenR99_ConcurrentTypedNilAPIErrorClassificationRace(t *testing.T) {
	t.Parallel()

	var nilAPIErr *apierrors.APIError
	wrapped := fmt.Errorf("wrapped: %w", nilAPIErr)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			if isRetryableTileError(context.Background(), wrapped) {
				t.Errorf("worker %d: expected non-retryable", id)
			}
			if isNonRetryableVisionAuthErr(wrapped) {
				t.Errorf("worker %d: expected non-auth", id)
			}
			if d := computeRetryDelay(wrapped, id%3, 5*time.Millisecond); d <= 0 || d > maxTileRetryDelay {
				t.Errorf("worker %d: invalid delay %v", id, d)
			}
		}(i)
	}
	wg.Wait()
}

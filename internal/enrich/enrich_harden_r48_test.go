package enrich

import (
	"context"
	"sync"
	"testing"
)

func TestEnrichHardenR48_NilDroppedJobsGuard(t *testing.T) {
	t.Parallel()

	var nilSvc *Service
	if got := nilSvc.DroppedJobs(); got != 0 {
		t.Fatalf("(*Service)(nil).DroppedJobs() = %d, want 0", got)
	}
}

func TestEnrichHardenR48_ConcurrentStartStopLifecycleRace(t *testing.T) {
	t.Parallel()

	for iter := 0; iter < 20; iter++ {
		svc := NewService(nil, t.TempDir(), "dummy-key-r48", "")
		ctx, cancel := context.WithCancel(context.Background())

		var wg sync.WaitGroup
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				svc.Start(ctx)
			}()
		}
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				svc.Stop()
			}()
		}
		wg.Wait()

		// Starting after Stop must be a safe no-op and must not leak workers or race with WaitGroup.
		svc.Start(ctx)
		svc.Stop()
		cancel()
	}
}

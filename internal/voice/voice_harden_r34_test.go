package voice

import (
	"context"
	"testing"
)

func TestVoiceHardenR34_ToolsAndNormalizationRace(t *testing.T) {
	t.Parallel()

	t.Run("ConcurrentToolExecutionAndNormalization", func(t *testing.T) {
		t.Parallel()
		const workers = 10
		errs := make(chan error, workers)
		for i := 0; i < workers; i++ {
			go func() {
				norm := NormalizeVoice("  Voice Assistant R34  ")
				if norm == "" {
					errs <- context.Canceled
					return
				}
				decls := ToolDeclarations()
				if len(decls) == 0 {
					errs <- context.Canceled
					return
				}
				errs <- nil
			}()
		}
		for i := 0; i < workers; i++ {
			if err := <-errs; err != nil {
				t.Fatalf("unexpected error in voice r34 test: %v", err)
			}
		}
	})
}

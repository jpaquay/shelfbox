package vision

import (
	"testing"
)

func TestVisionHardenR34_BatchAndDecisionEdges(t *testing.T) {
	t.Parallel()

	t.Run("ConcurrentISBNAndSanitizeRace", func(t *testing.T) {
		t.Parallel()
		const workers = 10
		ch := make(chan struct{}, workers)
		for i := 0; i < workers; i++ {
			go func() {
				defer func() { ch <- struct{}{} }()
				s := SanitizeISBN("9780132350884")
				if !IsValidISBN13(s) {
					t.Errorf("expected valid ISBN-13")
				}
			}()
		}
		for i := 0; i < workers; i++ {
			<-ch
		}
	})
}

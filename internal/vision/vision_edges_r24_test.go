package vision

import (
	"strings"
	"sync"
	"testing"
)

func TestVisionEdgesR24_ConcurrentTextNormAndTileGeometryRace(t *testing.T) {
	var wg sync.WaitGroup
	workers := 8
	iterations := 30

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				longText := strings.Repeat("Spine Vision Title R24 ", 6)
				_ = NormalizeText(longText)
				_ = FoldLatin(longText)

				tp := tilePlan{
					CutLeft:  id%2 == 0,
					CutRight: id%3 == 0,
				}
				box := [4]int{id * 10, j * 5, id*10 + 50, j*5 + 50}
				_, _ = evaluateCutProximity(box, tp)

				score, ok, status := RouteConfidenceLevel("high", nil)
				_ = score
				_ = ok
				_ = status
			}
		}(i)
	}
	wg.Wait()
}

func TestVisionEdgesR24_ConfidenceAndSanitizeISBNEdgeCases(t *testing.T) {
	s1 := SanitizeISBN(strings.Repeat("978013", 3))
	_ = s1

	score, ok, status := RouteConfidenceLevel("0.85", nil)
	if !ok || score != 0.85 {
		t.Errorf("unexpected routing for 0.85: score=%f ok=%v status=%s", score, ok, status)
	}

	score2, ok2, status2 := RouteConfidenceLevel("invalid", nil)
	if ok2 || score2 != 0.0 {
		t.Errorf("expected false for invalid confidence, got ok=%v score=%f status=%s", ok2, score2, status2)
	}
	_ = status2
}

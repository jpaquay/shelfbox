package vision

import (
	"strings"
	"sync"
	"testing"
)

func TestVisionEdgesR20_ConcurrentTileAndParserRace(t *testing.T) {
	var wg sync.WaitGroup
	workers := 6
	iterations := 20

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				// Exercise normalization and folding under race condition
				_ = FoldLatin(strings.Repeat("Shelf Vision R20 ", 4))
				_ = NormalizeText(strings.Repeat("Spine Title 999 ", 4))
			}
		}(i)
	}
	wg.Wait()
}

func TestVisionEdgesR20_TileGeometryAndConfidenceBounds(t *testing.T) {
	tp := tilePlan{
		CutLeft:  false,
		CutRight: true,
	}
	box := [4]int{10, 10, 100, 100}
	touches, dist := evaluateCutProximity(box, tp)
	_ = touches
	if dist < 0 {
		t.Errorf("expected non-negative distance, got %d", dist)
	}

	// Validate confidence rating boundary handling
	score, ok, status := RouteConfidenceLevel("high", nil)
	if !ok || score < 0.70 || status != ReviewStatusAccepted {
		t.Errorf("unexpected confidence routing for high: score=%f ok=%v status=%s", score, ok, status)
	}

	score2, ok2, status2 := RouteConfidenceLevel("low", nil)
	if !ok2 || status2 != ReviewStatusNeedsReview {
		t.Errorf("unexpected confidence routing for low: score=%f ok=%v status=%s", score2, ok2, status2)
	}

	_, _ = NormalizeConfidenceScore(strings.Repeat("m", 6), nil)
}

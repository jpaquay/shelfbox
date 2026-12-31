package vision

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/aiclient"
)

func TestVisionEdgesR15_TriageAndDetailedConcurrencyRace(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"[]"}]}}]}`))
	}))
	defer srv.Close()

	dummyKey := strings.Repeat("v", 40)
	target := aiclient.ForAPIKey(dummyKey)
	analyzer := NewGeminiAnalyzerWithTarget(target, "gemini-2.5-flash")

	var wg sync.WaitGroup
	workers := 8
	iterations := 25

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				imgBytes := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 0x4A, 0x46, 0x49, 0x46, 0xFF, 0xD9}
				_, _ = analyzer.TriageSingleItem(ctx, imgBytes, "image/jpeg", dummyKey)
				_, _ = analyzer.IdentifySingleItem(ctx, imgBytes, "image/jpeg", dummyKey, "gemini-2.5-flash")
				cancel()
			}
		}(i)
	}

	wg.Wait()
}

func TestVisionEdgesR15_EvaluateCutProximityAndBounds(t *testing.T) {
	tp := tilePlan{
		CutLeft:  true,
		CutRight: true,
	}
	box1 := [4]int{5, 5, 50, 50}
	touches, minDist := evaluateCutProximity(box1, tp)
	_ = touches
	if minDist < 0 {
		t.Errorf("expected non-negative min distance, got %d", minDist)
	}

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = FoldLatin(strings.Repeat("Shelf Analysis ", 5))
			_ = NormalizeText(strings.Repeat("Book Title 123 ", 5))
			_, _, _ = ValidateImageBounds([]byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 0x4A, 0x46, 0x49, 0x46, 0xFF, 0xD9}, 4096, 10000000)
		}()
	}
	wg.Wait()
}

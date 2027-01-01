package vision

import (
	"context"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/aiclient"
	"google.golang.org/genai"
	"google.golang.org/genai/interactions/models/decisions"
)

func TestVisionHardenR37_EstimateTotalBooksAndDecisionNonFinite(t *testing.T) {
	t.Parallel()

	if got := estimateTotalBooks(math.NaN()); got != 5 {
		t.Fatalf("estimateTotalBooks(NaN) = %v, want 5", got)
	}
	if got := estimateTotalBooks(math.Inf(-1)); got != 5 {
		t.Fatalf("estimateTotalBooks(-Inf) = %v, want 5", got)
	}
	if got := estimateTotalBooks(math.Inf(1)); got != 145 {
		t.Fatalf("estimateTotalBooks(+Inf) = %v, want 145", got)
	}

	if tr := parseDecisionResponse(nil, 12); tr == nil || tr.LatencyMs != 12 {
		t.Fatalf("parseDecisionResponse(nil) unexpected: %+v", tr)
	}
	if tr := parseSingleItemDecisionResponse(nil, 7); tr == nil || tr.LatencyMs != 7 {
		t.Fatalf("parseSingleItemDecisionResponse(nil) unexpected: %+v", tr)
	}

	nanScore := &decisions.CreateDecisionResponse{
		Answers: map[string]decisions.Answer{
			"contains_books": decisions.NewAnswer(decisions.NoulAnswer{Noul: math.NaN()}),
			"spine_density":  decisions.NewAnswer(decisions.ScoreAnswer{Score: math.NaN()}),
			"shot_type":      decisions.NewAnswer(decisions.ChoiceAnswer{Choice: "dense_single_shelf", Confidence: math.Inf(1)}),
		},
	}
	tr := parseDecisionResponse(nanScore, 5)
	if math.IsNaN(tr.ContainsBooksProb) || math.IsNaN(tr.DensityScore) || math.IsInf(tr.ShotConfidence, 0) {
		t.Fatalf("non-finite values leaked into ScanTriage: %+v", tr)
	}
}

func TestVisionHardenR37_NilReceiverNilContextAndNilSubClients(t *testing.T) {
	t.Parallel()

	var nilAnalyzer *GeminiAnalyzer
	if _, err := nilAnalyzer.AnalyzeBookshelf(nil, nil, "image/jpeg", "", "", ""); err == nil {
		t.Fatal("expected error for nil analyzer AnalyzeBookshelf")
	}
	if _, err := nilAnalyzer.AnalyzeBookshelfDetailed(nil, nil, "image/jpeg", "", "", ""); err == nil {
		t.Fatal("expected error for nil analyzer AnalyzeBookshelfDetailed")
	}
	if _, err := nilAnalyzer.IdentifySingleItem(nil, nil, "image/jpeg", "", ""); err == nil {
		t.Fatal("expected error for nil analyzer IdentifySingleItem")
	}
	if _, err := nilAnalyzer.TriageImage(nil, nil, "image/jpeg", ""); err == nil {
		t.Fatal("expected error for nil analyzer TriageImage")
	}
	if _, err := nilAnalyzer.TriageSingleItem(nil, nil, "image/jpeg", ""); err == nil {
		t.Fatal("expected error for nil analyzer TriageSingleItem")
	}

	if err := sleepWithContext(nil, 0, nil); err != nil {
		t.Fatalf("sleepWithContext(nil, 0) error: %v", err)
	}
	if !isRetryableTileError(nil, context.DeadlineExceeded) {
		t.Fatal("expected deadline exceeded to be retryable with nil ctx")
	}
	res := ProbeGeminiAPIKey(nil, "not-a-valid-key")
	if res.Valid || res.Code != "INVALID_FORMAT" {
		t.Fatalf("unexpected ProbeGeminiAPIKey result: %+v", res)
	}

	an := NewGeminiAnalyzer("dummy-key-r37", "")
	an.clientFactory = func(ctx context.Context, target aiclient.Target, opts ...genai.HTTPOptions) (*genai.Client, error) {
		return &genai.Client{}, nil
	}
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := an.TriageImage(context.Background(), []byte("img"), "image/jpeg", ""); err == nil {
				t.Errorf("expected error for nil Decisions client")
			}
			if _, err := an.runVisionInteractionWithConfig(context.Background(), "p", shelfSchema, []byte("img"), "image/jpeg", "", "", "", "", 10); err == nil {
				t.Errorf("expected error for nil Interactions client")
			}
		}()
	}
	wg.Wait()
}

func TestVisionHardenR37_BoxIoUOverflowAndBatchBackoffBounds(t *testing.T) {
	t.Parallel()

	big := [4]int{0, 0, math.MaxInt / 2, math.MaxInt / 2}
	iou := boxIoU(big, big)
	if math.IsNaN(iou) || iou < 0.99 || iou > 1.01 {
		t.Fatalf("boxIoU(big, big) = %v, want ~1", iou)
	}
	inverted := [4]int{500, 100, 100, 500}
	if got := boxIoU(inverted, [4]int{0, 0, 1000, 1000}); got != 0 {
		t.Fatalf("boxIoU(inverted) = %v, want 0", got)
	}

	norm := (BatchOptions{BaseDelay: 24 * time.Hour, MaxDelay: 48 * time.Hour}).normalized()
	if norm.BaseDelay > maxBatchMaxDelay || norm.MaxDelay > maxBatchMaxDelay {
		t.Fatalf("expected delays capped at %v, got base=%v max=%v", maxBatchMaxDelay, norm.BaseDelay, norm.MaxDelay)
	}
	if got := deterministicBackoff(3, -time.Second, 5*time.Second); got != 0 {
		t.Fatalf("deterministicBackoff negative base = %v, want 0", got)
	}
	if got := deterministicBackoff(0, 10*time.Second, 5*time.Second); got != 5*time.Second {
		t.Fatalf("deterministicBackoff inverted = %v, want 5s", got)
	}
}

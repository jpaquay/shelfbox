package vision

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jpaquay/shelfbox/internal/aiclient"
	"github.com/jpaquay/shelfbox/internal/config"
	"google.golang.org/genai"
	"google.golang.org/genai/interactions/models/decisions"
	"google.golang.org/genai/interactions/models/interactions"
)

func TestVisionHardenR59_IdentifySingleItemCancelDuringEscalation(t *testing.T) {
	t.Parallel()

	imgBytes := makeTestJPEGBytesR53(t)
	ctx, cancel := context.WithCancel(context.Background())
	var visionCalls atomic.Int64

	an := NewGeminiAnalyzer("dummy-key-r59", "")
	an.runSingleTriageFunc = func(_ context.Context, _ []byte, _, _ string) (*SingleItemTriage, error) {
		return &SingleItemTriage{
			ContainsBookProb: 0.95,
			ShotSubject:      "front_cover",
			TextLegibility:   "clear_large",
		}, nil
	}
	an.runVisionFunc = func(_ context.Context, _ string, _ map[string]any, _ []byte, _, _, _ string, _ interactions.MediaResolution, _ interactions.ThinkingLevel, _ int) (string, error) {
		n := visionCalls.Add(1)
		if n == 1 {
			// Return empty items on the fast path to trigger escalation.
			return `{"items":[]}`, nil
		}
		cancel()
		return "", context.Canceled
	}

	_, err := an.IdentifySingleItemDetailed(ctx, imgBytes, "image/jpeg", "", "")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled during escalation, got %v", err)
	}
	if got := visionCalls.Load(); got != 2 {
		t.Fatalf("expected 2 vision calls (fast + escalation), got %d", got)
	}
}

func TestVisionHardenR59_AnalyzeDetailedDirectSingleCancelAndAuthDuringEscalation(t *testing.T) {
	t.Parallel()

	decisionSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		resp := &decisions.CreateDecisionResponse{
			Answers: map[string]decisions.Answer{
				"contains_books":    decisions.NewAnswer(decisions.NoulAnswer{Noul: 0.95}),
				"shot_type":         decisions.NewAnswer(decisions.ChoiceAnswer{Choice: "single_item", Confidence: 0.95}),
				"spine_density":     decisions.NewAnswer(decisions.ScoreAnswer{Score: 0.2}),
				"has_glare":         decisions.NewAnswer(decisions.NoulAnswer{Noul: 0.0}),
				"has_narrow_spines": decisions.NewAnswer(decisions.NoulAnswer{Noul: 0.0}),
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(decisionSrv.Close)

	imgBytes := makeTestJPEGBytesR53(t)
	newAnalyzer := func() *GeminiAnalyzer {
		an := NewGeminiAnalyzer("dummy-key-r59", "")
		an.clientFactory = func(ctx context.Context, target aiclient.Target, _ ...genai.HTTPOptions) (*genai.Client, error) {
			return genai.NewClient(ctx, &genai.ClientConfig{
				Backend: genai.BackendGeminiAPI,
				APIKey:  target.APIKey,
				HTTPOptions: genai.HTTPOptions{
					BaseURL:    decisionSrv.URL,
					APIVersion: "v1beta",
				},
			})
		}
		return an
	}

	t.Run("cancel_during_escalation_stops_before_layout_fallback", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		var calls atomic.Int64
		an := newAnalyzer()
		an.runVisionFunc = func(_ context.Context, _ string, _ map[string]any, _ []byte, _, _, model string, _ interactions.MediaResolution, _ interactions.ThinkingLevel, _ int) (string, error) {
			n := calls.Add(1)
			if n == 1 {
				if model != config.ModelGemini35FlashLite {
					t.Errorf("call 1 model = %q, want %q", model, config.ModelGemini35FlashLite)
				}
				return `{"items":[]}`, nil
			}
			if model != config.ModelGemini4Helium {
				t.Errorf("call 2 model = %q, want %q", model, config.ModelGemini4Helium)
			}
			cancel()
			return "", errors.New("status 503 service unavailable")
		}

		_, err := an.AnalyzeBookshelfDetailed(ctx, imgBytes, "image/jpeg", "", "", ScanModeSingleShelf)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("expected exactly 2 vision calls (fast + escalation), got %d", got)
		}
	})

	t.Run("auth_error_during_escalation_stops_before_layout_fallback", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int64
		an := newAnalyzer()
		an.runVisionFunc = func(_ context.Context, _ string, _ map[string]any, _ []byte, _, _, model string, _ interactions.MediaResolution, _ interactions.ThinkingLevel, _ int) (string, error) {
			n := calls.Add(1)
			if n == 1 {
				if model != config.ModelGemini35FlashLite {
					t.Errorf("call 1 model = %q, want %q", model, config.ModelGemini35FlashLite)
				}
				return `{"items":[]}`, nil
			}
			if model != config.ModelGemini4Helium {
				t.Errorf("call 2 model = %q, want %q", model, config.ModelGemini4Helium)
			}
			return "", errors.New("status 401 api_key_invalid")
		}

		_, err := an.AnalyzeBookshelfDetailed(context.Background(), imgBytes, "image/jpeg", "", "", ScanModeSingleShelf)
		if err == nil || !isNonRetryableVisionAuthErr(err) {
			t.Fatalf("expected non-retryable auth error, got %v", err)
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("expected exactly 2 vision calls (fast + escalation), got %d", got)
		}
	})
}

func TestVisionHardenR59_ConcurrentEscalationCancellationRace(t *testing.T) {
	t.Parallel()

	imgBytes := makeTestJPEGBytesR53(t)
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			var calls atomic.Int64
			an := NewGeminiAnalyzer("dummy-key-r59", "")
			an.runSingleTriageFunc = func(_ context.Context, _ []byte, _, _ string) (*SingleItemTriage, error) {
				return &SingleItemTriage{
					ContainsBookProb: 0.95,
					ShotSubject:      "front_cover",
					TextLegibility:   "clear_large",
				}, nil
			}
			an.runVisionFunc = func(_ context.Context, _ string, _ map[string]any, _ []byte, _, _, _ string, _ interactions.MediaResolution, _ interactions.ThinkingLevel, _ int) (string, error) {
				if calls.Add(1) == 1 {
					return `{"items":[]}`, nil
				}
				if idx%2 == 0 {
					cancel()
					return "", context.Canceled
				}
				return `{"items":[{"box_2d":[0,0,1000,1000],"title":"Escalated Book","item_type":"book","confidence":"high"}]}`, nil
			}

			res, err := an.IdentifySingleItemDetailed(ctx, imgBytes, "image/jpeg", "", "")
			if idx%2 == 0 {
				if !errors.Is(err, context.Canceled) {
					t.Errorf("worker %d: expected context.Canceled, got %v", idx, err)
				}
			} else {
				if err != nil || res == nil || res.Book == nil {
					t.Errorf("worker %d: expected escalated book, got res=%v err=%v", idx, res, err)
				}
			}
		}(i)
	}
	wg.Wait()
}

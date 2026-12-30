package vision

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/genai/interactions/models/apierrors"
)

type syntheticEvalFixture struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Cases       []struct {
		ID                   string         `json:"id"`
		Category             string         `json:"category"`
		RawJSON              string         `json:"raw_json"`
		Expected             []DetectedBook `json:"expected"`
		ExpectedAccepted     int            `json:"expected_accepted"`
		ExpectedNeedsReview  int            `json:"expected_needs_review"`
		ExpectedWarningCodes []string       `json:"expected_warning_codes"`
	} `json:"cases"`
	BatchCase struct {
		ID    string `json:"id"`
		Items []struct {
			ID                string `json:"id"`
			TransientFailures int    `json:"transient_failures"`
			StatusCode        int    `json:"status_code"`
			PermanentError    string `json:"permanent_error"`
			RawJSON           string `json:"raw_json"`
		} `json:"items"`
		ExpectedSucceeded        int `json:"expected_succeeded"`
		ExpectedFailed           int `json:"expected_failed"`
		ExpectedTotalRetries     int `json:"expected_total_retries"`
		ExpectedDedupCount       int `json:"expected_dedup_count"`
		ExpectedAcceptedCount    int `json:"expected_accepted_count"`
		ExpectedNeedsReviewCount int `json:"expected_needs_review_count"`
	} `json:"batch_case"`
}

func assertSchemaCompliance(t *testing.T, label string, items []RoutedDetection) {
	t.Helper()
	for i, rd := range items {
		b := rd.Book
		for j, c := range b.Box2D {
			if c < 0 || c > 1000 {
				t.Errorf("%s[%d]: box_2d[%d]=%d out of [0,1000]", label, i, j, c)
			}
		}
		if b.Box2D[2] <= b.Box2D[0] || b.Box2D[3] <= b.Box2D[1] {
			t.Errorf("%s[%d]: degenerate box_2d=%v", label, i, b.Box2D)
		}
		if b.ISBN != "" && SanitizeISBN(b.ISBN) != b.ISBN {
			t.Errorf("%s[%d]: invalid or unsanitized ISBN %q leaked into validated output", label, i, b.ISBN)
		}
		if math.IsNaN(rd.ConfidenceScore) || math.IsInf(rd.ConfidenceScore, 0) || rd.ConfidenceScore < 0 || rd.ConfidenceScore > 1 {
			t.Errorf("%s[%d]: invalid confidence_score=%v", label, i, rd.ConfidenceScore)
		}
		if rd.ReviewStatus != ReviewStatusAccepted && rd.ReviewStatus != ReviewStatusNeedsReview {
			t.Errorf("%s[%d]: invalid review_status=%q", label, i, rd.ReviewStatus)
		}
		if rd.ConfidenceScore < ConfidenceAcceptThreshold && rd.ReviewStatus != ReviewStatusNeedsReview {
			t.Errorf("%s[%d]: confidence %.4f < %.2f must route to needs_review, got %q",
				label, i, rd.ConfidenceScore, ConfidenceAcceptThreshold, rd.ReviewStatus)
		}
	}
}

func TestSyntheticEvalFixturesAndF1(t *testing.T) {
	path := filepath.Join("testdata", "synthetic_eval_cases.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read synthetic fixture: %v", err)
	}
	var fx syntheticEvalFixture
	if err := json.Unmarshal(raw, &fx); err != nil {
		t.Fatalf("unmarshal synthetic fixture: %v", err)
	}

	var allPredicted []DetectedBook
	var allExpected []DetectedBook

	for _, tc := range fx.Cases {
		t.Run(tc.ID, func(t *testing.T) {
			res, err := ParseVisionResponseStrict(tc.RawJSON)
			if err != nil {
				t.Fatalf("ParseVisionResponseStrict(%s) failed: %v", tc.ID, err)
			}
			assertSchemaCompliance(t, tc.ID, res.Items)

			if len(res.Accepted) != tc.ExpectedAccepted {
				t.Errorf("%s: accepted=%d, want %d", tc.ID, len(res.Accepted), tc.ExpectedAccepted)
			}
			if len(res.NeedsReview) != tc.ExpectedNeedsReview {
				t.Errorf("%s: needs_review=%d, want %d", tc.ID, len(res.NeedsReview), tc.ExpectedNeedsReview)
			}

			warnSet := make(map[string]bool)
			for _, w := range res.Warnings {
				warnSet[w.Code] = true
			}
			for _, wantCode := range tc.ExpectedWarningCodes {
				if !warnSet[wantCode] {
					t.Errorf("%s: expected warning code %q, got warnings=%+v", tc.ID, wantCode, res.Warnings)
				}
			}

			pred := make([]DetectedBook, len(res.Items))
			for i, rd := range res.Items {
				pred[i] = rd.Book
			}
			sc := ScoreDetections(pred, tc.Expected, len(pred), nil)
			t.Log(FormatScorecard(tc.ID, sc))
			if sc.F1 < 0.85 {
				t.Errorf("%s: F1 %.3f < 0.850", tc.ID, sc.F1)
			}
			if sc.InvalidISBNRate != 0 {
				t.Errorf("%s: invalid ISBN rate %.3f != 0", tc.ID, sc.InvalidISBNRate)
			}
			if sc.OverlapDuplicateRate != 0 {
				t.Errorf("%s: overlap duplicate rate %.3f != 0", tc.ID, sc.OverlapDuplicateRate)
			}

			// Verify exact ISBN expectations for each matched item.
			for i, exp := range tc.Expected {
				if i < len(pred) && pred[i].ISBN != exp.ISBN {
					t.Errorf("%s[%d] (%s): isbn=%q, want %q", tc.ID, i, exp.Title, pred[i].ISBN, exp.ISBN)
				}
			}

			allPredicted = append(allPredicted, pred...)
			allExpected = append(allExpected, tc.Expected...)
		})
	}

	t.Run("AggregateGoldenF1", func(t *testing.T) {
		sc := ScoreDetections(allPredicted, allExpected, len(allPredicted), nil)
		t.Log(FormatScorecard("bt6_synthetic_all", sc))
		if sc.F1 < 0.85 {
			t.Fatalf("aggregate F1 %.3f < 0.850", sc.F1)
		}
		if sc.InvalidISBNCount != 0 {
			t.Fatalf("expected 0 invalid ISBNs, got %d", sc.InvalidISBNCount)
		}
	})

	t.Run("PartialFailureBatchFixture", func(t *testing.T) {
		bc := fx.BatchCase
		reqs := make([]BatchItemRequest, len(bc.Items))
		specs := make(map[string]struct {
			transient int
			status    int
			permErr   string
			rawJSON   string
		}, len(bc.Items))
		for i, it := range bc.Items {
			reqs[i] = BatchItemRequest{ID: it.ID}
			specs[it.ID] = struct {
				transient int
				status    int
				permErr   string
				rawJSON   string
			}{
				transient: it.TransientFailures,
				status:    it.StatusCode,
				permErr:   it.PermanentError,
				rawJSON:   it.RawJSON,
			}
		}

		attempts := make(map[string]int)
		var sleepCalls []time.Duration
		summary := RunBatchExtraction(context.Background(), reqs, func(_ context.Context, item BatchItemRequest) (string, error) {
			attempts[item.ID]++
			spec := specs[item.ID]
			if spec.permErr != "" {
				return "", errors.New(spec.permErr)
			}
			if attempts[item.ID] <= spec.transient {
				return "", &apierrors.APIError{StatusCode: spec.status, Message: "transient"}
			}
			return spec.rawJSON, nil
		}, BatchOptions{
			MaxAttempts: 3,
			BaseDelay:   10 * time.Millisecond,
			MaxDelay:    50 * time.Millisecond,
			Sleep: func(_ context.Context, d time.Duration) error {
				sleepCalls = append(sleepCalls, d)
				return nil
			},
		})

		if summary.SucceededItems != bc.ExpectedSucceeded || summary.FailedItems != bc.ExpectedFailed {
			t.Fatalf("unexpected batch counts: succeeded=%d failed=%d", summary.SucceededItems, summary.FailedItems)
		}
		if !summary.PartialFailure {
			t.Fatal("expected PartialFailure=true")
		}
		if summary.TotalRetries != bc.ExpectedTotalRetries {
			t.Fatalf("total retries=%d, want %d", summary.TotalRetries, bc.ExpectedTotalRetries)
		}
		if len(sleepCalls) != bc.ExpectedTotalRetries {
			t.Fatalf("injected sleep calls=%d, want %d", len(sleepCalls), bc.ExpectedTotalRetries)
		}
		if len(summary.Deduplicated) != bc.ExpectedDedupCount {
			t.Fatalf("deduplicated=%d, want %d (%+v)", len(summary.Deduplicated), bc.ExpectedDedupCount, summary.Deduplicated)
		}
		if summary.AcceptedCount != bc.ExpectedAcceptedCount || summary.NeedsReviewCount != bc.ExpectedNeedsReviewCount {
			t.Fatalf("routing counts: accepted=%d needs_review=%d, want %d/%d",
				summary.AcceptedCount, summary.NeedsReviewCount, bc.ExpectedAcceptedCount, bc.ExpectedNeedsReviewCount)
		}
		assertSchemaCompliance(t, "batch_dedup", summary.Deduplicated)
		// Verify complementary field merge across retried overlapping tiles.
		if summary.Deduplicated[0].Book.Publisher != "Penguin Classics" || summary.Deduplicated[0].Book.ISBN != "9780140449136" {
			t.Errorf("expected merged publisher+ISBN on Great Expectations, got %+v", summary.Deduplicated[0].Book)
		}
	})
}

func TestCleanJSONFenceAndStrictSchemaRejections(t *testing.T) {
	fenceCases := []struct {
		name string
		in   string
		want string
	}{
		{"empty", "", ""},
		{"whitespace", "   \n\t  ", ""},
		{"bare_open", "```", ""},
		{"json_tag_only", "```json", ""},
		{"json_upper_tag_only", "```JSON  \r\n", ""},
		{"fenced_object", "```json\n{\"items\":[]}\n```", `{"items":[]}`},
		{"fenced_upper_crlf", "```JSON\r\n{\"items\":[]}\r\n```", `{"items":[]}`},
		{"unclosed_fence", "```json\n{\"items\":[]}", `{"items":[]}`},
		{"inline_json_fence", "```json{\"items\":[]}", `{"items":[]}`},
		{"trailing_garbage_kept", "```json\n{\"items\":[]}\n```\nextra", "{\"items\":[]}\n```\nextra"},
		{"non_json_fence_kept", "```not a valid lang tag!\n{\"items\":[]}\n```", "not a valid lang tag!\n{\"items\":[]}"},
	}
	for _, tc := range fenceCases {
		t.Run("Fence/"+tc.name, func(t *testing.T) {
			if got := cleanJSONFence(tc.in); got != tc.want {
				t.Errorf("cleanJSONFence(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}

	rejectCases := []struct {
		name string
		raw  string
	}{
		{"empty", ""},
		{"unclosed_empty_fence", "```json\n"},
		{"root_array", `[{"title":"Dune","box_2d":[1,2,3,4]}]`},
		{"root_string", `"hello"`},
		{"root_number", `42`},
		{"root_null", `null`},
		{"missing_items_key", `{}`},
		{"items_null", `{"items":null}`},
		{"items_object", `{"items":{}}`},
		{"item_not_object", `{"items":["bad"]}`},
		{"item_bad_field_type", `{"items":[{"box_2d":[10,10,100,50],"title":123}]}`},
		{"trailing_garbage", `{"items":[]} garbage`},
		{"trailing_object", `{"items":[]}{"items":[]}`},
		{"fenced_trailing_garbage", "```json\n{\"items\":[]}\n```\ntrailing"},
		{"malformed_json", `{"items":[{"title":"Unclosed`},
	}
	for _, tc := range rejectCases {
		t.Run("Reject/"+tc.name, func(t *testing.T) {
			if res, err := ParseVisionResponseStrict(tc.raw); err == nil {
				t.Errorf("expected error for %s, got result %+v", tc.name, res)
			}
		})
	}

	t.Run("BadBoxAndInvalidConfidenceWarnings", func(t *testing.T) {
		raw := `{"items":[
			{"box_2d":[10,20,30],"title":"Short Box","confidence":"high"},
			{"box_2d":[50,50,50,100],"title":"Zero Height","confidence":"high"},
			{"box_2d":[10,20,100,80],"title":"Out Of Range Conf","confidence_score":1.5,"confidence":"high"},
			{"box_2d":[10,100,100,160],"title":"Missing Conf","confidence":""}
		]}`
		res, err := ParseVisionResponseStrict(raw)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(res.Items) != 2 || len(res.Accepted) != 0 || len(res.NeedsReview) != 2 {
			t.Fatalf("expected 2 needs_review items, got items=%d accepted=%d review=%d",
				len(res.Items), len(res.Accepted), len(res.NeedsReview))
		}
		codes := make(map[string]int)
		for _, w := range res.Warnings {
			codes[w.Code]++
		}
		if codes["invalid_box_2d"] != 1 || codes["degenerate_box_2d"] != 1 || codes["invalid_confidence"] != 2 {
			t.Fatalf("unexpected warning counts: %+v", codes)
		}
	})
}

func TestConfidenceRoutingBoundaries(t *testing.T) {
	cases := []struct {
		name       string
		score      float64
		wantStatus string
		wantValid  bool
	}{
		{"below_threshold_edge", 0.6999, ReviewStatusNeedsReview, true},
		{"exact_threshold", 0.70, ReviewStatusAccepted, true},
		{"above_threshold_edge", 0.7001, ReviewStatusAccepted, true},
		{"zero", 0.0, ReviewStatusNeedsReview, true},
		{"one", 1.0, ReviewStatusAccepted, true},
		{"negative", -0.1, ReviewStatusNeedsReview, false},
		{"greater_than_one", 1.5, ReviewStatusNeedsReview, false},
		{"nan", math.NaN(), ReviewStatusNeedsReview, false},
		{"pos_inf", math.Inf(1), ReviewStatusNeedsReview, false},
		{"neg_inf", math.Inf(-1), ReviewStatusNeedsReview, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clamped, ok := ClampConfidence(tc.score)
			if ok != tc.wantValid {
				t.Errorf("ClampConfidence(%v) valid=%v, want %v", tc.score, ok, tc.wantValid)
			}
			if math.IsNaN(clamped) || math.IsInf(clamped, 0) || clamped < 0 || clamped > 1 {
				t.Errorf("ClampConfidence(%v) returned out-of-bounds %v", tc.score, clamped)
			}
			if got := RouteByConfidence(tc.score); got != tc.wantStatus {
				t.Errorf("RouteByConfidence(%v) = %q, want %q", tc.score, got, tc.wantStatus)
			}
		})
	}

	labelCases := []struct {
		label      string
		wantScore  float64
		wantValid  bool
		wantStatus string
	}{
		{"high", 0.90, true, ReviewStatusAccepted},
		{"HIGH", 0.90, true, ReviewStatusAccepted},
		{"medium", 0.60, true, ReviewStatusNeedsReview},
		{"low", 0.35, true, ReviewStatusNeedsReview},
		{"0.70", 0.70, true, ReviewStatusAccepted},
		{"0.6999", 0.6999, true, ReviewStatusNeedsReview},
		{"NaN", 0, false, ReviewStatusNeedsReview},
		{"-0.2", 0, false, ReviewStatusNeedsReview},
		{"1.2", 1, false, ReviewStatusNeedsReview},
		{"", 0, false, ReviewStatusNeedsReview},
		{"unknown", 0, false, ReviewStatusNeedsReview},
	}
	for _, tc := range labelCases {
		t.Run("Label/"+tc.label, func(t *testing.T) {
			score, ok, status := RouteConfidenceLevel(tc.label, nil)
			if score != tc.wantScore || ok != tc.wantValid || status != tc.wantStatus {
				t.Errorf("RouteConfidenceLevel(%q) = (%v, %v, %q), want (%v, %v, %q)",
					tc.label, score, ok, status, tc.wantScore, tc.wantValid, tc.wantStatus)
			}
		})
	}
}

func TestDeduplicateAcrossScansPrefersBestAndNFDFolding(t *testing.T) {
	if got := NormalizeText("Aste\u0301rix le Gaulois!"); got != NormalizeText("Astérix le Gaulois") {
		t.Fatalf("NFD and NFC normalization mismatch: %q vs %q", got, NormalizeText("Astérix le Gaulois"))
	}
	if got := NormalizeVolume("HS1"); got != "hs-1" {
		t.Fatalf("NormalizeVolume(HS1) = %q, want hs-1", got)
	}

	in := []DetectedBook{
		{
			Title:      "Le Petit Prince",
			Authors:    "Antoine de Saint-Exupéry",
			Confidence: "low",
		},
		{
			Title:      "Le Petit Prince!",
			Authors:    "Antoine de Saint-Exupery",
			Publisher:  "Gallimard",
			ISBN:       "978-2-203-00101-5",
			Confidence: "high",
		},
		{
			Title:      "Le Petit Prince",
			Authors:    "Antoine de Saint-Exupery",
			ISBN:       "978-2-203-00101-9", // invalid ISBN must be stripped
			Language:   "fr",
			Confidence: "medium",
		},
	}
	out := DeduplicateAcrossScans(in)
	if len(out) != 1 {
		t.Fatalf("expected 1 deduped book, got %d: %+v", len(out), out)
	}
	if out[0].Confidence != "high" || out[0].ISBN != "9782203001015" || out[0].Publisher != "Gallimard" || out[0].Language != "fr" {
		t.Fatalf("expected highest-confidence merged book, got %+v", out[0])
	}
}

func TestBatchExtractionContextCancelAndSleepHook(t *testing.T) {
	// 1. Injected sleep hook used by executeTileWithRetry without real sleeps.
	var delays []time.Duration
	analyzer := NewGeminiAnalyzer("AIzaSyTestKey123456789012345678901234", "")
	analyzer.TileMaxRetries = 2
	analyzer.TileRetryBaseDelay = 25 * time.Millisecond
	analyzer.SleepFunc = func(_ context.Context, d time.Duration) error {
		delays = append(delays, d)
		return nil
	}
	calls := 0
	analyzer.runTileFunc = func(_ context.Context, _ string, _ []byte, _, _ string) (string, error) {
		calls++
		if calls < 3 {
			return "", errors.New("status 503 service unavailable")
		}
		return `{"items":[]}`, nil
	}
	out, retries, err := analyzer.executeTileWithRetry(context.Background(), "p", []byte("x"), "", "", "", nil)
	if err != nil || out != `{"items":[]}` || retries != 2 || len(delays) != 2 {
		t.Fatalf("unexpected retry hook result: out=%q retries=%d delays=%v err=%v", out, retries, delays, err)
	}

	// 2. Context canceled before/during batch sleep stops promptly.
	ctx, cancel := context.WithCancel(context.Background())
	summary := RunBatchExtraction(ctx, []BatchItemRequest{{ID: "a"}, {ID: "b"}}, func(_ context.Context, item BatchItemRequest) (string, error) {
		if item.ID == "a" {
			return "", &apierrors.APIError{StatusCode: 429, Message: "rate limit"}
		}
		return `{"items":[]}`, nil
	}, BatchOptions{
		MaxAttempts: 3,
		BaseDelay:   10 * time.Millisecond,
		Sleep: func(_ context.Context, _ time.Duration) error {
			cancel()
			return ctx.Err()
		},
	})
	if summary.FailedItems != 2 {
		t.Fatalf("expected both items to stop after context cancel, got %+v", summary)
	}

	// 3. Invalid JSON response isolates failure to that item only.
	iso := RunBatchExtraction(context.Background(), []BatchItemRequest{{ID: "bad-json"}, {ID: "ok"}}, func(_ context.Context, item BatchItemRequest) (string, error) {
		if item.ID == "bad-json" {
			return `not json`, nil
		}
		return fmt.Sprintf(`{"items":[{"box_2d":[10,10,200,80],"title":"Candide","authors":"Voltaire","confidence":"high","confidence_score":0.9}]}`), nil
	}, BatchOptions{
		MaxAttempts: 3,
		Sleep: func(_ context.Context, _ time.Duration) error {
			t.Fatal("parse error must not trigger retry sleep")
			return nil
		},
	})
	if iso.FailedItems != 1 || iso.SucceededItems != 1 || !iso.PartialFailure || len(iso.Deduplicated) != 1 {
		t.Fatalf("unexpected isolated parse failure summary: %+v", iso)
	}

	// 4. Nil function fails closed cleanly.
	nilSum := RunBatchExtraction(context.Background(), []BatchItemRequest{{ID: "x"}}, nil, BatchOptions{})
	if nilSum.FailedItems != 1 || nilSum.SucceededItems != 0 {
		t.Fatalf("expected nil fn to fail cleanly, got %+v", nilSum)
	}
}

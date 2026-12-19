package vision

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type evalManifestEntry struct {
	ID   string `json:"id"`
	Path string `json:"path"`
}

type evalPhotoResult struct {
	ID           string         `json:"id"`
	Run          int            `json:"run,omitempty"`
	ImageWidth   int            `json:"image_width,omitempty"`
	ImageHeight  int            `json:"image_height,omitempty"`
	Orientation  string         `json:"orientation,omitempty"`
	DurationSec  float64        `json:"duration_sec"`
	Count        int            `json:"count"`
	InvalidISBNs int            `json:"invalid_isbns"`
	Triage       *ScanTriage    `json:"triage,omitempty"`
	Error        string         `json:"error,omitempty"`
	Items        []DetectedBook `json:"items"`
}

type evalVarianceSummary struct {
	ID              string  `json:"id"`
	Runs            int     `json:"runs"`
	ImageWidth      int     `json:"image_width,omitempty"`
	ImageHeight     int     `json:"image_height,omitempty"`
	Orientation     string  `json:"orientation,omitempty"`
	MinCount        int     `json:"min_count"`
	MaxCount        int     `json:"max_count"`
	CountDelta      int     `json:"count_delta"`
	MeanDurationSec float64 `json:"mean_duration_sec"`
	InvalidISBNs    int     `json:"invalid_isbns"`
	Errors          int     `json:"errors"`
}

func classifyOrientation(w, h int) string {
	if w <= 0 || h <= 0 {
		return ""
	}
	if w > h {
		return "landscape"
	}
	if h > w {
		return "portrait"
	}
	return "square"
}

func countInvalidISBNs(books []DetectedBook) int {
	invalid := 0
	for _, b := range books {
		if strings.TrimSpace(b.ISBN) != "" && SanitizeISBN(b.ISBN) == "" {
			invalid++
		}
	}
	return invalid
}

func summarizeEvalVariance(allRuns []evalPhotoResult) []evalVarianceSummary {
	var order []string
	grouped := make(map[string][]evalPhotoResult)
	for _, r := range allRuns {
		if _, ok := grouped[r.ID]; !ok {
			order = append(order, r.ID)
		}
		grouped[r.ID] = append(grouped[r.ID], r)
	}
	out := make([]evalVarianceSummary, 0, len(order))
	for _, id := range order {
		runs := grouped[id]
		first := runs[0]
		s := evalVarianceSummary{
			ID:          id,
			Runs:        len(runs),
			ImageWidth:  first.ImageWidth,
			ImageHeight: first.ImageHeight,
			Orientation: first.Orientation,
			MinCount:    first.Count,
			MaxCount:    first.Count,
		}
		totalDur := 0.0
		for _, r := range runs {
			if r.Count < s.MinCount {
				s.MinCount = r.Count
			}
			if r.Count > s.MaxCount {
				s.MaxCount = r.Count
			}
			totalDur += r.DurationSec
			s.InvalidISBNs += r.InvalidISBNs
			if r.Error != "" {
				s.Errors++
			}
		}
		s.CountDelta = s.MaxCount - s.MinCount
		s.MeanDurationSec = totalDur / float64(len(runs))
		out = append(out, s)
	}
	return out
}

func TestLiveEval(t *testing.T) {
	manifestPath := os.Getenv("SHELFBOX_EVAL_MANIFEST")
	if manifestPath == "" {
		t.Skip("set SHELFBOX_EVAL_MANIFEST to run live eval")
	}
	apiKey := os.Getenv("GEMINI_API_KEY")
	if apiKey == "" {
		t.Fatal("GEMINI_API_KEY is required when SHELFBOX_EVAL_MANIFEST is set")
	}
	outPath := os.Getenv("SHELFBOX_EVAL_OUT")
	if outPath == "" {
		t.Fatal("SHELFBOX_EVAL_OUT is required when SHELFBOX_EVAL_MANIFEST is set")
	}
	model := os.Getenv("SHELFBOX_EVAL_MODEL")
	mode := os.Getenv("SHELFBOX_EVAL_MODE")
	if mode == "" {
		mode = ScanModeFullShelf
	}
	evalSet := strings.TrimSpace(os.Getenv("SHELFBOX_EVAL_SET"))
	runs := 1
	if rawRuns := strings.TrimSpace(os.Getenv("SHELFBOX_EVAL_RUNS")); rawRuns != "" {
		parsed, err := strconv.Atoi(rawRuns)
		if err != nil {
			t.Fatalf("invalid SHELFBOX_EVAL_RUNS %q: %v", rawRuns, err)
		}
		if parsed < 1 {
			parsed = 1
		}
		if parsed > 10 {
			parsed = 10
		}
		runs = parsed
	}

	rawManifest, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	var entries []evalManifestEntry
	if err := json.Unmarshal(rawManifest, &entries); err != nil {
		t.Fatalf("parse manifest: %v", err)
	}

	analyzer := NewGeminiAnalyzer(apiKey, model)
	var allRuns []evalPhotoResult
	var run1Results []evalPhotoResult

	for runIdx := 1; runIdx <= runs; runIdx++ {
		results := make([]evalPhotoResult, len(entries))
		sem := make(chan struct{}, 5)
		var wg sync.WaitGroup

		for i, entry := range entries {
			wg.Add(1)
			go func(idx int, e evalManifestEntry) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()

				imgBytes, readErr := os.ReadFile(e.Path)
				if readErr != nil {
					results[idx] = evalPhotoResult{ID: e.ID, Run: runIdx, Error: readErr.Error()}
					return
				}
				var imgW, imgH int
				if cfg, _, decErr := image.DecodeConfig(bytes.NewReader(imgBytes)); decErr == nil {
					imgW = cfg.Width
					imgH = cfg.Height
				}
				mime := http.DetectContentType(imgBytes)
				ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
				defer cancel()

				t0 := time.Now()
				scanRes, analyzeErr := analyzer.AnalyzeBookshelfDetailed(ctx, imgBytes, mime, "", model, mode)
				dt := time.Since(t0).Seconds()
				res := evalPhotoResult{
					ID:          e.ID,
					Run:         runIdx,
					ImageWidth:  imgW,
					ImageHeight: imgH,
					Orientation: classifyOrientation(imgW, imgH),
					DurationSec: dt,
				}
				if scanRes != nil {
					res.Count = len(scanRes.Books)
					res.Items = scanRes.Books
					res.InvalidISBNs = countInvalidISBNs(scanRes.Books)
					res.Triage = scanRes.Triage
					if scanRes.Triage != nil {
						t.Logf("run=%d %s (%dx%d %s): pass0=%dms out=%d route=%s skip_pass1=%v reader=%s tiles=%d count=%d invalid_isbns=%d total=%.2fs",
							runIdx, e.ID, imgW, imgH, res.Orientation,
							scanRes.Triage.LatencyMs, scanRes.Triage.OutputTokens,
							scanRes.Triage.Route, scanRes.Triage.SkippedPass1,
							scanRes.Triage.ReaderModel, scanRes.Triage.TileCount,
							len(scanRes.Books), res.InvalidISBNs, dt)
					}
				}
				if analyzeErr != nil {
					res.Error = analyzeErr.Error()
				}
				results[idx] = res
			}(i, entry)
		}
		wg.Wait()
		if runIdx == 1 {
			run1Results = results
		}
		allRuns = append(allRuns, results...)
	}

	payload := map[string]any{
		"model":   analyzer.DefaultModel,
		"mode":    mode,
		"runs":    runs,
		"results": run1Results,
	}
	if evalSet != "" {
		payload["eval_set"] = evalSet
	}
	if runs > 1 {
		summary := summarizeEvalVariance(allRuns)
		payload["all_runs"] = allRuns
		payload["variance_summary"] = summary
		for _, s := range summary {
			t.Logf("variance %s (%dx%d %s): runs=%d min=%d max=%d delta=%d invalid_isbns=%d errors=%d mean=%.2fs",
				s.ID, s.ImageWidth, s.ImageHeight, s.Orientation, s.Runs, s.MinCount, s.MaxCount, s.CountDelta, s.InvalidISBNs, s.Errors, s.MeanDurationSec)
		}
	}
	encoded, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		t.Fatalf("marshal results: %v", err)
	}
	if err := os.WriteFile(outPath, encoded, 0o644); err != nil {
		t.Fatalf("write eval output: %v", err)
	}
	t.Logf("wrote eval results for %d images (%d run(s)) to %s", len(entries), runs, outPath)
}

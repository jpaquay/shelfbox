package vision

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"sync"
	"testing"
	"time"
)

type evalManifestEntry struct {
	ID   string `json:"id"`
	Path string `json:"path"`
}

type evalPhotoResult struct {
	ID          string         `json:"id"`
	DurationSec float64        `json:"duration_sec"`
	Count       int            `json:"count"`
	Triage      *ScanTriage    `json:"triage,omitempty"`
	Error       string         `json:"error,omitempty"`
	Items       []DetectedBook `json:"items"`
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

	rawManifest, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	var entries []evalManifestEntry
	if err := json.Unmarshal(rawManifest, &entries); err != nil {
		t.Fatalf("parse manifest: %v", err)
	}

	analyzer := NewGeminiAnalyzer(apiKey, model)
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
				results[idx] = evalPhotoResult{ID: e.ID, Error: readErr.Error()}
				return
			}
			mime := http.DetectContentType(imgBytes)
			ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
			defer cancel()

			t0 := time.Now()
			scanRes, analyzeErr := analyzer.AnalyzeBookshelfDetailed(ctx, imgBytes, mime, "", model, mode)
			dt := time.Since(t0).Seconds()
			res := evalPhotoResult{
				ID:          e.ID,
				DurationSec: dt,
			}
			if scanRes != nil {
				res.Count = len(scanRes.Books)
				res.Items = scanRes.Books
				res.Triage = scanRes.Triage
				if scanRes.Triage != nil {
					t.Logf("%s: pass0=%dms out=%d route=%s skip_pass1=%v reader=%s tiles=%d count=%d total=%.2fs",
						e.ID, scanRes.Triage.LatencyMs, scanRes.Triage.OutputTokens,
						scanRes.Triage.Route, scanRes.Triage.SkippedPass1,
						scanRes.Triage.ReaderModel, scanRes.Triage.TileCount, len(scanRes.Books), dt)
				}
			}
			if analyzeErr != nil {
				res.Error = analyzeErr.Error()
			}
			results[idx] = res
		}(i, entry)
	}
	wg.Wait()

	payload := map[string]any{
		"model":   analyzer.DefaultModel,
		"mode":    mode,
		"results": results,
	}
	encoded, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		t.Fatalf("marshal results: %v", err)
	}
	if err := os.WriteFile(outPath, encoded, 0o644); err != nil {
		t.Fatalf("write eval output: %v", err)
	}
	t.Logf("wrote eval results for %d images to %s", len(results), outPath)
}

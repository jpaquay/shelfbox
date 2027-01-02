package enrich

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/gif"
	"image/png"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/aiclient"
	"google.golang.org/genai"
	"google.golang.org/genai/interactions/models/interactions"
)

type roundTripFuncR145 func(*http.Request) (*http.Response, error)

func (fn roundTripFuncR145) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

func makePNGR145(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: uint8((x * 7) % 256), G: uint8((y * 11) % 256), B: 180, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func makeCorruptWebPR145() []byte {
	// Matches http.DetectContentType -> "image/webp" (RIFF....WEBP) and >= 60 bytes.
	b := make([]byte, 80)
	copy(b[0:4], "RIFF")
	binary.LittleEndian.PutUint32(b[4:8], uint32(len(b)-8))
	copy(b[8:12], "WEBP")
	copy(b[12:16], "VP8L")
	binary.LittleEndian.PutUint32(b[16:20], 40)
	return b
}

func makeValidGIFR145(t *testing.T, w, h, frames int) []byte {
	t.Helper()
	palette := color.Palette{color.Black, color.White}
	g := &gif.GIF{
		Config: image.Config{ColorModel: palette, Width: w, Height: h},
	}
	var seed uint32 = 0x12345678
	for i := 0; i < frames; i++ {
		img := image.NewPaletted(image.Rect(0, 0, w, h), palette)
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				seed = seed*1664525 + 1013904223
				img.SetColorIndex(x, y, uint8((seed>>31)&1))
			}
		}
		g.Image = append(g.Image, img)
		g.Delay = append(g.Delay, 5)
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, g); err != nil {
		t.Fatalf("gif.EncodeAll: %v", err)
	}
	return buf.Bytes()
}

func TestEnrichCoverWebPNilClientAndCleanupR145(t *testing.T) {
	coversDir := t.TempDir()
	pngBytes := makePNGR145(t, 40, 60)
	corruptWebP := makeCorruptWebPR145()

	// WebP detection hits compressAndSanitizeCover and fails cleanly on invalid payload.
	svcWebP := &Service{
		CoversDir: coversDir,
		CoverClient: &http.Client{
			Transport: roundTripFuncR145(func(_ *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(bytes.NewReader(corruptWebP)),
				}, nil
			}),
		},
	}
	if _, err := svcWebP.DownloadAndCacheCover(context.Background(), "item-webp-r145", "https://example.invalid/cover.webp"); err == nil {
		t.Fatalf("expected error for corrupt webp cover payload")
	}

	// Default nil CoverClient uses newSSRFSafeClient and rejects RFC 5737 TEST-NET-1 non-public IP without network egress.
	svcDefault := &Service{CoversDir: coversDir}
	if _, err := svcDefault.DownloadAndCacheCover(context.Background(), "item-ssrf-r145", "http://192.0.2.1/cover.jpg"); err == nil {
		t.Fatalf("expected SSRF client to block non-public IP")
	}

	// Malformed URL rejected cleanly by NewRequestWithContext / url.Parse.
	if _, err := svcDefault.DownloadAndCacheCover(context.Background(), "item-badurl-r145", "https://example.invalid/%zz"); err == nil {
		t.Fatalf("expected error for malformed cover URL")
	}

	// Valid GIF >= 2048 bytes passes sanitize and saves atomically.
	bigGIF := makeValidGIFR145(t, 128, 128, 2)
	if len(bigGIF) < 2048 {
		t.Fatalf("expected test GIF >= 2048 bytes, got %d", len(bigGIF))
	}
	svcGIF := &Service{
		CoversDir: coversDir,
		CoverClient: &http.Client{
			Transport: roundTripFuncR145(func(_ *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(bytes.NewReader(bigGIF)),
				}, nil
			}),
		},
	}
	saved, err := svcGIF.DownloadAndCacheCover(context.Background(), "item-gif-r145", "https://example.invalid/cover.gif")
	if err != nil {
		t.Fatalf("DownloadAndCacheCover valid GIF failed: %v", err)
	}
	if !strings.HasSuffix(saved, ".gif") {
		t.Fatalf("expected .gif filename, got %q", saved)
	}

	// Concurrent PNG cover writes to distinct IDs remain race-free with no leftover temp files.
	svcPNG := &Service{
		CoversDir: coversDir,
		CoverClient: &http.Client{
			Transport: roundTripFuncR145(func(_ *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(bytes.NewReader(pngBytes)),
				}, nil
			}),
		},
	}
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			id := "item-r145-" + string(rune('a'+idx))
			if _, err := svcPNG.DownloadAndCacheCover(context.Background(), id, "https://example.invalid/c.png"); err != nil {
				t.Errorf("concurrent cover %s failed: %v", id, err)
			}
		}(i)
	}
	wg.Wait()
	entries, err := os.ReadDir(coversDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("unexpected leftover temp file: %s", e.Name())
		}
	}

	// CoversDir pointing at a regular file triggers error cleanly without panic.
	blockingFile := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blockingFile, []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	svcBadDir := &Service{CoversDir: blockingFile, CoverClient: svcPNG.CoverClient}
	if _, err := svcBadDir.DownloadAndCacheCover(context.Background(), "item-baddir-r145", "https://example.invalid/c.png"); err == nil {
		t.Fatalf("expected error when CoversDir is a regular file")
	}

	// tokenOverlapScore edge cases.
	if got := tokenOverlapScore("", "alpha"); got != 0 {
		t.Fatalf("expected 0 for empty a, got %d", got)
	}
	if got := tokenOverlapScore("   ", "alpha"); got != 0 {
		t.Fatalf("expected 0 for whitespace a, got %d", got)
	}
	if got := tokenOverlapScore("ab ab", "ab cd"); got != 0 {
		t.Fatalf("expected 0 for short-only duplicate tokens, got %d", got)
	}
	if got := tokenOverlapScore("alpha beta alpha", "alpha gamma"); got != 10 {
		t.Fatalf("expected 10 for 1/2 unique token hit, got %d", got)
	}
}

func TestEnrichOpenLibrarySeriesTomeAndWhitespaceR145(t *testing.T) {
	var seenQueries []string
	var mu sync.Mutex

	client := &OpenLibraryClient{
		BaseURL:      "https://ol.example.invalid",
		CoverBaseURL: "https://covers.example.invalid",
		HTTPClient: &http.Client{
			Transport: roundTripFuncR145(func(r *http.Request) (*http.Response, error) {
				if strings.HasPrefix(r.URL.Path, "/search.json") {
					term := r.URL.Query().Get("q")
					mu.Lock()
					seenQueries = append(seenQueries, term)
					mu.Unlock()
					if strings.Contains(term, "tome 7") {
						payload := map[string]any{
							"docs": []map[string]any{
								{
									"title":              "Horizon Seven",
									"author_name":        []string{"Author One"},
									"first_publish_year": 2024,
									"key":                "/works/OL999W",
								},
							},
						}
						raw, _ := json.Marshal(payload)
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": {"application/json"}},
							Body:       io.NopCloser(bytes.NewReader(raw)),
						}, nil
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"docs":[]}`)),
					}, nil
				}
				if strings.HasPrefix(r.URL.Path, "/works/") {
					return nil, errors.New("simulated work transport failure")
				}
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader("{}")),
				}, nil
			}),
		},
	}

	cands, err := client.Search(context.Background(), SearchQuery{
		Title:        "Horizon",
		Author:       "Author One",
		SeriesName:   "Star Atlas",
		VolumeNumber: "7",
	})
	if err != nil {
		t.Fatalf("Search failed: %v", err)
	}
	if len(cands) != 1 || cands[0].Title != "Horizon Seven" {
		t.Fatalf("unexpected candidates: %+v", cands)
	}
	if cands[0].Summary != "" {
		t.Fatalf("expected empty summary when work fetch fails, got %q", cands[0].Summary)
	}

	mu.Lock()
	foundTome := false
	for _, q := range seenQueries {
		if q == "Star Atlas tome 7" {
			foundTome = true
		}
	}
	mu.Unlock()
	if !foundTome {
		t.Fatalf("expected series tome fallback query, saw %v", seenQueries)
	}

	// Whitespace-only SeriesName must not emit a stray "tome <vol>" query.
	mu.Lock()
	seenQueries = nil
	mu.Unlock()
	if _, err := client.Search(context.Background(), SearchQuery{
		Title:        "Plain Title",
		SeriesName:   "   ",
		VolumeNumber: "3",
	}); err != nil {
		t.Fatalf("Search with whitespace SeriesName failed: %v", err)
	}
	mu.Lock()
	for _, q := range seenQueries {
		if strings.HasPrefix(q, "tome ") {
			t.Fatalf("unexpected bogus tome query for whitespace SeriesName: %q", q)
		}
	}
	mu.Unlock()
}

func TestEnrichWikipediaPostCandidateCancelAndErrorsR145(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var summaryCalls atomic.Int32
	client := &WikipediaClient{
		BaseURLTemplate: "https://%s.wiki.example.invalid",
		HTTPClient: &http.Client{
			Transport: roundTripFuncR145(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/w/api.php" {
					raw := []byte(`["q",["Book Alpha","Book Beta"],["",""],["",""]]`)
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(bytes.NewReader(raw)),
					}, nil
				}
				if strings.HasPrefix(r.URL.Path, "/api/rest_v1/page/summary/") {
					if summaryCalls.Add(1) == 1 {
						// Cancel after first summary succeeds so the inner loop breaks with partial results.
						cancel()
						raw, _ := json.Marshal(map[string]any{
							"title":       "Book Alpha",
							"description": "novel by example author",
							"extract":     "A valid book summary returned before cancel.",
						})
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": {"application/json"}},
							Body:       io.NopCloser(bytes.NewReader(raw)),
						}, nil
					}
					return nil, errors.New("should not fetch second summary after cancel")
				}
				return nil, errors.New("unexpected path")
			}),
		},
	}

	cands, err := client.Search(ctx, SearchQuery{Title: "Book Alpha", Language: "en"})
	if err != nil {
		t.Fatalf("expected partial results with nil error, got %v", err)
	}
	if len(cands) != 1 || cands[0].Title != "Book Alpha" {
		t.Fatalf("unexpected candidates: %+v", cands)
	}

	// Transport error in fetchSummary propagates when no candidates succeed.
	errTransport := errors.New("summary transport down")
	clientErr := &WikipediaClient{
		BaseURLTemplate: "https://%s.wiki.example.invalid",
		HTTPClient: &http.Client{
			Transport: roundTripFuncR145(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/w/api.php" {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`["q",["Only Title"],[""],[""]]`)),
					}, nil
				}
				return nil, errTransport
			}),
		},
	}
	if _, err := clientErr.Search(context.Background(), SearchQuery{Title: "Only Title", Language: "en"}); err == nil {
		t.Fatalf("expected transport error when fetchSummary fails")
	}

	// Context canceled right as openSearch finishes with 0 results returns ctx.Err().
	ctx2, cancel2 := context.WithCancel(context.Background())
	clientCancelEmpty := &WikipediaClient{
		BaseURLTemplate: "https://%s.wiki.example.invalid",
		HTTPClient: &http.Client{
			Transport: roundTripFuncR145(func(_ *http.Request) (*http.Response, error) {
				cancel2()
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`["q",[],[],[]]`)),
				}, nil
			}),
		},
	}
	if _, err := clientCancelEmpty.Search(ctx2, SearchQuery{Title: "Missing", SeriesName: "   ", Language: "en"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestEnrichGeminiSummaryNilInteractionOverflowAndWorkerRaceR145(t *testing.T) {
	// Verify FetchSummaryForTarget respects pre-canceled context without calling clientFactory.
	canceledCtx, cancelFn := context.WithCancel(context.Background())
	cancelFn()
	var factoryCalled atomic.Bool
	fb := &GeminiSummaryFallback{
		clientFactory: func(_ context.Context, _ aiclient.Target) (*genai.Client, error) {
			factoryCalled.Store(true)
			return nil, errors.New("should not be called")
		},
	}
	if _, err := fb.FetchSummaryForTarget(canceledCtx, SearchQuery{Title: "Sample Book"}, aiclient.ForAPIKey("dummy-summary-key-r145"), ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if factoryCalled.Load() {
		t.Fatalf("expected clientFactory not to run on pre-canceled context")
	}

	// CountSearchQueries handles nil interaction, empty query list fallback (counts 1), and max usage clamp.
	if got := CountSearchQueries(nil); got != 0 {
		t.Fatalf("expected 0 for nil interaction, got %d", got)
	}
	maxCount := math.MaxInt
	gtType := interactions.GroundingToolCountTypeGoogleSearch
	inter := &interactions.Interaction{
		Usage: &interactions.Usage{
			GroundingToolCount: []interactions.GroundingToolCount{
				{Type: &gtType, Count: &maxCount},
				{Type: &gtType, Count: &maxCount},
			},
		},
		Steps: []interactions.Step{
			{Type: interactions.StepTypeGoogleSearchCall, GoogleSearchCallStep: &interactions.GoogleSearchCallStep{}},
			{Type: interactions.StepTypeGoogleSearchCall, GoogleSearchCallStep: &interactions.GoogleSearchCallStep{}},
		},
	}
	if got := CountSearchQueries(inter); got != math.MaxInt {
		t.Fatalf("expected clamped math.MaxInt, got %d", got)
	}
	// Step-only count with empty Queries counts 1 per call step.
	interStepsOnly := &interactions.Interaction{
		Steps: []interactions.Step{
			{Type: interactions.StepTypeGoogleSearchCall, GoogleSearchCallStep: &interactions.GoogleSearchCallStep{}},
			{Type: interactions.StepTypeGoogleSearchCall, GoogleSearchCallStep: &interactions.GoogleSearchCallStep{}},
		},
	}
	if got := CountSearchQueries(interStepsOnly); got != 2 {
		t.Fatalf("expected 2 for two empty google_search_call steps, got %d", got)
	}

	// Rapid concurrent Start / Enqueue / Stop churn stays race-free and exits promptly.
	for round := 0; round < 20; round++ {
		svc := NewService(nil, t.TempDir(), "", "")
		svc.Start(context.Background())
		for i := 0; i < 12; i++ {
			svc.Enqueue(context.Background(), "missing-item-r145-"+string(rune('a'+(i%6))))
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			svc.Stop()
		}()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatalf("Service.Stop hung on round %d", round)
		}
	}
}

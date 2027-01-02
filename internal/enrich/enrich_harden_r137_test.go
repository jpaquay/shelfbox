package enrich

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/png"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jpaquay/shelfbox/internal/aiclient"
	"github.com/jpaquay/shelfbox/internal/blob"
	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/db"
	"google.golang.org/genai"
	"google.golang.org/genai/interactions/models/interactions"
)

type roundTripFuncR137 func(*http.Request) (*http.Response, error)

func (fn roundTripFuncR137) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

type failingReaderR137 struct{}

func (failingReaderR137) Read([]byte) (int, error) {
	return 0, errors.New("simulated read error")
}

func makePNGR137(t *testing.T, w, h int) []byte {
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

func makeGIFR137(t *testing.T, w, h, frames int) []byte {
	t.Helper()
	pal := color.Palette{
		color.RGBA{255, 255, 255, 255},
		color.RGBA{30, 90, 200, 255},
		color.RGBA{200, 50, 40, 255},
	}
	g := &gif.GIF{
		Config: image.Config{ColorModel: pal, Width: w, Height: h},
	}
	for i := 0; i < frames; i++ {
		fr := image.NewPaletted(image.Rect(0, 0, w, h), pal)
		fr.SetColorIndex(i%w, i%h, uint8((i%2)+1))
		g.Image = append(g.Image, fr)
		g.Delay = append(g.Delay, 5)
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, g); err != nil {
		t.Fatalf("gif.EncodeAll: %v", err)
	}
	return buf.Bytes()
}

func TestEnrichDecodeBoundedAndTokenOverlapEdgesR137(t *testing.T) {
	var out map[string]any
	if err := decodeBoundedJSON(nil, 128, &out); err == nil {
		t.Fatalf("expected error on nil reader")
	}
	if err := decodeBoundedJSON(failingReaderR137{}, 0, &out); err == nil || !strings.Contains(err.Error(), "simulated read error") {
		t.Fatalf("expected read error propagation with default limit, got %v", err)
	}
	if err := decodeBoundedJSON(strings.NewReader(`{"ok":true}`), 5, &out); err == nil {
		t.Fatalf("expected error on oversized body")
	}
	if err := decodeBoundedJSON(strings.NewReader("  \n\t "), 128, &out); err == nil {
		t.Fatalf("expected error on whitespace-only body")
	}
	if err := decodeBoundedJSON(strings.NewReader(`{"ok":true} {"extra":1}`), 128, &out); err == nil {
		t.Fatalf("expected error on trailing json object")
	}
	if err := decodeBoundedJSON(strings.NewReader(`{"ok":true} !!!`), 128, &out); err == nil {
		t.Fatalf("expected error on trailing garbage")
	}
	if err := decodeBoundedJSON(strings.NewReader(`{"ok":true}`), 0, &out); err != nil {
		t.Fatalf("unexpected error on valid json: %v", err)
	}

	if got := tokenOverlapScore("", "alpha beta"); got != 0 {
		t.Fatalf("expected 0 for empty a, got %d", got)
	}
	if got := tokenOverlapScore("alpha beta", ""); got != 0 {
		t.Fatalf("expected 0 for empty b, got %d", got)
	}
	if got := tokenOverlapScore("   \t\n  ", "alpha beta"); got != 0 {
		t.Fatalf("expected 0 for whitespace-only a, got %d", got)
	}
	// Duplicate token counted once; short token (<3 chars) counted in denominator but not matched.
	if got := tokenOverlapScore("al alpha alpha", "alpha gamma"); got != 10 {
		t.Fatalf("expected score 10 (1/2 * 20), got %d", got)
	}
}

func TestEnrichDownloadAndSanitizeCoverEdgesR137(t *testing.T) {
	dir := t.TempDir()
	pngBytes := makePNGR137(t, 64, 96)
	tinyGIF := makeGIFR137(t, 10, 10, 1)
	if len(tinyGIF) >= 2048 {
		t.Fatalf("expected tiny gif < 2048 bytes, got %d", len(tinyGIF))
	}

	svc := &Service{
		CoversDir: filepath.Join(dir, "covers"),
		CoverClient: &http.Client{
			Transport: roundTripFuncR137(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/tiny.gif":
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(bytes.NewReader(tinyGIF)),
						Header:     make(http.Header),
					}, nil
				case "/bad-status":
					return &http.Response{
						StatusCode: http.StatusNotFound,
						Body:       io.NopCloser(strings.NewReader("missing")),
						Header:     make(http.Header),
					}, nil
				default:
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(bytes.NewReader(pngBytes)),
						Header:     make(http.Header),
					}, nil
				}
			}),
		},
	}

	ctx := context.Background()
	if _, err := svc.DownloadAndCacheCover(ctx, "item-1", "https://example.test/tiny.gif"); err == nil {
		t.Fatalf("expected tiny placeholder gif rejection")
	}
	if _, err := svc.DownloadAndCacheCover(ctx, "item-1", "https://example.test/bad-status"); err == nil {
		t.Fatalf("expected non-200 cover fetch error")
	}

	// Reject invalid item IDs and covers dir variations.
	badIDs := []string{
		"",
		"   ",
		"bad\x01id",
		"trail/",
		`trail\`,
		".",
		"..",
		strings.Repeat("a", 201),
	}
	for _, id := range badIDs {
		if _, err := svc.DownloadAndCacheCover(ctx, id, "https://example.test/ok.png"); err == nil {
			t.Fatalf("expected error for invalid itemID %q", id)
		}
	}

	svcBadDir := &Service{CoversDir: "", CoverClient: svc.CoverClient}
	if _, err := svcBadDir.DownloadAndCacheCover(ctx, "item-1", "https://example.test/ok.png"); err == nil {
		t.Fatalf("expected error for empty CoversDir")
	}
	svcBadDir.CoversDir = filepath.Join(dir, "bad\x00dir")
	if _, err := svcBadDir.DownloadAndCacheCover(ctx, "item-1", "https://example.test/ok.png"); err == nil {
		t.Fatalf("expected error for NUL byte in CoversDir")
	}
	fileAsDir := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(fileAsDir, []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	svcBadDir.CoversDir = fileAsDir
	if _, err := svcBadDir.DownloadAndCacheCover(ctx, "item-1", "https://example.test/ok.png"); err == nil {
		t.Fatalf("expected error when CoversDir is a regular file")
	}

	// Reject symlink and directory at destination path.
	if err := os.MkdirAll(svc.CoversDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	targetFile := filepath.Join(dir, "target.png")
	if err := os.WriteFile(targetFile, []byte("target"), 0o600); err != nil {
		t.Fatalf("WriteFile target: %v", err)
	}
	symDest := filepath.Join(svc.CoversDir, "sym-item.png")
	if err := os.Symlink(targetFile, symDest); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	if _, err := svc.DownloadAndCacheCover(ctx, "sym-item", "https://example.test/ok.png"); err == nil {
		t.Fatalf("expected error when destination is symlink")
	}
	dirDest := filepath.Join(svc.CoversDir, "dir-item.png")
	if err := os.Mkdir(dirDest, 0o755); err != nil {
		t.Fatalf("Mkdir dirDest: %v", err)
	}
	if _, err := svc.DownloadAndCacheCover(ctx, "dir-item", "https://example.test/ok.png"); err == nil {
		t.Fatalf("expected error when destination is directory")
	}

	// Context canceled while waiting on full coverDecodeSem.
	fullSem := make(chan struct{}, 1)
	fullSem <- struct{}{}
	svcSem := &Service{CoversDir: svc.CoversDir, CoverClient: svc.CoverClient, coverDecodeSem: fullSem}
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := svcSem.DownloadAndCacheCover(cancelCtx, "sem-item", "https://example.test/ok.png"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled waiting on coverDecodeSem, got %v", err)
	}

	// Concurrent downloads into CoversDir under -race.
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			name, err := svc.DownloadAndCacheCover(ctx, fmt.Sprintf("race-item-%d", idx), "https://example.test/ok.png")
			if err != nil {
				errs <- err
				return
			}
			if !strings.HasSuffix(name, ".png") {
				errs <- fmt.Errorf("unexpected filename %q", name)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent DownloadAndCacheCover failed: %v", err)
	}

	// Concurrent downloads into shared blob store under -race.
	svcBlob := &Service{
		CoversDir:   svc.CoversDir,
		CoverClient: svc.CoverClient,
		Blobs:       blob.NewLocalStore(filepath.Join(dir, "blobs")),
	}
	blobErrs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ref, err := svcBlob.DownloadAndCacheCover(ctx, fmt.Sprintf("blob-item-%d", idx), "https://example.test/ok.png")
			if err != nil {
				blobErrs <- err
				return
			}
			if !strings.HasPrefix(ref, "shared:") {
				blobErrs <- fmt.Errorf("expected shared: ref, got %q", ref)
			}
		}(i)
	}
	wg.Wait()
	close(blobErrs)
	for err := range blobErrs {
		t.Fatalf("concurrent blob DownloadAndCacheCover failed: %v", err)
	}

	// compressAndSanitizeCover edge cases: oversized GIF frame count, corrupt PNG, resize PNG -> JPEG, keep small PNG.
	tooManyFramesGIF := makeGIFR137(t, 4, 4, maxCoverGIFFrames+1)
	if _, _, _, err := compressAndSanitizeCover(tooManyFramesGIF, ".gif", "image/gif"); err == nil {
		t.Fatalf("expected error for gif exceeding maxCoverGIFFrames")
	}
	if _, _, _, err := compressAndSanitizeCover([]byte("GIF89a\x01\x00\x01\x00corrupt"), ".gif", "image/gif"); err == nil {
		t.Fatalf("expected error for corrupt gif")
	}
	largePNG := makePNGR137(t, 600, 900)
	reBytes, reExt, reMime, err := compressAndSanitizeCover(largePNG, ".png", "image/png")
	if err != nil {
		t.Fatalf("compressAndSanitizeCover large PNG: %v", err)
	}
	if reExt != ".jpg" || reMime != "image/jpeg" || len(reBytes) == 0 {
		t.Fatalf("expected resized PNG re-encoded as JPEG, got ext=%s mime=%s len=%d", reExt, reMime, len(reBytes))
	}
	keptBytes, keptExt, keptMime, err := compressAndSanitizeCover(pngBytes, ".png", "image/png")
	if err != nil {
		t.Fatalf("compressAndSanitizeCover small PNG: %v", err)
	}
	if keptExt != ".png" || keptMime != "image/png" || len(keptBytes) == 0 {
		t.Fatalf("expected small PNG preserved as PNG, got ext=%s mime=%s len=%d", keptExt, keptMime, len(keptBytes))
	}
}

func TestEnrichOpenLibraryWikipediaAndGeminiSummaryEdgesR137(t *testing.T) {
	// OpenLibrary: ISBN hit without cover falls through to searchDocs; searchDocs caps candidates,
	// skips empty titles, handles out-of-range year and valid/overflow page counts.
	var olCalls atomic.Int32
	olSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		olCalls.Add(1)
		switch {
		case strings.HasPrefix(r.URL.Path, "/isbn/"):
			_, _ = w.Write([]byte(`{"title":"Sample Volume","authors":[{"key":"/authors/OL1A"}],"publish_date":"2020","isbn_13":["9780000000001"]}`))
		case r.URL.Path == "/search.json":
			type doc struct {
				Title            string   `json:"title"`
				FirstPublishYear int      `json:"first_publish_year"`
				NumberOfPages    int      `json:"number_of_pages_median"`
				CoverI           int      `json:"cover_i"`
				Key              string   `json:"key"`
				ISBN             []string `json:"isbn"`
			}
			docs := make([]doc, 0, maxEnrichCandidatesPerSource+3)
			docs = append(docs, doc{Title: "   ", FirstPublishYear: 2020}) // skipped
			docs = append(docs, doc{
				Title:            "Sample Volume",
				FirstPublishYear: 999, // out of range
				NumberOfPages:    120,
				CoverI:           12345,
				Key:              "/works/OL1W",
				ISBN:             []string{"9780000000001", "0000000001"},
			})
			for i := 0; i < maxEnrichCandidatesPerSource+1; i++ {
				docs = append(docs, doc{
					Title:            fmt.Sprintf("Extra Book %d", i),
					FirstPublishYear: 2021,
					NumberOfPages:    maxEnrichPageCount + 10, // ignored
					ISBN:             []string{"9780000000002"},
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"docs": docs})
		case r.URL.Path == "/works/OL1W.json":
			_, _ = w.Write([]byte(`{"description":{"value":"A concise synthetic description."}}`))
		case r.URL.Path == "/works/bad.json":
			w.WriteHeader(http.StatusInternalServerError)
		case r.URL.Path == "/works/malformed.json":
			_, _ = w.Write([]byte(`{not-json`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer olSrv.Close()

	ol := &OpenLibraryClient{
		BaseURL:      olSrv.URL,
		CoverBaseURL: olSrv.URL,
		HTTPClient:   olSrv.Client(),
	}
	cands, err := ol.Search(context.Background(), SearchQuery{
		Title: "Sample Volume",
		ISBN:  "9780000000001",
	})
	if err != nil {
		t.Fatalf("OpenLibrary Search: %v", err)
	}
	if len(cands) < 2 {
		t.Fatalf("expected ISBN hit + searchDocs hits, got %d", len(cands))
	}
	if emptyCands, err := ol.searchDocs(context.Background(), olSrv.URL, olSrv.URL, SearchQuery{}); err != nil || len(emptyCands) != 0 {
		t.Fatalf("expected empty nil result on empty queryTitle, got %d err=%v", len(emptyCands), err)
	}
	if got := ol.fetchWorkDescription(context.Background(), olSrv.URL, "/works/../secret"); got != "" {
		t.Fatalf("expected empty desc for traversal work key, got %q", got)
	}
	if got := ol.fetchWorkDescription(context.Background(), olSrv.URL, "/works/bad"); got != "" {
		t.Fatalf("expected empty desc for HTTP 500 work fetch, got %q", got)
	}
	if got := ol.fetchWorkDescription(context.Background(), olSrv.URL, "/works/malformed"); got != "" {
		t.Fatalf("expected empty desc for malformed work JSON, got %q", got)
	}

	// OpenLibrary canceled ctx after fetchByISBN failure.
	olCancelCtx, cancelOL := context.WithCancel(context.Background())
	olCancelClient := &OpenLibraryClient{
		BaseURL:      olSrv.URL,
		CoverBaseURL: olSrv.URL,
		HTTPClient: &http.Client{
			Transport: roundTripFuncR137(func(r *http.Request) (*http.Response, error) {
				cancelOL()
				return nil, errors.New("isbn fetch boom")
			}),
		},
	}
	if _, err := olCancelClient.Search(olCancelCtx, SearchQuery{Title: "Sample", ISBN: "9780000000001"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled after failed ISBN fetch, got %v", err)
	}

	// Wikipedia: OriginalImage SVG falls back to Thumbnail; fetchSummary invalid/500/malformed.
	wikiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		for _, lang := range []string{"/en/", "/fr/", "/nl/"} {
			if strings.HasPrefix(path, lang) {
				path = "/" + strings.TrimPrefix(path, lang)
				break
			}
		}
		switch {
		case path == "/w/api.php":
			_ = json.NewEncoder(w).Encode([]any{"query", []string{"Sample Book"}})
		case path == "/api/rest_v1/page/summary/Sample_Book":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"title":         "Sample Book",
				"description":   "novel by test author",
				"extract":       "A synthetic book synopsis for offline testing.",
				"originalimage": map[string]any{"source": "https://upload.wikimedia.org/sample.svg"},
				"thumbnail":     map[string]any{"source": "https://upload.wikimedia.org/sample.jpg"},
			})
		case path == "/api/rest_v1/page/summary/Err_Page":
			w.WriteHeader(http.StatusInternalServerError)
		case path == "/api/rest_v1/page/summary/Bad_JSON":
			_, _ = w.Write([]byte(`{invalid`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer wikiSrv.Close()

	wiki := &WikipediaClient{
		BaseURLTemplate: wikiSrv.URL + "/%s",
		HTTPClient:      wikiSrv.Client(),
	}
	wikiCands, err := wiki.Search(context.Background(), SearchQuery{Title: "Sample Book", Language: "en"})
	if err != nil || len(wikiCands) != 1 {
		t.Fatalf("Wikipedia Search failed: len=%d err=%v", len(wikiCands), err)
	}
	if !strings.HasSuffix(wikiCands[0].CoverURL, ".jpg") {
		t.Fatalf("expected SVG originalimage to fall back to jpg thumbnail, got %q", wikiCands[0].CoverURL)
	}
	for _, badTitle := range []string{"", " ", ".", ".."} {
		if _, err := wiki.fetchSummary(context.Background(), wikiSrv.URL, badTitle); err == nil {
			t.Fatalf("expected fetchSummary error for %q", badTitle)
		}
	}
	if _, err := wiki.fetchSummary(context.Background(), wikiSrv.URL, "Err Page"); err == nil {
		t.Fatalf("expected fetchSummary error for HTTP 500")
	}
	if _, err := wiki.fetchSummary(context.Background(), wikiSrv.URL, "Bad JSON"); err == nil {
		t.Fatalf("expected fetchSummary error for malformed JSON")
	}

	// CountSearchQueries overflow clamping at math.MaxInt.
	gsType := interactions.GroundingToolCountTypeGoogleSearch
	maxVal := math.MaxInt - 2
	five := 5
	inter := &interactions.Interaction{
		Usage: &interactions.Usage{
			GroundingToolCount: []interactions.GroundingToolCount{
				{Type: &gsType, Count: &maxVal},
				{Type: &gsType, Count: &five},
			},
		},
	}
	if got := CountSearchQueries(inter); got != math.MaxInt {
		t.Fatalf("expected clamped math.MaxInt from CountSearchQueries, got %d", got)
	}

	// GeminiSummaryFallback: nil client/Interactions, Vertex model fallback, and cache eviction under -race.
	var searchCallbackCount atomic.Int64
	g := &GeminiSummaryFallback{
		DefaultModel: config.ModelGemini4Helium,
		OnSearchQueries: func(_ context.Context, n int) {
			searchCallbackCount.Add(int64(n))
		},
		clientFactory: func(_ context.Context, _ aiclient.Target) (*genai.Client, error) {
			return &genai.Client{}, nil // nil Interactions
		},
	}
	if _, err := g.FetchSummaryForTarget(context.Background(), SearchQuery{Title: "Test"}, aiclient.ForVertex("proj-test", "us-central1"), ""); err == nil {
		t.Fatalf("expected error when genai client Interactions is nil")
	}

	// Concurrent client cache lookup & eviction under -race.
	gCache := &GeminiSummaryFallback{
		clientFactory: func(_ context.Context, _ aiclient.Target) (*genai.Client, error) {
			return &genai.Client{}, nil
		},
	}
	var wg sync.WaitGroup
	for i := 0; i < maxCachedSummaryClients+16; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			tgt := aiclient.ForAPIKey(fmt.Sprintf("dummy-test-key-%03d", idx))
			_, _ = gCache.getClientWithContext(context.Background(), tgt)
		}(i)
	}
	wg.Wait()
	if searchCallbackCount.Load() != 0 {
		t.Fatalf("expected 0 search callback count, got %d", searchCallbackCount.Load())
	}
}

func TestEnrichWorkerStartCancelAndEnrichItemMergeR137(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(dir, "shelfbox.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	// Create an item missing summary/publisher/year/pageCount/ISBN.
	item, err := store.CreateItem(ctx, db.ItemInput{
		Title:   "Atlas of Echoes",
		Authors: "Test Author",
	})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}

	// Provider returns two candidates: first lacks summary/ISBN/pageCount, second supplies them.
	olSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search.json":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"docs": []map[string]any{
					{
						"title":       "Atlas of Echoes",
						"author_name": []string{"Test Author"},
					},
					{
						"title":                  "Atlas of Echoes",
						"author_name":            []string{"Test Author"},
						"publisher":              []string{"Sample Press"},
						"first_publish_year":     2022,
						"number_of_pages_median": 240,
						"isbn":                   []string{"0123456789", "9780123456789"},
						"key":                    "/works/OL99W",
					},
				},
			})
		case "/works/OL99W.json":
			_, _ = w.Write([]byte(`{"description":"Merged synopsis from second candidate."}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer olSrv.Close()

	svc := NewService(store, filepath.Join(dir, "covers"), "", "")
	svc.GoogleBooks = nil
	svc.AppleBooks = nil
	svc.Wikipedia = nil
	svc.GeminiSummary = nil
	svc.OpenLibrary = &OpenLibraryClient{
		BaseURL:      olSrv.URL,
		CoverBaseURL: olSrv.URL,
		HTTPClient:   olSrv.Client(),
	}

	if err := svc.EnrichItem(ctx, item.ID); err != nil {
		t.Fatalf("EnrichItem: %v", err)
	}
	updated, err := store.GetItem(ctx, item.ID)
	if err != nil {
		t.Fatalf("GetItem: %v", err)
	}
	if updated.ISBN10 == "" && updated.ISBN13 == "" && updated.Publisher == "" && updated.Summary == "" {
		t.Fatalf("expected merged metadata from second candidate, got %+v", updated)
	}

	// Start with canceled context while jobs are queued must return promptly with no data race.
	cancelCtx, cancel := context.WithCancel(context.Background())
	svc.Start(cancelCtx)
	for i := 0; i < 4; i++ {
		svc.Enqueue(ctx, item.ID)
	}
	cancel()
	svc.Stop()
	// Second Stop must be a safe no-op.
	svc.Stop()
}

package enrich

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
	"time"

	"github.com/jpaquay/shelfbox/internal/aiclient"
	"github.com/jpaquay/shelfbox/internal/blob"
	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/db"
	"google.golang.org/genai"
	"google.golang.org/genai/interactions/models/interactions"
)

type roundTripFuncR132 func(*http.Request) (*http.Response, error)

func (fn roundTripFuncR132) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

func makePNGR132(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: uint8((x * 3) % 256), G: uint8((y * 5) % 256), B: 140, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func makeAnimatedGIFR132(t *testing.T, w, h, frames int) []byte {
	t.Helper()
	pal := color.Palette{color.RGBA{255, 255, 255, 255}, color.RGBA{20, 40, 200, 255}, color.RGBA{200, 40, 20, 255}}
	g := &gif.GIF{
		Config: image.Config{ColorModel: pal, Width: w, Height: h},
	}
	for i := 0; i < frames; i++ {
		fr := image.NewPaletted(image.Rect(0, 0, w, h), pal)
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				fr.SetColorIndex(x, y, uint8((x+y+i)%len(pal)))
			}
		}
		g.Image = append(g.Image, fr)
		g.Delay = append(g.Delay, 5)
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, g); err != nil {
		t.Fatalf("gif.EncodeAll: %v", err)
	}
	return buf.Bytes()
}

func TestEnrichCoverDownloadAndSanitizeEdgesR132(t *testing.T) {
	// Tall oversized PNG hits the maxH scale cap and re-encodes as JPEG.
	tallPNG := makePNGR132(t, 200, 1000)
	out, outExt, outMime, err := compressAndSanitizeCover(tallPNG, ".png", "image/png")
	if err != nil {
		t.Fatalf("compressAndSanitizeCover tall png: %v", err)
	}
	if outExt != ".jpg" || outMime != "image/jpeg" || len(out) == 0 {
		t.Fatalf("expected scaled tall png to become jpeg, got ext=%q mime=%q len=%d", outExt, outMime, len(out))
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(out))
	if err != nil {
		t.Fatalf("DecodeConfig scaled cover: %v", err)
	}
	if cfg.Height != 720 || cfg.Width <= 0 || cfg.Width > 480 {
		t.Fatalf("unexpected scaled dimensions: %dx%d", cfg.Width, cfg.Height)
	}

	// Same-size PNG stays PNG.
	smallPNG := makePNGR132(t, 120, 180)
	sameOut, sameExt, sameMime, err := compressAndSanitizeCover(smallPNG, ".png", "image/png")
	if err != nil {
		t.Fatalf("compressAndSanitizeCover small png: %v", err)
	}
	if sameExt != ".png" || sameMime != "image/png" || len(sameOut) == 0 {
		t.Fatalf("expected same-size png preserved, got ext=%q mime=%q", sameExt, sameMime)
	}

	// Corrupt payload after GIF header fails DecodeAll.
	if _, _, _, err := compressAndSanitizeCover([]byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;"), ".gif", "image/gif"); err == nil {
		t.Fatalf("expected invalid gif cover error")
	}
	// Truncated PNG fails image.Decode after passing DecodeConfig.
	if _, _, _, err := compressAndSanitizeCover(smallPNG[:len(smallPNG)/2], ".png", "image/png"); err == nil {
		t.Fatalf("expected truncated png decode error")
	}

	// Valid GIF (>2048 bytes) succeeds via DownloadAndCacheCover to local CoversDir.
	validGIF := makeAnimatedGIFR132(t, 128, 128, 6)
	if len(validGIF) < 2048 {
		t.Fatalf("expected test GIF >= 2048 bytes, got %d", len(validGIF))
	}
	coversDir := t.TempDir()
	svc := &Service{
		CoversDir: coversDir,
		CoverClient: &http.Client{
			Transport: roundTripFuncR132(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/gif":
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(validGIF)), Header: make(http.Header)}, nil
				case "/png":
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(smallPNG)), Header: make(http.Header)}, nil
				case "/jpeg":
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(out)), Header: make(http.Header)}, nil
				case "/readerr":
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(&errReaderR132{err: errors.New("stream reset")}), Header: make(http.Header)}, nil
				default:
					return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("missing")), Header: make(http.Header)}, nil
				}
			}),
		},
	}

	// GIF local write path.
	gifName, err := svc.DownloadAndCacheCover(context.Background(), "item-gif-r132", "https://cdn.example.invalid/gif")
	if err != nil {
		t.Fatalf("DownloadAndCacheCover gif: %v", err)
	}
	if gifName != "item-gif-r132.gif" {
		t.Fatalf("unexpected gif filename: %q", gifName)
	}
	if fi, err := os.Stat(filepath.Join(coversDir, gifName)); err != nil || fi.Mode().Perm() != 0o644 {
		t.Fatalf("expected regular 0644 gif cover, err=%v mode=%v", err, fi.Mode().Perm())
	}

	// JPEG local write path.
	jpgName, err := svc.DownloadAndCacheCover(context.Background(), "item-jpg-r132", "https://cdn.example.invalid/jpeg")
	if err != nil {
		t.Fatalf("DownloadAndCacheCover jpeg: %v", err)
	}
	if jpgName != "item-jpg-r132.jpg" {
		t.Fatalf("unexpected jpg filename: %q", jpgName)
	}

	// Body read error path.
	if _, err := svc.DownloadAndCacheCover(context.Background(), "item-err-r132", "https://cdn.example.invalid/readerr"); err == nil {
		t.Fatalf("expected read error from cover stream")
	}

	// Destination is a directory (non-regular) -> rejected.
	if err := os.MkdirAll(filepath.Join(coversDir, "dir-item.png"), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if _, err := svc.DownloadAndCacheCover(context.Background(), "dir-item", "https://cdn.example.invalid/png"); err == nil {
		t.Fatalf("expected non-regular destination error")
	}

	// CoversDir pointing at a regular file -> MkdirAll fails.
	notDir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notDir, []byte("x"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	badDirSvc := &Service{CoversDir: notDir, CoverClient: svc.CoverClient}
	if _, err := badDirSvc.DownloadAndCacheCover(context.Background(), "item-baddir", "https://cdn.example.invalid/png"); err == nil {
		t.Fatalf("expected MkdirAll error for non-directory CoversDir")
	}

	// Concurrent cover downloads with -race.
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			id := "conc-r132-" + string(rune('a'+idx))
			if _, err := svc.DownloadAndCacheCover(context.Background(), id, "https://cdn.example.invalid/png"); err != nil {
				t.Errorf("concurrent DownloadAndCacheCover(%s): %v", id, err)
			}
		}(i)
	}
	wg.Wait()
}

type errReaderR132 struct {
	err error
}

func (e *errReaderR132) Read(_ []byte) (int, error) {
	return 0, e.err
}

func TestEnrichItemGeminiFallbackAndSharedBlobR132(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "enrich_r132.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	blobStore := blob.NewLocalStore(t.TempDir())
	svc := NewServiceWithTarget(store, t.TempDir(), aiclient.Target{}, "", blobStore)
	svc.GoogleBooks = nil
	svc.OpenLibrary = nil
	svc.AppleBooks = nil
	svc.Wikipedia = nil

	var mode atomic.Int32
	summarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch mode.Load() {
		case 0:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":     "inter-r132",
				"status": "completed",
				"steps": []map[string]any{
					{
						"type": "model_output",
						"content": []map[string]any{
							{"type": "text", "text": "Synthesized fallback summary for test."},
						},
					},
				},
			})
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": "temporary unavailable"}})
		case 2:
			_ = json.NewEncoder(w).Encode(map[string]any{})
		}
	}))
	defer summarySrv.Close()

	gs := &GeminiSummaryFallback{
		DefaultModel: config.ModelGemini4Helium,
		clientFactory: func(fCtx context.Context, target aiclient.Target) (*genai.Client, error) {
			apiKey := target.APIKey
			if apiKey == "" {
				apiKey = "dummy-vertex-proxy-key-r132"
			}
			return genai.NewClient(fCtx, &genai.ClientConfig{
				Backend: genai.BackendGeminiAPI,
				APIKey:  apiKey,
				HTTPOptions: genai.HTTPOptions{
					BaseURL:    summarySrv.URL,
					APIVersion: "v1beta",
				},
			})
		},
	}
	svc.GeminiSummary = gs
	svc.ResolveGeminiTarget = func(_ context.Context) (aiclient.Target, string) {
		return aiclient.ForAPIKey("dummy-summary-key-r132"), config.ModelGemini4Helium
	}

	// Create item with missing shared cover path to cover shared: prefix existence check.
	it1, err := store.CreateItem(ctx, db.ItemInput{
		Title:    "Fallback Book One",
		ISBN13:   "9780131103627",
		Language: "en",
	})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}
	if err := store.SetItemEnrichment(ctx, it1.ID, "shared:missing-hash.jpg", "", "", "", "9780131103627", "", nil, nil, "pending", ""); err != nil {
		t.Fatalf("SetItemEnrichment: %v", err)
	}

	var nilCtx context.Context
	if err := svc.EnrichItem(nilCtx, it1.ID); err != nil {
		t.Fatalf("EnrichItem (gemini summary success): %v", err)
	}
	got1, err := store.GetItem(ctx, it1.ID)
	if err != nil {
		t.Fatalf("GetItem: %v", err)
	}
	if got1.Summary != "Synthesized fallback summary for test." || got1.EnrichStatus != "enriched" {
		t.Fatalf("unexpected enriched item: status=%q summary=%q", got1.EnrichStatus, got1.Summary)
	}
	// LLM summary must NOT poison cross-tenant catalog_cache.
	if cached, cErr := store.GetCatalogCache(ctx, "9780131103627", "en"); cErr == nil && cached != nil && cached.Summary != "" {
		t.Fatalf("expected LLM summary not persisted to catalog_cache, got %+v", cached)
	}

	// Retryable error from ResolveGemini fallback path sets pending status.
	svc.ResolveGeminiTarget = nil
	svc.ResolveGemini = func(_ context.Context) (string, string) {
		return "dummy-summary-key-r132", ""
	}
	mode.Store(1)
	it2, err := store.CreateItem(ctx, db.ItemInput{Title: "Fallback Book Two", Language: "en"})
	if err != nil {
		t.Fatalf("CreateItem it2: %v", err)
	}
	if err := svc.EnrichItem(ctx, it2.ID); err != nil {
		t.Fatalf("EnrichItem (retryable gemini err): %v", err)
	}
	got2, _ := store.GetItem(ctx, it2.ID)
	if got2.EnrichStatus != "pending" {
		t.Fatalf("expected pending status on retryable summary error, got %q", got2.EnrichStatus)
	}

	// FetchSummary / fetchSummaryWithServer with unconfigured target return empty without error.
	emptyGS := &GeminiSummaryFallback{}
	if sum, err := emptyGS.FetchSummary(nilCtx, SearchQuery{Title: "X"}, "", ""); err != nil || sum != "" {
		t.Fatalf("expected empty FetchSummary, got sum=%q err=%v", sum, err)
	}
	if sum, err := emptyGS.fetchSummaryWithServer(nilCtx, SearchQuery{Title: "X"}, "", "", aiclient.Target{}); err != nil || sum != "" {
		t.Fatalf("expected empty fetchSummaryWithServer, got sum=%q err=%v", sum, err)
	}

	// Vertex model rewrite + nil OutputText path.
	mode.Store(2)
	vertexTarget := aiclient.ForVertex("proj-r132", "us-central1")
	if sum, err := gs.FetchSummaryForTarget(nilCtx, SearchQuery{Title: "Vertex Test"}, vertexTarget, config.ModelGemini4Helium); err != nil || sum != "" {
		t.Fatalf("expected empty summary on empty interaction response, got sum=%q err=%v", sum, err)
	}

	// Concurrent getClientWithContext calls hit the double-checked cache path safely under -race.
	var factoryCalls atomic.Int64
	raceGS := &GeminiSummaryFallback{
		clientFactory: func(fCtx context.Context, target aiclient.Target) (*genai.Client, error) {
			factoryCalls.Add(1)
			time.Sleep(5 * time.Millisecond)
			return genai.NewClient(fCtx, &genai.ClientConfig{
				Backend: genai.BackendGeminiAPI,
				APIKey:  target.APIKey,
				HTTPOptions: genai.HTTPOptions{
					BaseURL:    summarySrv.URL,
					APIVersion: "v1beta",
				},
			})
		},
	}
	target := aiclient.ForAPIKey("dummy-race-key-r132")
	var wg sync.WaitGroup
	clients := make([]*genai.Client, 8)
	for i := range clients {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			c, err := raceGS.getClientWithContext(context.Background(), target)
			if err != nil {
				t.Errorf("getClientWithContext[%d]: %v", idx, err)
				return
			}
			clients[idx] = c
		}(i)
	}
	wg.Wait()
	for i := 1; i < len(clients); i++ {
		if clients[i] != clients[0] {
			t.Fatalf("expected all concurrent callers to share cached client")
		}
	}

	// CountSearchQueries reads GoogleSearchCallStep steps accurately.
	qCount := CountSearchQueries(&interactions.Interaction{
		Steps: []interactions.Step{
			{
				Type: interactions.StepTypeGoogleSearchCall,
				GoogleSearchCallStep: &interactions.GoogleSearchCallStep{
					Arguments: interactions.GoogleSearchCallArguments{
						Queries: []string{"one", "two"},
					},
				},
			},
		},
	})
	if qCount != 2 || qCount == math.MaxInt {
		t.Fatalf("unexpected CountSearchQueries result: %d", qCount)
	}

	// searchMatchesWithStatus with nil context, tokenOverlapScore stopword-only, hasVolumeRightBoundary alnum.
	if matches, transient := svc.searchMatchesWithStatus(nilCtx, SearchQuery{Title: "None"}); transient || len(matches) != 0 {
		t.Fatalf("expected empty searchMatchesWithStatus, got matches=%d transient=%v", len(matches), transient)
	}
	if sc := tokenOverlapScore("the a", "dune"); sc != 0 {
		t.Fatalf("expected 0 overlap for stopword-only input, got %v", sc)
	}
	if hasVolumeRightBoundary([]rune("1a"), 1, true) {
		t.Fatalf("expected alphanumeric continuation '1a' to reject volume boundary")
	}
}

func TestEnrichProviderClientsEdgesR132(t *testing.T) {
	// AppleBooks: empty trackName skipped + bad base URL error.
	abSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results": []map[string]any{
				{"trackName": "   ", "artistName": "Author One"},
				{"trackName": "Valid Album", "artistName": "Author Two", "releaseDate": "2024-05-01T00:00:00Z"},
			},
		})
	}))
	defer abSrv.Close()
	ab := &AppleBooksClient{BaseURL: abSrv.URL, HTTPClient: abSrv.Client()}
	abCands, err := ab.Search(context.Background(), SearchQuery{Title: "Valid Album", Language: "en"})
	if err != nil || len(abCands) != 1 || abCands[0].Title != "Valid Album" {
		t.Fatalf("unexpected AppleBooks results: cands=%+v err=%v", abCands, err)
	}
	badAB := &AppleBooksClient{BaseURL: "http://example.invalid/\x7f", HTTPClient: abSrv.Client()}
	if _, err := badAB.runSearch(context.Background(), badAB.BaseURL, "us", "en", "term"); err == nil {
		t.Fatalf("expected request creation error for control char URL in AppleBooks")
	}

	// GoogleBooks: series-only + volume query, empty title skipped, bad URL error.
	var lastGBQuery string
	gbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastGBQuery = r.URL.Query().Get("q")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items": []map[string]any{
				{"volumeInfo": map[string]any{"title": "  "}},
				{"volumeInfo": map[string]any{"title": "Series Tome 2", "authors": []string{"Author One"}}},
			},
		})
	}))
	defer gbSrv.Close()
	gb := &GoogleBooksClient{BaseURL: gbSrv.URL, HTTPClient: gbSrv.Client()}
	gbCands, err := gb.Search(context.Background(), SearchQuery{SeriesName: "Alpha", VolumeNumber: "2"})
	if err != nil || len(gbCands) != 1 || !strings.Contains(lastGBQuery, `"Alpha"`) || !strings.Contains(lastGBQuery, "2") {
		t.Fatalf("unexpected GoogleBooks results: q=%q cands=%+v err=%v", lastGBQuery, gbCands, err)
	}
	badGB := &GoogleBooksClient{BaseURL: "http://example.invalid/\x7f", HTTPClient: gbSrv.Client()}
	if _, err := badGB.Search(context.Background(), SearchQuery{Title: "X"}); err == nil {
		t.Fatalf("expected request creation error for control char URL in GoogleBooks")
	}

	// OpenLibrary: ISBN hit with no cover supplements via searchDocs, plus publisher/pageCount/ISBN10/work description errors.
	olSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/isbn/"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"title": "ISBN Ten Book",
				"works": []map[string]string{{"key": "/works/OL1W"}},
			})
		case r.URL.Path == "/works/OL1W.json":
			_, _ = w.Write([]byte("{corrupt-json"))
		case r.URL.Path == "/search.json":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"docs": []map[string]any{
					{
						"title":                  "Search Supplement",
						"publisher":              []string{"Sample Press"},
						"number_of_pages_median": 240,
						"isbn":                   []string{"0131103628", "9780131103627"},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer olSrv.Close()
	ol := &OpenLibraryClient{BaseURL: olSrv.URL, CoverBaseURL: "https://covers.example.invalid", HTTPClient: olSrv.Client()}
	olCands, err := ol.Search(context.Background(), SearchQuery{ISBN: "0131103628", Title: "Search Supplement", SeriesName: "Saga", VolumeNumber: "3"})
	if err != nil || len(olCands) == 0 {
		t.Fatalf("expected OpenLibrary results, got %+v err=%v", olCands, err)
	}
	if olCands[0].ISBN10 != "0131103628" {
		t.Fatalf("expected ISBN10 backfill, got %+v", olCands[0])
	}
	// Bad URL in fetchByISBN, searchDocs, fetchWorkDescription.
	if _, err := ol.fetchByISBN(context.Background(), "http://example.invalid/\x7f", "https://covers.example.invalid", "0131103628"); err == nil {
		t.Fatalf("expected fetchByISBN request error")
	}
	if _, err := ol.searchDocs(context.Background(), "http://example.invalid/\x7f", "https://covers.example.invalid", SearchQuery{Title: "T"}); err == nil {
		t.Fatalf("expected searchDocs request error")
	}
	if desc := ol.fetchWorkDescription(context.Background(), "http://example.invalid/\x7f", "/works/OL1W"); desc != "" {
		t.Fatalf("expected empty description for invalid base URL, got %q", desc)
	}
	if desc := ol.fetchWorkDescription(context.Background(), olSrv.URL, "/works/OL1W"); desc != "" {
		t.Fatalf("expected empty description for corrupt json, got %q", desc)
	}

	// Wikipedia: empty extract skipped, valid non-SVG OriginalImage selected, >5 titles truncated, bad raw[1] error, bad URL error.
	var wikiMode atomic.Int32
	wikiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/w/api.php"):
			switch wikiMode.Load() {
			case 0:
				_ = json.NewEncoder(w).Encode([]any{"q", []string{"EmptyPage", "ValidBook", "Third", "Fourth", "Fifth", "Sixth"}})
			case 1:
				_, _ = w.Write([]byte(`["q", {"bad": true}]`))
			}
		case strings.HasSuffix(r.URL.Path, "/api/rest_v1/page/summary/EmptyPage"):
			_ = json.NewEncoder(w).Encode(map[string]any{"title": "EmptyPage", "extract": "   "})
		case strings.HasSuffix(r.URL.Path, "/api/rest_v1/page/summary/ValidBook"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"title":         "ValidBook",
				"description":   "graphic novel published in 2020",
				"extract":       "A celebrated graphic novel volume.",
				"originalimage": map[string]string{"source": "https://img.example.invalid/cover.jpg"},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer wikiSrv.Close()
	wiki := &WikipediaClient{
		BaseURLTemplate: wikiSrv.URL + "/%s",
		HTTPClient:      wikiSrv.Client(),
	}
	wikiCands, err := wiki.Search(context.Background(), SearchQuery{Title: "ValidBook", Language: "en"})
	if err != nil || len(wikiCands) != 1 || wikiCands[0].CoverURL != "https://img.example.invalid/cover.jpg" {
		t.Fatalf("unexpected Wikipedia results: %+v err=%v", wikiCands, err)
	}
	titles, err := wiki.openSearch(context.Background(), wikiSrv.URL, "ValidBook")
	if err != nil || len(titles) != 5 {
		t.Fatalf("expected openSearch capped at 5 titles, got len=%d err=%v", len(titles), err)
	}
	wikiMode.Store(1)
	if _, err := wiki.openSearch(context.Background(), wikiSrv.URL, "ValidBook"); err == nil {
		t.Fatalf("expected openSearch unmarshal error for invalid titles array")
	}
	if _, err := wiki.openSearch(context.Background(), "http://example.invalid/\x7f", "q"); err == nil {
		t.Fatalf("expected openSearch request error for control char URL")
	}
	if _, err := wiki.fetchSummary(context.Background(), "http://example.invalid/\x7f", "Page"); err == nil {
		t.Fatalf("expected fetchSummary request error for control char URL")
	}
}

func TestEnrichSSRFSafeClientDialEdgesR132(t *testing.T) {
	client := newSSRFSafeClient(2 * time.Second)
	tr, ok := client.Transport.(*http.Transport)
	if !ok || tr.DialContext == nil {
		t.Fatalf("expected SSRF transport with DialContext")
	}
	// Missing port fails SplitHostPort.
	if _, err := tr.DialContext(context.Background(), "tcp", "example.invalid"); err == nil {
		t.Fatalf("expected SplitHostPort error")
	}
	// Disallowed port fails.
	if _, err := tr.DialContext(context.Background(), "tcp", "example.invalid:22"); err == nil {
		t.Fatalf("expected blocked port error")
	}
	// Blocked hostname fails.
	if _, err := tr.DialContext(context.Background(), "tcp", "localhost:80"); err == nil {
		t.Fatalf("expected blocked hostname error")
	}
	// Unresolvable .invalid TLD fails DNS lookup offline.
	if _, err := tr.DialContext(context.Background(), "tcp", "nonexistent.invalid:443"); err == nil {
		t.Fatalf("expected DNS error for nonexistent.invalid")
	}
	// Blocked literal IP fails before dialing.
	if _, err := tr.DialContext(context.Background(), "tcp", "127.0.0.1:80"); err == nil {
		t.Fatalf("expected blocked loopback IP error")
	}
	// Concurrent CheckRedirect safety.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest(http.MethodGet, "https://203.0.113.10:443/cover.jpg", nil)
			if err := client.CheckRedirect(req, []*http.Request{req}); err == nil {
				t.Errorf("expected TEST-NET-3 redirect IP blocked")
			}
		}()
	}
	wg.Wait()
}

package enrich

import (
	"bytes"
	"context"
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
	"github.com/jpaquay/shelfbox/internal/config"
	"google.golang.org/genai"
	"google.golang.org/genai/interactions/models/interactions"
)

type roundTripFuncR141 func(*http.Request) (*http.Response, error)

func (fn roundTripFuncR141) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

func makePNGR141(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: uint8((x * 5) % 256), G: uint8((y * 13) % 256), B: 140, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func makeGIFR141(t *testing.T, w, h, frames int) []byte {
	t.Helper()
	pal := color.Palette{color.Black, color.White, color.RGBA{R: 20, G: 120, B: 200, A: 255}}
	g := &gif.GIF{}
	for i := 0; i < frames; i++ {
		im := image.NewPaletted(image.Rect(0, 0, w, h), pal)
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				im.SetColorIndex(x, y, uint8((x+y+i)%len(pal)))
			}
		}
		g.Image = append(g.Image, im)
		g.Delay = append(g.Delay, 5)
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, g); err != nil {
		t.Fatalf("gif.EncodeAll: %v", err)
	}
	return buf.Bytes()
}

func TestEnrichDownloadAndCoverSanitizeEdgesR141(t *testing.T) {
	// Tiny valid GIF (< 2048 bytes) is rejected as a placeholder.
	tinyGIF := makeGIFR141(t, 8, 8, 1)
	if len(tinyGIF) >= 2048 {
		t.Fatalf("expected tiny GIF < 2048 bytes, got %d", len(tinyGIF))
	}
	svcTiny := &Service{
		CoversDir: t.TempDir(),
		CoverClient: &http.Client{
			Transport: roundTripFuncR141(func(_ *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(bytes.NewReader(tinyGIF)),
				}, nil
			}),
		},
	}
	if _, err := svcTiny.DownloadAndCacheCover(context.Background(), "item-tiny-gif", "https://covers.example/tiny.gif"); err == nil || !strings.Contains(err.Error(), "tiny placeholder gif") {
		t.Fatalf("expected tiny placeholder gif rejection, got %v", err)
	}

	// PNG header followed by truncated body passes DetectContentType but fails bounds/decode validation.
	corruptPNG := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, bytes.Repeat([]byte{0x01}, 80)...)
	svcCorrupt := &Service{
		CoversDir: t.TempDir(),
		CoverClient: &http.Client{
			Transport: roundTripFuncR141(func(_ *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(bytes.NewReader(corruptPNG)),
				}, nil
			}),
		},
	}
	if _, err := svcCorrupt.DownloadAndCacheCover(context.Background(), "item-corrupt-png", "https://covers.example/corrupt.png"); err == nil {
		t.Fatalf("expected error for corrupt PNG payload")
	}

	// CoversDir pointing to an existing regular file causes os.MkdirAll failure.
	tmpDir := t.TempDir()
	fileAsDir := filepath.Join(tmpDir, "not-a-dir")
	if err := os.WriteFile(fileAsDir, []byte("x"), 0o600); err != nil {
		t.Fatalf("write fileAsDir: %v", err)
	}
	validPNG := makePNGR141(t, 80, 100)
	svcBadDir := &Service{
		CoversDir: fileAsDir,
		CoverClient: &http.Client{
			Transport: roundTripFuncR141(func(_ *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(bytes.NewReader(validPNG)),
				}, nil
			}),
		},
	}
	if _, err := svcBadDir.DownloadAndCacheCover(context.Background(), "item-bad-dir", "https://covers.example/ok.png"); err == nil {
		t.Fatalf("expected MkdirAll error when CoversDir is a file")
	}

	// Read-only CoversDir triggers CreateTemp failure when not running as root.
	if os.Geteuid() != 0 {
		roDir := filepath.Join(tmpDir, "ro-covers")
		if err := os.Mkdir(roDir, 0o500); err != nil {
			t.Fatalf("mkdir roDir: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(roDir, 0o700) })
		svcRO := &Service{
			CoversDir:   roDir,
			CoverClient: svcBadDir.CoverClient,
		}
		if _, err := svcRO.DownloadAndCacheCover(context.Background(), "item-ro", "https://covers.example/ok.png"); err == nil {
			t.Fatalf("expected CreateTemp error for read-only CoversDir")
		}
	}

	// compressAndSanitizeCover rejects GIF with > maxCoverGIFFrames frames.
	tooManyFrames := makeGIFR141(t, 4, 4, maxCoverGIFFrames+1)
	if _, _, _, err := compressAndSanitizeCover(tooManyFrames, ".gif", "image/gif"); err == nil || !strings.Contains(err.Error(), "too many frames") {
		t.Fatalf("expected too many frames error, got %v", err)
	}

	// compressAndSanitizeCover rejects GIF whose logical screen exceeds maxCoverSrcDim.
	wideGIF := makeGIFR141(t, 4, 4, 1)
	var gWide gif.GIF
	decoded, err := gif.DecodeAll(bytes.NewReader(wideGIF))
	if err != nil {
		t.Fatalf("gif.DecodeAll: %v", err)
	}
	gWide = *decoded
	gWide.Config.Width = maxCoverSrcDim + 10
	gWide.Config.Height = 10
	var wideBuf bytes.Buffer
	if err := gif.EncodeAll(&wideBuf, &gWide); err != nil {
		t.Fatalf("gif.EncodeAll wide: %v", err)
	}
	if _, _, _, err := compressAndSanitizeCover(wideBuf.Bytes(), ".gif", "image/gif"); err == nil || !strings.Contains(err.Error(), "dimensions out of bounds") {
		t.Fatalf("expected GIF dimensions out of bounds error, got %v", err)
	}

	// compressAndSanitizeCover rejects GIF whose cumulative frame pixels exceed maxCoverGIFTotalPixels.
	var bigFrameBuf bytes.Buffer
	pal := color.Palette{color.Black, color.White}
	bigGIF := &gif.GIF{
		Config: image.Config{ColorModel: pal, Width: 2048, Height: 2048},
	}
	// 9 frames * (2048 * 2048) = 37,748,736 > maxCoverGIFTotalPixels (32,000,000).
	baseFrame := image.NewPaletted(image.Rect(0, 0, 2048, 2048), pal)
	for i := 0; i < 9; i++ {
		bigGIF.Image = append(bigGIF.Image, baseFrame)
		bigGIF.Delay = append(bigGIF.Delay, 5)
	}
	if err := gif.EncodeAll(&bigFrameBuf, bigGIF); err != nil {
		t.Fatalf("gif.EncodeAll big: %v", err)
	}
	if _, _, _, err := compressAndSanitizeCover(bigFrameBuf.Bytes(), ".gif", "image/gif"); err == nil || !strings.Contains(err.Error(), "total pixel budget") {
		t.Fatalf("expected total pixel budget error, got %v", err)
	}

	// Concurrent DownloadAndCacheCover calls with a shared 1-slot semaphore under -race.
	outDir := t.TempDir()
	svcRace := &Service{
		CoversDir:      outDir,
		coverDecodeSem: make(chan struct{}, 1),
		CoverClient: &http.Client{
			Transport: roundTripFuncR141(func(_ *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(bytes.NewReader(validPNG)),
				}, nil
			}),
		},
	}
	var wg sync.WaitGroup
	var okCount atomic.Int32
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			id := "cover-race-item"
			if idx%2 == 0 {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				_, _ = svcRace.DownloadAndCacheCover(ctx, id, "https://covers.example/ok.png")
				return
			}
			name, err := svcRace.DownloadAndCacheCover(context.Background(), id, "https://covers.example/ok.png")
			if err == nil && strings.HasSuffix(name, ".png") {
				okCount.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if okCount.Load() == 0 {
		t.Fatalf("expected at least one successful concurrent cover save")
	}

	// tokenOverlapScore edge cases.
	if s := tokenOverlapScore("   ", "alpha beta"); s != 0 {
		t.Fatalf("expected 0 for whitespace-only first input, got %d", s)
	}
	if s := tokenOverlapScore("alpha alpha beta", "alpha gamma"); s != 10 {
		t.Fatalf("expected 10 for 1/2 unique token hit, got %d", s)
	}
	if s := tokenOverlapScore("ab cd", "ab cd"); s != 0 {
		t.Fatalf("expected 0 for tokens shorter than 3 runes, got %d", s)
	}
}

func TestEnrichSSRFClientDialAndRedirectEdgesR141(t *testing.T) {
	client := newSSRFSafeClient(time.Second)
	tr, ok := client.Transport.(*http.Transport)
	if !ok || tr.DialContext == nil {
		t.Fatalf("expected *http.Transport with DialContext")
	}

	// Missing port.
	if _, err := tr.DialContext(context.Background(), "tcp", "example.com"); err == nil {
		t.Fatalf("expected SplitHostPort error for missing port")
	}
	// Disallowed port.
	if _, err := tr.DialContext(context.Background(), "tcp", "example.com:22"); err == nil || !strings.Contains(err.Error(), "blocked cover port") {
		t.Fatalf("expected blocked cover port error, got %v", err)
	}
	// Blocked hostname.
	if _, err := tr.DialContext(context.Background(), "tcp", "localhost:443"); err == nil || !strings.Contains(err.Error(), "blocked host") {
		t.Fatalf("expected blocked host error, got %v", err)
	}
	// DownloadAndCacheCover with CoverClient == nil uses newSSRFSafeClient and rejects loopback hostname.
	svcDefaultClient := &Service{CoversDir: t.TempDir()}
	if _, err := svcDefaultClient.DownloadAndCacheCover(context.Background(), "item-ssrf", "http://localhost:80/cover.png"); err == nil {
		t.Fatalf("expected SSRF rejection for localhost")
	}

	// CheckRedirect rules.
	req, _ := http.NewRequest(http.MethodGet, "https://covers.example/img.png", nil)
	if err := client.CheckRedirect(req, make([]*http.Request, 4)); err == nil || !strings.Contains(err.Error(), "too many redirects") {
		t.Fatalf("expected too many redirects error, got %v", err)
	}
	badScheme, _ := http.NewRequest(http.MethodGet, "file:///tmp/cover.png", nil)
	if err := client.CheckRedirect(badScheme, nil); err == nil || !strings.Contains(err.Error(), "blocked redirect scheme") {
		t.Fatalf("expected blocked redirect scheme error, got %v", err)
	}
	badPort, _ := http.NewRequest(http.MethodGet, "https://covers.example:9999/img.png", nil)
	if err := client.CheckRedirect(badPort, nil); err == nil || !strings.Contains(err.Error(), "blocked redirect port") {
		t.Fatalf("expected blocked redirect port error, got %v", err)
	}
	tooLong, _ := http.NewRequest(http.MethodGet, "https://covers.example/"+strings.Repeat("a", maxEnrichURLBytes), nil)
	if err := client.CheckRedirect(tooLong, nil); err == nil || !strings.Contains(err.Error(), "redirect URL too long") {
		t.Fatalf("expected redirect URL too long error, got %v", err)
	}
	badHost, _ := http.NewRequest(http.MethodGet, "https://localhost/img.png", nil)
	if err := client.CheckRedirect(badHost, nil); err == nil {
		t.Fatalf("expected blocked host error on redirect")
	}
}

func TestEnrichOpenLibraryAndWikipediaCancelEdgesR141(t *testing.T) {
	// OpenLibrary: ISBN lookup succeeds without CoverURL -> appends searchDocs result with cover.
	var olSearchCalls atomic.Int32
	olSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/isbn/"):
			_, _ = w.Write([]byte(`{"title":"No Cover Edition","number_of_pages":120}`))
		case r.URL.Path == "/search.json":
			olSearchCalls.Add(1)
			_, _ = w.Write([]byte(`{"docs":[{"title":"No Cover Edition","cover_i":99999,"key":"/works/OL1W"}]}`))
		case r.URL.Path == "/works/OL1W.json":
			// Invalid JSON exercises fetchWorkDescription decode failure path.
			_, _ = w.Write([]byte(`{broken-json`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer olSrv.Close()

	ol := &OpenLibraryClient{
		BaseURL:      olSrv.URL,
		CoverBaseURL: "ftp://invalid.example",
		HTTPClient:   olSrv.Client(),
	}
	cands, err := ol.Search(context.Background(), SearchQuery{ISBN: "9780306406157", Title: "No Cover Edition"})
	if err != nil {
		t.Fatalf("OpenLibrary Search: %v", err)
	}
	if len(cands) < 2 || olSearchCalls.Load() == 0 {
		t.Fatalf("expected ISBN candidate plus searchDocs fallback, got cands=%d searchCalls=%d", len(cands), olSearchCalls.Load())
	}

	// OpenLibrary: ISBN succeeds without CoverURL while context is canceled before searchDocs -> returns ISBN candidate only.
	cancelAfterISBN, cancelISBN := context.WithCancel(context.Background())
	olCancelSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/isbn/") {
			_, _ = w.Write([]byte(`{"title":"Cancel After ISBN"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer olCancelSrv.Close()

	olCancel := &OpenLibraryClient{
		BaseURL:      olCancelSrv.URL,
		CoverBaseURL: "ftp://invalid.example",
		HTTPClient: &http.Client{
			Transport: roundTripFuncR141(func(req *http.Request) (*http.Response, error) {
				resp, err := olCancelSrv.Client().Transport.RoundTrip(req)
				if err == nil && strings.HasPrefix(req.URL.Path, "/isbn/") {
					body, rErr := io.ReadAll(resp.Body)
					_ = resp.Body.Close()
					if rErr != nil {
						return nil, rErr
					}
					cancelISBN()
					resp.Body = io.NopCloser(bytes.NewReader(body))
				}
				return resp, err
			}),
		},
	}
	isbnOnly, err := olCancel.Search(cancelAfterISBN, SearchQuery{ISBN: "9780306406157", Title: "Cancel After ISBN"})
	if err != nil || len(isbnOnly) != 1 {
		t.Fatalf("expected single ISBN candidate when ctx canceled after ISBN hit, got len=%d err=%v", len(isbnOnly), err)
	}

	// OpenLibrary: searchDocs with pre-canceled ctx exits at loop guard.
	canceledCtx, cancelFn := context.WithCancel(context.Background())
	cancelFn()
	if _, err := ol.searchDocs(canceledCtx, olSrv.URL, olSrv.URL, SearchQuery{Title: "Something"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from searchDocs, got %v", err)
	}

	// Wikipedia: context canceled right after openSearch returns titles.
	wikiCtx, wikiCancel := context.WithCancel(context.Background())
	wikiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/w/api.php") {
			_, _ = w.Write([]byte(`["test",["Sample Book"],["desc"],["https://en.wikipedia.org/wiki/Sample_Book"]]`))
			return
		}
		_, _ = w.Write([]byte(`{not-json`))
	}))
	defer wikiSrv.Close()

	wp := &WikipediaClient{
		BaseURLTemplate: wikiSrv.URL + "/%s",
		HTTPClient: &http.Client{
			Transport: roundTripFuncR141(func(req *http.Request) (*http.Response, error) {
				resp, err := wikiSrv.Client().Transport.RoundTrip(req)
				if err == nil && strings.HasSuffix(req.URL.Path, "/w/api.php") {
					body, rErr := io.ReadAll(resp.Body)
					_ = resp.Body.Close()
					if rErr != nil {
						return nil, rErr
					}
					wikiCancel()
					resp.Body = io.NopCloser(bytes.NewReader(body))
				}
				return resp, err
			}),
		},
	}
	if _, err := wp.Search(wikiCtx, SearchQuery{Title: "Sample Book", Language: "en"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from Wikipedia Search, got %v", err)
	}

	// Wikipedia: fetchSummary returns decode error on malformed JSON.
	wpRaw := &WikipediaClient{
		BaseURLTemplate: wikiSrv.URL + "/%s",
		HTTPClient:      wikiSrv.Client(),
	}
	if _, err := wpRaw.fetchSummary(context.Background(), wikiSrv.URL, "Sample Book"); err == nil {
		t.Fatalf("expected decode error from fetchSummary on malformed JSON")
	}

	// Wikipedia: pre-canceled context returns context.Canceled immediately.
	if _, err := wpRaw.Search(canceledCtx, SearchQuery{Title: "Sample Book", Language: "en"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on pre-canceled Wikipedia Search, got %v", err)
	}

	// Concurrent OpenLibrary + Wikipedia calls under -race.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = ol.Search(context.Background(), SearchQuery{ISBN: "9780306406157", Title: "No Cover Edition"})
		}()
		go func() {
			defer wg.Done()
			_, _ = wpRaw.fetchSummary(context.Background(), wikiSrv.URL, "Book")
		}()
	}
	wg.Wait()
}

func TestEnrichGeminiSummaryOverflowAndCancelEdgesR141(t *testing.T) {
	// CountSearchQueries clamps integer overflow across usage entries and prefers stepCount when larger.
	gType := interactions.GroundingToolCountTypeGoogleSearch
	maxCount := math.MaxInt
	one := 1
	interOverflow := &interactions.Interaction{
		Usage: &interactions.Usage{
			GroundingToolCount: []interactions.GroundingToolCount{
				{Type: &gType, Count: &maxCount},
				{Type: &gType, Count: &one},
			},
		},
	}
	if got := CountSearchQueries(interOverflow); got != math.MaxInt {
		t.Fatalf("expected math.MaxInt clamp on usage overflow, got %d", got)
	}

	interSteps := &interactions.Interaction{
		Usage: &interactions.Usage{
			GroundingToolCount: []interactions.GroundingToolCount{
				{Type: &gType, Count: &one},
			},
		},
		Steps: []interactions.Step{
			{
				Type: interactions.StepTypeGoogleSearchCall,
				GoogleSearchCallStep: &interactions.GoogleSearchCallStep{
					Arguments: interactions.GoogleSearchCallArguments{
						Queries: []string{"q1", "q2", "q3"},
					},
				},
			},
		},
	}
	if got := CountSearchQueries(interSteps); got != 3 {
		t.Fatalf("expected stepCount=3 to win over usageCount=1, got %d", got)
	}

	// FetchSummaryForTarget returns ctx.Err() if context is canceled during clientFactory.
	ctx, cancel := context.WithCancel(context.Background())
	gCancelFactory := &GeminiSummaryFallback{
		clientFactory: func(_ context.Context, _ aiclient.Target) (*genai.Client, error) {
			cancel()
			return genai.NewClient(context.Background(), &genai.ClientConfig{
				APIKey:  "dummy-summary-key",
				Backend: genai.BackendGeminiAPI,
			})
		},
	}
	if _, err := gCancelFactory.FetchSummaryForTarget(ctx, SearchQuery{Title: "Edge Book"}, aiclient.ForAPIKey("dummy-summary-key"), config.ModelGemini4Helium); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled after clientFactory, got %v", err)
	}

	// FetchSummaryForTarget returns "", nil when Create returns a JSON null/empty interaction.
	emptySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`null`))
	}))
	defer emptySrv.Close()

	gEmpty := &GeminiSummaryFallback{
		clientFactory: func(_ context.Context, _ aiclient.Target) (*genai.Client, error) {
			return genai.NewClient(context.Background(), &genai.ClientConfig{
				APIKey:  "dummy-summary-key",
				Backend: genai.BackendGeminiAPI,
				HTTPOptions: genai.HTTPOptions{
					BaseURL: emptySrv.URL,
				},
				HTTPClient: emptySrv.Client(),
			})
		},
	}
	sum, err := gEmpty.FetchSummaryForTarget(context.Background(), SearchQuery{Title: "Empty Interaction"}, aiclient.ForAPIKey("dummy-summary-key"), "")
	if err != nil || sum != "" {
		t.Fatalf("expected empty summary and nil error, got sum=%q err=%v", sum, err)
	}

	// Concurrent FetchSummaryForTarget calls sharing client cache with Vertex target model remap.
	var calls atomic.Int32
	summarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"int-1","status":"completed","steps":[{"type":"model_output","content":[{"type":"text","text":"Concise test synopsis."}]}],"usage":{"grounding_tool_count":[{"type":"google_search","count":2}]}}`))
	}))
	defer summarySrv.Close()

	var reported atomic.Int64
	gVertex := &GeminiSummaryFallback{
		OnSearchQueries: func(_ context.Context, n int) {
			reported.Add(int64(n))
		},
		clientFactory: func(_ context.Context, _ aiclient.Target) (*genai.Client, error) {
			return genai.NewClient(context.Background(), &genai.ClientConfig{
				APIKey:  "dummy-summary-key",
				Backend: genai.BackendGeminiAPI,
				HTTPOptions: genai.HTTPOptions{
					BaseURL: summarySrv.URL,
				},
				HTTPClient: summarySrv.Client(),
			})
		},
	}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := gVertex.FetchSummaryForTarget(context.Background(), SearchQuery{Title: "Vertex Book"}, aiclient.ForVertex("test-proj", "us-central1"), config.ModelGemini4Helium)
			if err != nil || got != "Concise test synopsis." {
				t.Errorf("unexpected Vertex FetchSummaryForTarget result: got=%q err=%v", got, err)
			}
		}()
	}
	wg.Wait()
	if calls.Load() != 4 || reported.Load() != 8 {
		t.Fatalf("expected 4 calls and 8 reported search queries, got calls=%d reported=%d", calls.Load(), reported.Load())
	}

	// Error from clientFactory propagates cleanly.
	gErrFactory := &GeminiSummaryFallback{
		clientFactory: func(_ context.Context, _ aiclient.Target) (*genai.Client, error) {
			return nil, errors.New("factory boom")
		},
	}
	if _, err := gErrFactory.FetchSummaryForTarget(context.Background(), SearchQuery{Title: "Fail"}, aiclient.ForAPIKey("dummy-summary-key"), ""); err == nil || !strings.Contains(err.Error(), "factory boom") {
		t.Fatalf("expected factory error, got %v", err)
	}
}

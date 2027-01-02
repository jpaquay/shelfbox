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
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/aiclient"
	"github.com/jpaquay/shelfbox/internal/blob"
	"google.golang.org/genai"
	"google.golang.org/genai/interactions/models/interactions"
)

type roundTripFuncR149 func(*http.Request) (*http.Response, error)

func (fn roundTripFuncR149) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

func makePNGR149(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: uint8((x * 7) % 256), G: uint8((y * 11) % 256), B: 90, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func makeGIFWithFramesR149(t *testing.T, cfgW, cfgH int, frameRects []image.Rectangle) []byte {
	t.Helper()
	pal := color.Palette{color.Black, color.White}
	g := &gif.GIF{
		Config: image.Config{ColorModel: pal, Width: cfgW, Height: cfgH},
	}
	for _, r := range frameRects {
		img := image.NewPaletted(r, pal)
		g.Image = append(g.Image, img)
		g.Delay = append(g.Delay, 0)
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, g); err != nil {
		t.Fatalf("gif.EncodeAll: %v", err)
	}
	return buf.Bytes()
}

type fakeBlobStoreR149 struct {
	exists bool
	putErr error
	puts   atomic.Int32
}

func (f *fakeBlobStoreR149) Put(_ context.Context, _, _ string, _ []byte, _ string) error {
	f.puts.Add(1)
	return f.putErr
}

func (f *fakeBlobStoreR149) Get(_ context.Context, _, _ string) ([]byte, string, error) {
	return nil, "", errors.New("not found")
}

func (f *fakeBlobStoreR149) Delete(_ context.Context, _, _ string) error { return nil }
func (f *fakeBlobStoreR149) Exists(_ context.Context, _, _ string) bool  { return f.exists }
func (f *fakeBlobStoreR149) Close() error                                { return nil }

func TestEnrichCoverGIFBoundsAndSanitizeEdgesR149(t *testing.T) {
	// Small logical screen (8x8) passing validateCoverSrcBounds, then patch frame descriptor width to maxCoverSrcDim+1.
	baseGIF := makeGIFWithFramesR149(t, 8, 8, []image.Rectangle{image.Rect(0, 0, 8, 8)})
	oversizedFrame := append([]byte(nil), baseGIF...)
	sepIdx := bytes.IndexByte(oversizedFrame[13:], 0x2C)
	if sepIdx < 0 {
		t.Fatal("failed to locate GIF image separator")
	}
	wOff := 13 + sepIdx + 5 // separator(1) + left(2) + top(2)
	oversizedFrame[wOff] = byte((maxCoverSrcDim + 1) & 0xFF)
	oversizedFrame[wOff+1] = byte(((maxCoverSrcDim + 1) >> 8) & 0xFF)
	if _, _, _, err := compressAndSanitizeCover(oversizedFrame, ".gif", "image/gif"); err == nil || !strings.Contains(err.Error(), "invalid gif cover image") {
		t.Fatalf("expected invalid gif cover image error on oversized frame, got %v", err)
	}

	// Valid multi-frame GIF whose cumulative frame pixels exceed maxCoverGIFTotalPixels.
	frames := make([]image.Rectangle, 9)
	for i := range frames {
		frames[i] = image.Rect(0, 0, 2000, 1800)
	}
	budgetGIF := makeGIFWithFramesR149(t, 2000, 1800, frames)
	if _, _, _, err := compressAndSanitizeCover(budgetGIF, ".gif", "image/gif"); err == nil || !strings.Contains(err.Error(), "total pixel budget exceeded") {
		t.Fatalf("expected gif total pixel budget error, got %v", err)
	}

	// Corrupt GIF payload failing gif.DecodeAll while passing validateCoverSrcBounds.
	validGIF := baseGIF
	if len(validGIF) > 20 {
		truncated := validGIF[:16]
		if _, _, _, err := compressAndSanitizeCover(truncated, ".gif", "image/gif"); err == nil {
			t.Fatalf("expected error on truncated gif")
		}
	}

	// Valid GIF with 1 frame re-encodes cleanly.
	out, ext, mime, err := compressAndSanitizeCover(validGIF, ".gif", "image/gif")
	if err != nil || ext != ".gif" || mime != "image/gif" || len(out) == 0 {
		t.Fatalf("expected valid gif re-encode, got err=%v ext=%q mime=%q len=%d", err, ext, mime, len(out))
	}

	// Unscaled PNG keeps .png format.
	pngBytes := makePNGR149(t, 40, 60)
	pOut, pExt, pMime, err := compressAndSanitizeCover(pngBytes, ".png", "image/png")
	if err != nil || pExt != ".png" || pMime != "image/png" || len(pOut) == 0 {
		t.Fatalf("expected valid png re-encode, got err=%v ext=%q mime=%q len=%d", err, pExt, pMime, len(pOut))
	}

	// Oversized PNG scales down to <= 480x720 and re-encodes as .jpg.
	bigPNG := makePNGR149(t, 600, 900)
	jOut, jExt, jMime, err := compressAndSanitizeCover(bigPNG, ".png", "image/png")
	if err != nil || jExt != ".jpg" || jMime != "image/jpeg" || len(jOut) == 0 {
		t.Fatalf("expected scaled jpg output, got err=%v ext=%q mime=%q len=%d", err, jExt, jMime, len(jOut))
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(jOut))
	if err != nil || cfg.Width > 480 || cfg.Height > 720 {
		t.Fatalf("expected scaled bounds <=480x720, got %dx%d err=%v", cfg.Width, cfg.Height, err)
	}
}

func TestEnrichDownloadCoverSemCancelAndDestEdgesR149(t *testing.T) {
	pngBytes := makePNGR149(t, 32, 32)
	makeSvc := func(sem chan struct{}, dir string, store blob.Store) *Service {
		return &Service{
			CoversDir:      dir,
			Blobs:          store,
			coverDecodeSem: sem,
			CoverClient: &http.Client{
				Transport: roundTripFuncR149(func(r *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(bytes.NewReader(pngBytes)),
						Header:     make(http.Header),
					}, nil
				}),
			},
		}
	}

	// Saturated semaphore + canceled context returns context.Canceled without touching disk.
	sem := make(chan struct{}, 1)
	sem <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	svcSem := makeSvc(sem, t.TempDir(), nil)
	done := make(chan error, 1)
	go func() {
		_, err := svcSem.DownloadAndCacheCover(ctx, "item-sem", "https://example.com/cover.png")
		done <- err
	}()
	time.Sleep(15 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("DownloadAndCacheCover did not return on cancel")
	}
	<-sem

	// CoversDir pointing to an existing regular file causes MkdirAll failure.
	tmp := t.TempDir()
	blocker := filepath.Join(tmp, "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	if _, err := makeSvc(nil, blocker, nil).DownloadAndCacheCover(context.Background(), "item-1", "https://example.com/c.png"); err == nil {
		t.Fatal("expected MkdirAll error when CoversDir is a regular file")
	}

	// Existing destination directory rejected by os.Lstat regular-file check.
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "item-dir.png"), 0o755); err != nil {
		t.Fatalf("mkdir dest: %v", err)
	}
	if _, err := makeSvc(nil, dir, nil).DownloadAndCacheCover(context.Background(), "item-dir", "https://example.com/c.png"); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Fatalf("expected non-regular destination error, got %v", err)
	}

	// Existing symlink destination rejected by os.Lstat symlink check.
	symTarget := filepath.Join(tmp, "target.png")
	_ = os.WriteFile(symTarget, []byte("target"), 0o600)
	if err := os.Symlink(symTarget, filepath.Join(dir, "item-sym.png")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, err := makeSvc(nil, dir, nil).DownloadAndCacheCover(context.Background(), "item-sym", "https://example.com/c.png"); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Fatalf("expected symlink destination error, got %v", err)
	}

	// Blob store deduplication skips Put when Exists is true; propagates Put error when false.
	existingStore := &fakeBlobStoreR149{exists: true}
	ref, err := makeSvc(nil, "", existingStore).DownloadAndCacheCover(context.Background(), "item-blob", "https://example.com/c.png")
	if err != nil || !strings.HasPrefix(ref, "shared:") || existingStore.puts.Load() != 0 {
		t.Fatalf("expected shared dedup hit without Put, got ref=%q err=%v puts=%d", ref, err, existingStore.puts.Load())
	}
	failingStore := &fakeBlobStoreR149{exists: false, putErr: errors.New("put boom")}
	if _, err := makeSvc(nil, "", failingStore).DownloadAndCacheCover(context.Background(), "item-blob2", "https://example.com/c.png"); err == nil || !strings.Contains(err.Error(), "put boom") {
		t.Fatalf("expected blob Put error, got %v", err)
	}
}

func TestEnrichSSRFClientDialContextEdgesR149(t *testing.T) {
	c := newSSRFSafeClient(2 * time.Second)
	tr, ok := c.Transport.(*http.Transport)
	if !ok || tr.DialContext == nil {
		t.Fatal("expected *http.Transport with DialContext")
	}

	cases := []struct {
		name    string
		addr    string
		wantSub string
	}{
		{"missing port", "example.com", "missing port"},
		{"blocked port", "example.com:8080", "blocked cover port"},
		{"blocked hostname", "localhost:443", "blocked host"},
		{"blocked loopback ipv4", "127.0.0.1:443", "blocked"},
		{"blocked loopback ipv6", "[::1]:443", "blocked"},
		{"blocked unspecified", "0.0.0.0:443", "blocked"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conn, err := tr.DialContext(context.Background(), "tcp", tc.addr)
			if conn != nil {
				_ = conn.Close()
			}
			if err == nil || !strings.Contains(strings.ToLower(err.Error()), tc.wantSub) {
				t.Fatalf("DialContext(%q) err=%v, want substring %q", tc.addr, err, tc.wantSub)
			}
		})
	}

	// Pre-canceled context fails DNS resolution cleanly without dialing.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if conn, err := tr.DialContext(ctx, "tcp", "example.invalid:443"); err == nil {
		if conn != nil {
			_ = conn.Close()
		}
		t.Fatal("expected error with canceled context")
	}
}

func TestEnrichGeminiSummaryClientRaceAndCancelAfterFactoryR149(t *testing.T) {
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	var factoryCalls atomic.Int32

	sharedClient := &genai.Client{}
	g := &GeminiSummaryFallback{
		clientFactory: func(ctx context.Context, _ aiclient.Target) (*genai.Client, error) {
			n := factoryCalls.Add(1)
			entered <- struct{}{}
			if n == 1 {
				<-release
				return sharedClient, nil
			}
			<-release
			return &genai.Client{}, nil
		},
	}

	target := aiclient.ForAPIKey("dummy-summary-key-r149")
	const workers = 2
	results := make([]*genai.Client, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = g.getClientWithContext(context.Background(), target)
		}(i)
	}
	<-entered
	<-entered
	close(release)
	wg.Wait()

	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("unexpected errors: %v, %v", errs[0], errs[1])
	}
	if results[0] == nil || results[0] != results[1] {
		t.Fatalf("expected both concurrent callers to receive identical cached client pointer, got %p vs %p", results[0], results[1])
	}

	// Context canceled inside clientFactory stops FetchSummaryForTarget before Create.
	ctx, cancel := context.WithCancel(context.Background())
	gCancel := &GeminiSummaryFallback{
		clientFactory: func(_ context.Context, _ aiclient.Target) (*genai.Client, error) {
			cancel()
			return genai.NewClient(context.Background(), &genai.ClientConfig{
				APIKey:  "dummy-summary-key-r149",
				Backend: genai.BackendGeminiAPI,
				HTTPClient: &http.Client{
					Transport: roundTripFuncR149(func(r *http.Request) (*http.Response, error) {
						t.Error("unexpected HTTP call after cancel")
						return nil, errors.New("unexpected call")
					}),
				},
			})
		},
	}
	if _, err := gCancel.FetchSummaryForTarget(ctx, SearchQuery{Title: "Dune"}, target, "gemini-4-helium"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled after clientFactory, got %v", err)
	}

	// CountSearchQueries handles usage overflow, nil/negative counts, unknown types, and empty Queries steps.
	gsType := interactions.GroundingToolCountTypeGoogleSearch
	otherType := interactions.GroundingToolCountType("other")
	maxInt := math.MaxInt
	neg := -5
	interaction := &interactions.Interaction{
		Usage: &interactions.Usage{
			GroundingToolCount: []interactions.GroundingToolCount{
				{Type: &gsType, Count: &maxInt},
				{Type: &gsType, Count: &maxInt},
				{Type: &gsType, Count: &neg},
				{Type: &gsType, Count: nil},
				{Type: &otherType, Count: &maxInt},
			},
		},
		Steps: []interactions.Step{
			{Type: interactions.StepTypeGoogleSearchCall, GoogleSearchCallStep: &interactions.GoogleSearchCallStep{}},
			{Type: interactions.StepTypeGoogleSearchCall, GoogleSearchCallStep: &interactions.GoogleSearchCallStep{
				Arguments: interactions.GoogleSearchCallArguments{Queries: []string{"q1", "q2"}},
			}},
		},
	}
	if got := CountSearchQueries(interaction); got != math.MaxInt {
		t.Fatalf("expected saturated MaxInt, got %d", got)
	}
	// Step-only count with empty Queries counting as 1.
	stepOnly := &interactions.Interaction{
		Steps: []interactions.Step{
			{Type: interactions.StepTypeGoogleSearchCall, GoogleSearchCallStep: &interactions.GoogleSearchCallStep{}},
			{Type: interactions.StepTypeGoogleSearchCall, GoogleSearchCallStep: &interactions.GoogleSearchCallStep{
				Arguments: interactions.GoogleSearchCallArguments{Queries: []string{"a", "b"}},
			}},
		},
	}
	if got := CountSearchQueries(stepOnly); got != 3 {
		t.Fatalf("expected 3 queries, got %d", got)
	}
}

func TestEnrichWikipediaCancelAfterFirstCandidateAndSVGFallbackR149(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var summaryCalls atomic.Int32
	client := &WikipediaClient{
		BaseURLTemplate: "https://%s.example.invalid",
		HTTPClient: &http.Client{
			Transport: roundTripFuncR149(func(r *http.Request) (*http.Response, error) {
				if strings.Contains(r.URL.Path, "api.php") {
					body := `["Sample Book",["Sample Book","Second Title"]]`
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(body)),
						Header:     make(http.Header),
					}, nil
				}
				n := summaryCalls.Add(1)
				if n == 1 {
					// Cancel context right after returning the first valid book summary.
					cancel()
					payload := map[string]any{
						"title":       "Sample Book",
						"description": "1965 novel",
						"extract":     "A classic science fiction novel about a desert planet.",
						"originalimage": map[string]any{
							"source": "https://upload.example.invalid/cover.svg",
						},
						"thumbnail": map[string]any{
							"source": "https://upload.example.invalid/cover.jpg",
						},
					}
					raw, _ := json.Marshal(payload)
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(bytes.NewReader(raw)),
						Header:     make(http.Header),
					}, nil
				}
				t.Errorf("second summary should not be fetched after cancel (call %d)", n)
				return nil, fmt.Errorf("unexpected call")
			}),
		},
	}

	cands, err := client.Search(ctx, SearchQuery{Title: "Sample Book", Language: "en"})
	if err != nil {
		t.Fatalf("expected preserved first candidate without error, got %v", err)
	}
	if len(cands) != 1 {
		t.Fatalf("expected 1 candidate, got %d", len(cands))
	}
	if cands[0].CoverURL != "https://upload.example.invalid/cover.jpg" {
		t.Fatalf("expected SVG originalimage fallback to thumbnail jpg, got %q", cands[0].CoverURL)
	}

	// Non-book article omits CoverURL even when originalimage is present.
	nonBook := &WikipediaClient{
		BaseURLTemplate: "https://%s.example.invalid",
		HTTPClient: &http.Client{
			Transport: roundTripFuncR149(func(r *http.Request) (*http.Response, error) {
				if strings.Contains(r.URL.Path, "api.php") {
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(`["City",["City"]]`)),
						Header:     make(http.Header),
					}, nil
				}
				payload := map[string]any{
					"title":       "Sample City",
					"description": "municipality in somewhere",
					"extract":     "A coastal municipality known for its harbor and lighthouse.",
					"originalimage": map[string]any{
						"source": "https://upload.example.invalid/harbor.jpg",
					},
				}
				raw, _ := json.Marshal(payload)
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(bytes.NewReader(raw)),
					Header:     make(http.Header),
				}, nil
			}),
		},
	}
	nbCands, err := nonBook.Search(context.Background(), SearchQuery{Title: "Sample City", Language: "en"})
	if err != nil || len(nbCands) != 1 || nbCands[0].CoverURL != "" {
		t.Fatalf("expected non-book candidate without CoverURL, got cands=%+v err=%v", nbCands, err)
	}
}

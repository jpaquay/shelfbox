package enrich

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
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
	"google.golang.org/genai"
	"google.golang.org/genai/interactions/models/interactions"
)

type stubBlobStoreR152 struct {
	mu     sync.Mutex
	exists bool
	putErr error
	putCnt int
	stored map[string][]byte
}

func (s *stubBlobStoreR152) Put(_ context.Context, kind, filename string, data []byte, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.putCnt++
	if s.putErr != nil {
		return s.putErr
	}
	if s.stored == nil {
		s.stored = make(map[string][]byte)
	}
	cp := make([]byte, len(data))
	copy(cp, data)
	s.stored[kind+"/"+filename] = cp
	return nil
}

func (s *stubBlobStoreR152) Get(_ context.Context, kind, filename string) ([]byte, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.stored[kind+"/"+filename]
	if !ok {
		return nil, "", os.ErrNotExist
	}
	return d, "image/jpeg", nil
}

func (s *stubBlobStoreR152) Exists(_ context.Context, _, _ string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exists
}

func (s *stubBlobStoreR152) Delete(_ context.Context, kind, filename string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.stored, kind+"/"+filename)
	return nil
}

func (s *stubBlobStoreR152) Close() error { return nil }

var _ blob.Store = (*stubBlobStoreR152)(nil)

func makeValidJPEGR152(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: uint8((x * 7) % 256), G: uint8((y * 11) % 256), B: 90, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}

func makeValidPNGR152(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.NRGBA{R: uint8((x * 5) % 256), G: uint8((y * 3) % 256), B: 140, A: 200})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func makeLargeGIFR152(t *testing.T, w, h, frames int) []byte {
	t.Helper()
	palette := color.Palette{color.Black, color.White, color.RGBA{R: 200, G: 50, B: 50, A: 255}}
	g := &gif.GIF{}
	for i := 0; i < frames; i++ {
		pm := image.NewPaletted(image.Rect(0, 0, w, h), palette)
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				pm.SetColorIndex(x, y, uint8((x+y+i)%len(palette)))
			}
		}
		g.Image = append(g.Image, pm)
		g.Delay = append(g.Delay, 10)
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, g); err != nil {
		t.Fatalf("gif.EncodeAll: %v", err)
	}
	if buf.Len() < 2048 {
		// Append harmless trailing junk bytes to exceed 2048 bytes and verify sanitization strips them.
		buf.Write(bytes.Repeat([]byte("X"), 2100-buf.Len()))
	}
	return buf.Bytes()
}

func TestEnrichDownloadCoverBlobsPutErrAndConcurrentR152(t *testing.T) {
	jpgBytes := makeValidJPEGR152(t, 160, 240)
	coverClient := &http.Client{
		Transport: roundTripFuncR152(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(bytes.NewReader(jpgBytes)),
				Request:    req,
			}, nil
		}),
	}

	// Case 1: Blob store Put fails.
	putSentinel := errors.New("blob put failed r152")
	failingBlobs := &stubBlobStoreR152{putErr: putSentinel}
	svc := &Service{
		CoversDir:   t.TempDir(),
		CoverClient: coverClient,
		Blobs:       failingBlobs,
	}
	if _, err := svc.DownloadAndCacheCover(context.Background(), "item-put-err", "https://covers.example.com/a.jpg"); !errors.Is(err, putSentinel) {
		t.Fatalf("expected blob put error %v, got %v", putSentinel, err)
	}

	// Case 2: Concurrent downloads into shared blob store succeed race-free.
	okBlobs := &stubBlobStoreR152{}
	svcOK := &Service{
		CoversDir:   t.TempDir(),
		CoverClient: coverClient,
		Blobs:       okBlobs,
	}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ref, err := svcOK.DownloadAndCacheCover(context.Background(), "item-r152-"+string(rune('a'+idx)), "https://covers.example.com/shared.jpg")
			if err != nil {
				errs <- err
				return
			}
			if !strings.HasPrefix(ref, "shared:") {
				errs <- errors.New("expected shared: prefix, got " + ref)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent DownloadAndCacheCover failed: %v", err)
	}

	// Case 3: CoversDir points to an existing regular file so MkdirAll fails cleanly.
	fileAsDir := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(fileAsDir, []byte("blocker"), 0o644); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	svcFile := &Service{
		CoversDir:   fileAsDir,
		CoverClient: coverClient,
	}
	if _, err := svcFile.DownloadAndCacheCover(context.Background(), "item-dir-err", "https://covers.example.com/b.jpg"); err == nil {
		t.Fatal("expected error when CoversDir is a regular file")
	}

	// Case 4: CoversDir read-only directory (skip if running as root).
	if os.Geteuid() != 0 {
		roDir := filepath.Join(t.TempDir(), "readonly")
		if err := os.Mkdir(roDir, 0o555); err != nil {
			t.Fatalf("mkdir roDir: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(roDir, 0o755) })
		svcRO := &Service{
			CoversDir:   roDir,
			CoverClient: coverClient,
		}
		if _, err := svcRO.DownloadAndCacheCover(context.Background(), "item-ro", "https://covers.example.com/c.jpg"); err == nil {
			t.Fatal("expected error writing to read-only CoversDir")
		}
	}
}

func TestEnrichSSRFClientDialContextAndRedirectR152(t *testing.T) {
	client := newSSRFSafeClient(500 * time.Millisecond)
	tr, ok := client.Transport.(*http.Transport)
	if !ok || tr.DialContext == nil {
		t.Fatal("expected *http.Transport with DialContext")
	}

	dialCases := []struct {
		name string
		addr string
	}{
		{"missing-port", "covers.example.com"},
		{"disallowed-port", "covers.example.com:8443"},
		{"loopback-v4", "127.0.0.1:443"},
		{"loopback-v6", "[::1]:80"},
		{"testnet2", "198.51.100.1:443"},
		{"testnet3", "203.0.113.1:80"},
		{"localhost-dot", "LOCALHOST.:80"},
		{"metadata-host", "Metadata.Google.Internal.:80"},
	}
	for _, tc := range dialCases {
		t.Run(tc.name, func(t *testing.T) {
			conn, err := tr.DialContext(context.Background(), "tcp", tc.addr)
			if conn != nil {
				_ = conn.Close()
			}
			if err == nil {
				t.Fatalf("expected DialContext(%q) to fail", tc.addr)
			}
		})
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if conn, err := tr.DialContext(canceledCtx, "tcp", "unresolved.example.invalid:443"); err == nil {
		if conn != nil {
			_ = conn.Close()
		}
		t.Fatal("expected canceled DialContext to return error")
	}

	// CheckRedirect policy validation.
	if client.CheckRedirect == nil {
		t.Fatal("expected CheckRedirect")
	}
	reqBad := func(raw string) *http.Request {
		r, err := http.NewRequest(http.MethodGet, raw, nil)
		if err != nil {
			t.Fatalf("NewRequest(%q): %v", raw, err)
		}
		return r
	}
	redirectCases := []struct {
		name string
		url  string
		via  []*http.Request
	}{
		{"too-many", "https://example.com/ok.jpg", make([]*http.Request, 4)},
		{"bad-scheme", "ftp://example.com/a.jpg", nil},
		{"bad-port", "https://example.com:8080/a.jpg", nil},
		{"too-long", "https://example.com/" + strings.Repeat("a", maxEnrichURLBytes), nil},
		{"userinfo", "https://user:pass@example.com/a.jpg", nil},
		{"localhost", "http://localhost/a.jpg", nil},
		{"testnet1", "http://192.0.2.1/a.jpg", nil},
	}
	for _, tc := range redirectCases {
		t.Run("redirect-"+tc.name, func(t *testing.T) {
			if err := client.CheckRedirect(reqBad(tc.url), tc.via); err == nil {
				t.Fatalf("expected redirect to %q to be blocked", tc.url)
			}
		})
	}
	if err := client.CheckRedirect(reqBad("https://covers.example.com/valid.jpg"), nil); err != nil {
		t.Fatalf("expected valid redirect to succeed, got %v", err)
	}
}

func TestEnrichCoverSanitizeGIFAndPNGPathsR152(t *testing.T) {
	// Valid multi-frame GIF > 2048 bytes with trailing junk stripped on re-encode.
	rawGIF := makeLargeGIFR152(t, 64, 64, 3)
	outGIF, ext, mimeType, err := compressAndSanitizeCover(rawGIF, ".gif", "image/gif")
	if err != nil {
		t.Fatalf("compressAndSanitizeCover gif failed: %v", err)
	}
	if ext != ".gif" || mimeType != "image/gif" {
		t.Fatalf("unexpected gif output type: %q %q", ext, mimeType)
	}
	if bytes.Contains(outGIF, bytes.Repeat([]byte("X"), 32)) {
		t.Fatal("expected trailing junk bytes to be stripped from re-encoded GIF")
	}

	// Same-size PNG stays PNG.
	smallPNG := makeValidPNGR152(t, 200, 300)
	_, ext, mimeType, err = compressAndSanitizeCover(smallPNG, ".png", "image/png")
	if err != nil || ext != ".png" || mimeType != "image/png" {
		t.Fatalf("expected same-size PNG preserved, got ext=%q mime=%q err=%v", ext, mimeType, err)
	}

	// Oversized PNG is downscaled and re-encoded as JPEG with white background.
	bigPNG := makeValidPNGR152(t, 960, 1440)
	outBig, ext, mimeType, err := compressAndSanitizeCover(bigPNG, ".png", "image/png")
	if err != nil || ext != ".jpg" || mimeType != "image/jpeg" {
		t.Fatalf("expected oversized PNG transcoded to JPEG, got ext=%q mime=%q err=%v", ext, mimeType, err)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(outBig))
	if err != nil {
		t.Fatalf("DecodeConfig transcoded cover: %v", err)
	}
	if cfg.Width > 480 || cfg.Height > 720 {
		t.Fatalf("expected cover <= 480x720, got %dx%d", cfg.Width, cfg.Height)
	}

	// Verify compressCoverIfLarge falls back cleanly on invalid input.
	bad := []byte("not-an-image")
	gotData, gotExt, gotMime := compressCoverIfLarge(bad, ".jpg", "image/jpeg")
	if !bytes.Equal(gotData, bad) || gotExt != ".jpg" || gotMime != "image/jpeg" {
		t.Fatalf("expected compressCoverIfLarge fallback on invalid input")
	}
}

func TestEnrichGeminiSummaryOverflowNilRespAndClientRaceR152(t *testing.T) {
	// Case 1: CountSearchQueries saturates on overflow and counts empty-query steps as 1.
	maxInt := int(^uint(0) >> 1)
	gType := interactions.GroundingToolCountTypeGoogleSearch
	c1 := maxInt - 1
	c2 := 10
	interaction := &interactions.Interaction{
		Usage: &interactions.Usage{
			GroundingToolCount: []interactions.GroundingToolCount{
				{Type: &gType, Count: &c1},
				{Type: &gType, Count: &c2},
			},
		},
		Steps: []interactions.Step{
			{Type: interactions.StepTypeGoogleSearchCall, GoogleSearchCallStep: &interactions.GoogleSearchCallStep{}},
			{Type: interactions.StepTypeGoogleSearchCall, GoogleSearchCallStep: &interactions.GoogleSearchCallStep{}},
		},
	}
	if got := CountSearchQueries(interaction); got != maxInt {
		t.Fatalf("expected saturated MaxInt %d, got %d", maxInt, got)
	}
	if got := CountSearchQueries(nil); got != 0 {
		t.Fatalf("expected 0 for nil interaction, got %d", got)
	}

	// Case 2: FetchSummaryForTarget handles empty/null interaction payload without error.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)

	g := &GeminiSummaryFallback{
		clientFactory: func(ctx context.Context, target aiclient.Target) (*genai.Client, error) {
			return genai.NewClient(ctx, &genai.ClientConfig{
				APIKey:  "dummy-enrich-key-r152",
				Backend: genai.BackendGeminiAPI,
				HTTPOptions: genai.HTTPOptions{
					BaseURL: srv.URL,
				},
			})
		},
	}
	summary, err := g.FetchSummaryForTarget(context.Background(), SearchQuery{
		Title:        "Example Title\x00<script>",
		SeriesName:   "Example Series\n\t",
		VolumeNumber: "3",
		Language:     "fr",
	}, aiclient.ForAPIKey("dummy-enrich-key-r152"), "gemini-2.5-flash")
	if err != nil {
		t.Fatalf("FetchSummaryForTarget: unexpected error %v", err)
	}
	if summary != "" {
		t.Fatalf("expected empty summary for empty interaction response, got %q", summary)
	}

	// Case 3: Concurrent getClientWithContext calls with mixed canceled & active contexts under -race.
	var factoryCalls atomic.Int32
	gRace := &GeminiSummaryFallback{
		clientFactory: func(ctx context.Context, target aiclient.Target) (*genai.Client, error) {
			factoryCalls.Add(1)
			return &genai.Client{}, nil
		},
	}
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ctx := context.Background()
			if idx%3 == 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			tgt := aiclient.ForAPIKey("dummy-race-key-r152")
			if idx%2 == 0 {
				tgt = aiclient.ForVertex("proj-r152", "us-central1")
			}
			_, _ = gRace.getClientWithContext(ctx, tgt)
		}(i)
	}
	wg.Wait()
	if factoryCalls.Load() == 0 {
		t.Fatal("expected at least one client factory call")
	}

	// Case 4: sanitizeSummaryField strips control chars, angle brackets, and caps rune count.
	cleaned := sanitizeSummaryField("  Hello\x00<tag>world\n\t😀😀😀  ", 12)
	if strings.ContainsAny(cleaned, "<>\x00\n\t") {
		t.Fatalf("unexpected unsanitized chars in %q", cleaned)
	}
	if len([]rune(cleaned)) > 12 {
		t.Fatalf("expected <= 12 runes, got %d (%q)", len([]rune(cleaned)), cleaned)
	}
}

func TestEnrichWikipediaDisambiguationAndCancelMidLangR152(t *testing.T) {
	// Case 1: nil receiver and empty search query.
	var nilClient *WikipediaClient
	if res, err := nilClient.Search(context.Background(), SearchQuery{Title: "Dune"}); err != nil || res != nil {
		t.Fatalf("expected nil,nil for nil client, got %v, %v", res, err)
	}

	// Case 2: Cancel context after first language returns empty opensearch results.
	ctx, cancel := context.WithCancel(context.Background())
	var openSearchHits atomic.Int32
	client := &WikipediaClient{
		BaseURLTemplate: "https://%s.example.invalid",
		HTTPClient: &http.Client{
			Transport: roundTripFuncR152(func(req *http.Request) (*http.Response, error) {
				if strings.Contains(req.URL.RawQuery, "action=opensearch") {
					if openSearchHits.Add(1) == 1 {
						cancel()
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader(`["q",[], [], []]`)),
						Request:    req,
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader("")),
					Request:    req,
				}, nil
			}),
		},
	}
	if _, err := client.Search(ctx, SearchQuery{Title: "Example Book", Language: "en"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	// Case 3: Filter disambiguation pages, skip SVG originalimage, fall back to thumbnail.
	client2 := &WikipediaClient{
		BaseURLTemplate: "https://%s.example.invalid",
		HTTPClient: &http.Client{
			Transport: roundTripFuncR152(func(req *http.Request) (*http.Response, error) {
				if strings.Contains(req.URL.RawQuery, "action=opensearch") {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader(`["q",["Disambig_Page","Actual_Book"],[],[]]`)),
						Request:    req,
					}, nil
				}
				var body string
				if strings.Contains(req.URL.Path, "Disambig_Page") {
					body = `{"title":"Disambig","description":"Wikimedia disambiguation page","extract":"Multiple meanings."}`
				} else {
					body = `{"title":"Actual Book","description":"comic book album","extract":"A classic comic book album published in 1975.","originalimage":{"source":"https://upload.wikimedia.org/icon.svg"},"thumbnail":{"source":"https://upload.wikimedia.org/cover.jpg"}}`
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(body)),
					Request:    req,
				}, nil
			}),
		},
	}
	cands, err := client2.Search(context.Background(), SearchQuery{Title: "Actual Book", Language: "en"})
	if err != nil {
		t.Fatalf("WikipediaClient.Search: %v", err)
	}
	if len(cands) != 1 || cands[0].CoverURL != "https://upload.wikimedia.org/cover.jpg" {
		t.Fatalf("unexpected wikipedia candidates: %+v", cands)
	}
}

type roundTripFuncR152 func(*http.Request) (*http.Response, error)

func (f roundTripFuncR152) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

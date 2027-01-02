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
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/aiclient"
	"github.com/jpaquay/shelfbox/internal/blob"
	"github.com/jpaquay/shelfbox/internal/db"
	"google.golang.org/genai/interactions/models/interactions"
)

type roundTripFuncR128 func(*http.Request) (*http.Response, error)

func (fn roundTripFuncR128) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

type failingPutBlobStoreR128 struct {
	blob.Store
	putErr error
}

func (s *failingPutBlobStoreR128) Exists(_ context.Context, _, _ string) bool {
	return false
}

func (s *failingPutBlobStoreR128) Put(_ context.Context, _, _ string, _ []byte, _ string) error {
	return s.putErr
}

func encodeTestPNGR128(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: uint8((x + y) % 256), G: 90, B: 180, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func encodeTestGIFR128(t *testing.T, w, h, frames int) []byte {
	t.Helper()
	pal := color.Palette{color.RGBA{0, 0, 0, 255}, color.RGBA{255, 255, 255, 255}}
	g := &gif.GIF{
		Config: image.Config{ColorModel: pal, Width: w, Height: h},
	}
	for i := 0; i < frames; i++ {
		p := image.NewPaletted(image.Rect(0, 0, w, h), pal)
		p.SetColorIndex(i%w, i%h, 1)
		g.Image = append(g.Image, p)
		g.Delay = append(g.Delay, 10)
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, g); err != nil {
		t.Fatalf("gif.EncodeAll: %v", err)
	}
	return buf.Bytes()
}

func TestEnrichSSRFSafeClientDialAndRedirectEdgesR128(t *testing.T) {
	client := newSSRFSafeClient(2 * time.Second)
	if client == nil || client.Transport == nil || client.CheckRedirect == nil {
		t.Fatalf("expected fully initialized SSRF-safe client")
	}
	tr, ok := client.Transport.(*http.Transport)
	if !ok || tr.DialContext == nil {
		t.Fatalf("expected *http.Transport with custom DialContext")
	}
	if tr.Proxy != nil {
		t.Fatalf("expected Proxy disabled on SSRF-safe transport")
	}

	dialCases := []struct {
		name string
		addr string
	}{
		{name: "missing port", addr: "example.com"},
		{name: "blocked port 22", addr: "example.com:22"},
		{name: "blocked port 8080", addr: "example.com:8080"},
		{name: "blocked localhost", addr: "localhost:443"},
		{name: "blocked loopback ipv4", addr: "127.0.0.1:443"},
		{name: "blocked loopback ipv6", addr: "[::1]:443"},
	}
	for _, tc := range dialCases {
		t.Run("dial_"+tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			conn, err := tr.DialContext(ctx, "tcp", tc.addr)
			if conn != nil {
				_ = conn.Close()
			}
			if err == nil {
				t.Fatalf("expected DialContext to block %q", tc.addr)
			}
		})
	}

	mkReq := func(raw string) *http.Request {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("url.Parse(%q): %v", raw, err)
		}
		return &http.Request{URL: u}
	}

	redirectErrCases := []struct {
		name string
		req  *http.Request
		via  []*http.Request
	}{
		{
			name: "too many redirects",
			req:  mkReq("https://example.com/c.jpg"),
			via:  make([]*http.Request, 4),
		},
		{
			name: "blocked scheme",
			req:  mkReq("ftp://example.com/c.jpg"),
		},
		{
			name: "blocked port",
			req:  mkReq("https://example.com:8443/c.jpg"),
		},
		{
			name: "url too long",
			req:  mkReq("https://example.com/" + strings.Repeat("a", maxEnrichURLBytes+10)),
		},
		{
			name: "userinfo rejected",
			req:  mkReq("https://user:pass@example.com/c.jpg"),
		},
		{
			name: "empty host",
			req:  mkReq("https:///path.jpg"),
		},
		{
			name: "blocked hostname",
			req:  mkReq("https://localhost/c.jpg"),
		},
		{
			name: "blocked loopback ip",
			req:  mkReq("https://127.0.0.1/c.jpg"),
		},
	}
	for _, tc := range redirectErrCases {
		t.Run("redirect_"+tc.name, func(t *testing.T) {
			if err := client.CheckRedirect(tc.req, tc.via); err == nil {
				t.Fatalf("expected redirect error for %s", tc.name)
			}
		})
	}

	if err := client.CheckRedirect(mkReq("https://example.com/cover.jpg"), make([]*http.Request, 3)); err != nil {
		t.Fatalf("expected valid https redirect to pass: %v", err)
	}
}

func TestEnrichDownloadAndCacheCoverEdgesAndRaceR128(t *testing.T) {
	var nilSvc *Service
	if _, err := nilSvc.DownloadAndCacheCover(context.Background(), "id1", "https://example.com/c.jpg"); err == nil {
		t.Fatalf("expected error on nil service")
	}

	validPNG := encodeTestPNGR128(t, 40, 60)
	largePNG := encodeTestPNGR128(t, 600, 900)
	tinyGIF := []byte("GIF89a" + strings.Repeat("\x00", 80))
	manyFrameGIF := encodeTestGIFR128(t, 4, 4, maxCoverGIFFrames+1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status500":
			w.WriteHeader(http.StatusInternalServerError)
		case "/tiny":
			_, _ = w.Write([]byte("short"))
		case "/text":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte(strings.Repeat("not an image ", 10)))
		case "/tinygif":
			_, _ = w.Write(tinyGIF)
		case "/badpng":
			_, _ = w.Write(append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte("x"), 120)...))
		case "/manygif":
			_, _ = w.Write(manyFrameGIF)
		case "/large":
			_, _ = w.Write(largePNG)
		default:
			_, _ = w.Write(validPNG)
		}
	}))
	defer srv.Close()

	coversDir := t.TempDir()
	svc := &Service{
		CoversDir:   coversDir,
		CoverClient: srv.Client(),
	}

	badInputs := []struct {
		name   string
		ctx    context.Context
		itemID string
		rawURL string
	}{
		{name: "empty url", ctx: context.Background(), itemID: "a", rawURL: "   "},
		{name: "control char url", ctx: context.Background(), itemID: "a", rawURL: srv.URL + "/a\nb"},
		{name: "userinfo url", ctx: context.Background(), itemID: "a", rawURL: "http://user:pw@example.com/a.jpg"},
		{name: "blocked host", ctx: context.Background(), itemID: "a", rawURL: "http://localhost/a.jpg"},
		{name: "http 500", ctx: context.Background(), itemID: "a", rawURL: srv.URL + "/status500"},
		{name: "tiny body", ctx: context.Background(), itemID: "a", rawURL: srv.URL + "/tiny"},
		{name: "text body", ctx: context.Background(), itemID: "a", rawURL: srv.URL + "/text"},
		{name: "tiny gif", ctx: context.Background(), itemID: "a", rawURL: srv.URL + "/tinygif"},
		{name: "corrupt png", ctx: context.Background(), itemID: "a", rawURL: srv.URL + "/badpng"},
		{name: "too many gif frames", ctx: context.Background(), itemID: "a", rawURL: srv.URL + "/manygif"},
		{name: "ctrl item id", ctx: context.Background(), itemID: "bad\x01id", rawURL: srv.URL + "/ok"},
		{name: "slash suffix id", ctx: context.Background(), itemID: "bad/", rawURL: srv.URL + "/ok"},
		{name: "dot id", ctx: context.Background(), itemID: "..", rawURL: srv.URL + "/ok"},
	}
	for _, tc := range badInputs {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := svc.DownloadAndCacheCover(tc.ctx, tc.itemID, tc.rawURL); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}

	// Nil context should be treated as context.Background().
	name, err := svc.DownloadAndCacheCover(nil, "nilctx-item", srv.URL+"/ok")
	if err != nil || !strings.HasSuffix(name, ".png") {
		t.Fatalf("expected .png with nil ctx, got %q err=%v", name, err)
	}

	// Oversized PNG should be downscaled and re-encoded as JPEG.
	scaledName, err := svc.DownloadAndCacheCover(context.Background(), "scaled-item", srv.URL+"/large")
	if err != nil || !strings.HasSuffix(scaledName, ".jpg") {
		t.Fatalf("expected downscaled .jpg, got %q err=%v", scaledName, err)
	}

	// Symlink destination must be rejected.
	target := filepath.Join(coversDir, "real.png")
	if err := os.WriteFile(target, validPNG, 0o600); err != nil {
		t.Fatalf("write target: %v", err)
	}
	linkPath := filepath.Join(coversDir, "link-item.png")
	if err := os.Symlink(target, linkPath); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, err := svc.DownloadAndCacheCover(context.Background(), "link-item", srv.URL+"/ok"); err == nil {
		t.Fatalf("expected symlink destination rejection")
	}

	// CoversDir pointing at a regular file fails MkdirAll.
	notDir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notDir, []byte("x"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	badDirSvc := &Service{CoversDir: notDir, CoverClient: srv.Client()}
	if _, err := badDirSvc.DownloadAndCacheCover(context.Background(), "id1", srv.URL+"/ok"); err == nil {
		t.Fatalf("expected error when CoversDir is a file")
	}

	// Empty CoversDir rejected.
	emptyDirSvc := &Service{CoversDir: "  ", CoverClient: srv.Client()}
	if _, err := emptyDirSvc.DownloadAndCacheCover(context.Background(), "id1", srv.URL+"/ok"); err == nil {
		t.Fatalf("expected error when CoversDir is empty")
	}

	// Blob Put error propagated.
	putErr := errors.New("simulated blob write error")
	blobErrSvc := &Service{
		Blobs:       &failingPutBlobStoreR128{putErr: putErr},
		CoverClient: srv.Client(),
	}
	if _, err := blobErrSvc.DownloadAndCacheCover(context.Background(), "id1", srv.URL+"/ok"); !errors.Is(err, putErr) {
		t.Fatalf("expected blob Put error, got %v", err)
	}

	// Concurrent downloads into shared blob store must be race-free and deterministic.
	localBlobs := blob.NewLocalStore(t.TempDir())
	sharedSvc := &Service{
		Blobs:       localBlobs,
		CoverClient: srv.Client(),
	}
	var wg sync.WaitGroup
	results := make([]string, 12)
	errs := make([]error, 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = sharedSvc.DownloadAndCacheCover(context.Background(), "item-concurrent", srv.URL+"/ok")
		}(i)
	}
	wg.Wait()
	for i := range results {
		if errs[i] != nil {
			t.Fatalf("worker %d failed: %v", i, errs[i])
		}
		if !strings.HasPrefix(results[i], "shared:") || results[i] != results[0] {
			t.Fatalf("worker %d unexpected shared path %q (want %q)", i, results[i], results[0])
		}
	}

	// compressAndSanitizeCover rejects corrupt/empty/all-nil GIF inputs directly.
	if _, _, _, err := compressAndSanitizeCover([]byte("bad"), ".jpg", "image/jpeg"); err == nil {
		t.Fatalf("expected compress error for corrupt jpeg")
	}
	if _, _, _, err := compressAndSanitizeCover(encodeTestGIFR128(t, 4, 4, 1), ".gif", "image/gif"); err != nil {
		t.Fatalf("expected valid gif to succeed: %v", err)
	}
}

func TestEnrichVolumeBoundaryAndOverlapEdgesR128(t *testing.T) {
	if score := tokenOverlapScore("", "alpha"); score != 0 {
		t.Fatalf("expected 0 for empty tokenOverlapScore, got %d", score)
	}
	if score := tokenOverlapScore("   ", "alpha"); score != 0 {
		t.Fatalf("expected 0 for whitespace tokenOverlapScore, got %d", score)
	}
	if score := tokenOverlapScore("de la alpha alpha", "alpha beta"); score != 6 {
		// 3 unique tokens ("de","la","alpha"), 1 hit ("alpha" >= 3 chars): (1*20)/3 == 6
		t.Fatalf("expected score 6, got %d", score)
	}

	cases := []struct {
		title string
		vol   string
		want  bool
	}{
		{title: "1 - awakening", vol: "1", want: true},
		{title: "01: pilot", vol: "1", want: true},
		{title: "series 00", vol: "0", want: true},
		{title: "series t01", vol: "1", want: true},
		{title: "series vol12", vol: "12", want: true},
		{title: "series tome3", vol: "3", want: true},
		{title: "series n4", vol: "4", want: true},
		{title: "series no5", vol: "5", want: true},
		{title: "series 1-2", vol: "1", want: false},
		{title: "series 1-2", vol: "2", want: false},
		{title: "series 1 / 2", vol: "1", want: false},
		{title: "series 1 – 2", vol: "2", want: false},
		{title: "series 1 — 2", vol: "2", want: false},
		{title: "series 1 - prologue", vol: "1", want: true},
		{title: "series 1 bis", vol: "1", want: false},
		{title: "series 1-ter", vol: "1", want: false},
		{title: "series 1 quater", vol: "1", want: false},
		{title: "series 1-bismuth", vol: "1", want: true},
		{title: "series 1-2", vol: "1-2", want: true},
		{title: "series 1 bis", vol: "1 bis", want: true},
		{title: "series iv", vol: "iv", want: true},
		{title: "series ivy", vol: "iv", want: false},
		{title: "series 10", vol: "1", want: false},
		{title: "", vol: "1", want: false},
		{title: "series 1", vol: "", want: false},
	}
	for _, tc := range cases {
		if got := titleMatchesVolume(tc.title, tc.vol); got != tc.want {
			t.Errorf("titleMatchesVolume(%q, %q) = %v, want %v", tc.title, tc.vol, got, tc.want)
		}
	}
}

func TestEnrichProviderClientsAndBatchEdgesR128(t *testing.T) {
	// decodeBoundedJSON edge cases.
	if err := decodeBoundedJSON(nil, 64, &struct{}{}); err == nil {
		t.Fatalf("expected error on nil reader")
	}
	if err := decodeBoundedJSON(strings.NewReader("   "), 64, &struct{}{}); err == nil {
		t.Fatalf("expected error on empty json")
	}
	if err := decodeBoundedJSON(strings.NewReader(`{"a":1}{"b":2}`), 64, &map[string]int{}); err == nil {
		t.Fatalf("expected error on trailing json token")
	}
	if err := decodeBoundedJSON(strings.NewReader(`{"a":1} trailing`), 64, &map[string]int{}); err == nil {
		t.Fatalf("expected error on trailing non-json content")
	}
	if err := decodeBoundedJSON(strings.NewReader(`{"a":"`+strings.Repeat("x", 100)+`"}`), 32, &map[string]string{}); err == nil {
		t.Fatalf("expected size limit error")
	}

	// OpenLibrary nil client, ISBN without cover falling through to searchDocs, retryable error precedence, invalid workKey.
	var nilOL *OpenLibraryClient
	if cands, err := nilOL.Search(context.Background(), SearchQuery{Title: "Dune"}); err != nil || len(cands) != 0 {
		t.Fatalf("expected nil,nil from nil OpenLibraryClient, got %v %v", cands, err)
	}
	var workCalls atomic.Int32
	olSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/isbn/9780000000002.json"):
			w.WriteHeader(http.StatusServiceUnavailable)
		case strings.HasPrefix(r.URL.Path, "/isbn/"):
			_, _ = w.Write([]byte(`{"title":"Sample Edition","publishers":["PubA"],"number_of_pages":120,"works":[{"key":"/works/OL123W"}]}`))
		case r.URL.Path == "/search.json":
			if r.URL.Query().Get("q") == "RetryTitle" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte(`{"docs":[{"key":"/works/OL123W","title":"Sample Work","author_name":["Author A"],"cover_i":42,"first_publish_year":2001,"number_of_pages":200,"isbn":["9780131103627"]}]}`))
		case r.URL.Path == "/works/OL123W.json":
			workCalls.Add(1)
			_, _ = w.Write([]byte(`{"description":{"value":"Work synopsis"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer olSrv.Close()

	ol := &OpenLibraryClient{BaseURL: olSrv.URL, CoverBaseURL: olSrv.URL, HTTPClient: olSrv.Client()}
	cands, err := ol.Search(nil, SearchQuery{ISBN: "9780131103627", Title: "Sample Work", Author: "Author A"})
	if err != nil || len(cands) != 1 || cands[0].Summary != "Work synopsis" {
		t.Fatalf("expected 1 ISBN candidate with work synopsis, got %+v err=%v", cands, err)
	}
	searchCands, err := ol.Search(context.Background(), SearchQuery{Title: "Sample Work", Author: "Author A"})
	if err != nil || len(searchCands) != 1 || searchCands[0].CoverURL == "" {
		t.Fatalf("expected 1 searchDocs candidate with cover, got %+v err=%v", searchCands, err)
	}
	if workCalls.Load() < 2 {
		t.Fatalf("expected work description fetches for both ISBN and searchDocs, got %d", workCalls.Load())
	}
	if _, err := ol.Search(context.Background(), SearchQuery{ISBN: "9780000000002", Title: "RetryTitle"}); err == nil {
		t.Fatalf("expected retryable ISBN error to be preserved")
	}
	for _, badKey := range []string{"/books/OL1W", "/works/../etc", "/works/", "/works/a/b", "/works/" + strings.Repeat("x", 130), "/works/a\x01b"} {
		if desc := ol.fetchWorkDescription(context.Background(), olSrv.URL, badKey); desc != "" {
			t.Fatalf("expected empty desc for invalid workKey %q, got %q", badKey, desc)
		}
	}
	if got := extractOLDescription(123); got != "" {
		t.Fatalf("expected empty desc for numeric type, got %q", got)
	}

	// Wikipedia disambiguation, non-book omitting image, SVG skipped, invalid page title.
	wikiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/w/api.php"):
			_, _ = w.Write([]byte(`["q",["Disambig Page","Book Page"]]`))
		case strings.Contains(r.URL.Path, "Disambig_Page"):
			_, _ = w.Write([]byte(`{"title":"Disambig","description":"disambiguation page","extract":"Multiple meanings."}`))
		case strings.Contains(r.URL.Path, "Book_Page"):
			_, _ = w.Write([]byte(`{"title":"Book Page","description":"novel","extract":"A classic science fiction novel.","originalimage":{"source":"https://example.com/icon.svg"},"thumbnail":{"source":"https://example.com/cover.jpg"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer wikiSrv.Close()
	wiki := &WikipediaClient{BaseURLTemplate: wikiSrv.URL + "/%s", HTTPClient: wikiSrv.Client()}
	wcands, err := wiki.Search(context.Background(), SearchQuery{Title: "Book", Language: "en"})
	if err != nil || len(wcands) != 1 || wcands[0].CoverURL != "https://example.com/cover.jpg" {
		t.Fatalf("unexpected wikipedia results: %+v err=%v", wcands, err)
	}
	for _, badTitle := range []string{"", ".", ".."} {
		if _, err := wiki.fetchSummary(context.Background(), wikiSrv.URL, badTitle); err == nil {
			t.Fatalf("expected invalid wikipedia title error for %q", badTitle)
		}
	}

	// GoogleBooks & AppleBooks nil/empty/error edges.
	var nilGB *GoogleBooksClient
	if c, err := nilGB.Search(context.Background(), SearchQuery{Title: "X"}); err != nil || c != nil {
		t.Fatalf("expected nil,nil from nil GoogleBooksClient")
	}
	var nilAB *AppleBooksClient
	if c, err := nilAB.Search(context.Background(), SearchQuery{Title: "X"}); err != nil || c != nil {
		t.Fatalf("expected nil,nil from nil AppleBooksClient")
	}
	errClient := &http.Client{Transport: roundTripFuncR128(func(_ *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusBadGateway, Body: io.NopCloser(strings.NewReader("err"))}, nil
	})}
	gb := &GoogleBooksClient{BaseURL: "https://example.com", HTTPClient: errClient}
	if _, err := gb.Search(nil, SearchQuery{Title: "Dune", Language: "en"}); err == nil {
		t.Fatalf("expected HTTP 502 error from GoogleBooksClient")
	}
	if c, err := gb.Search(context.Background(), SearchQuery{}); err != nil || len(c) != 0 {
		t.Fatalf("expected empty result for empty GoogleBooks query")
	}
	ab := &AppleBooksClient{BaseURL: "https://example.com", HTTPClient: errClient}
	if _, err := ab.Search(nil, SearchQuery{Title: "Dune", Language: "en"}); err == nil {
		t.Fatalf("expected HTTP 502 error from AppleBooksClient")
	}

	// Batch options normalization, enrichBackoff, and BatchSearchMatches.
	norm := (BatchEnrichOptions{
		MaxAttempts: 999,
		BaseDelay:   time.Hour,
		MaxDelay:    time.Millisecond,
		MaxWorkers:  99,
	}).normalized()
	if norm.MaxAttempts != maxEnrichMaxAttempts || norm.BaseDelay != maxEnrichMaxDelay || norm.MaxDelay != norm.BaseDelay || norm.MaxWorkers != maxBatchEnrichWorkers {
		t.Fatalf("unexpected normalized options: %+v", norm)
	}
	if d := enrichBackoff(0, 0, time.Second); d != 0 {
		t.Fatalf("expected 0 backoff for zero baseDelay, got %v", d)
	}
	if d := enrichBackoff(2, 50*time.Millisecond, 10*time.Millisecond); d != 10*time.Millisecond {
		t.Fatalf("expected maxDelay clamp, got %v", d)
	}
	if d := enrichBackoff(50, time.Millisecond, 100*time.Millisecond); d != 100*time.Millisecond {
		t.Fatalf("expected capped exponential backoff, got %v", d)
	}

	var nilSvc *Service
	batchNil := nilSvc.BatchSearchMatches(context.Background(), []SearchQuery{{Title: "A"}}, BatchEnrichOptions{MaxAttempts: 1})
	if batchNil.FailedItems != 1 || batchNil.Results[0].Err == nil {
		t.Fatalf("expected failure for nil service BatchSearchMatches, got %+v", batchNil)
	}

	transientSvc := &Service{
		GoogleBooks: &GoogleBooksClient{BaseURL: "https://example.com", HTTPClient: errClient},
	}
	batchTrans := transientSvc.BatchSearchMatches(context.Background(), []SearchQuery{{Title: "A"}, {Title: "B"}}, BatchEnrichOptions{
		MaxAttempts: 2,
		MaxWorkers:  2,
		BaseDelay:   time.Millisecond,
		MaxDelay:    2 * time.Millisecond,
		Sleep:       func(_ context.Context, _ time.Duration) error { return nil },
	})
	if batchTrans.FailedItems != 2 || !errors.Is(batchTrans.Results[0].Err, ErrTransientEnrich) {
		t.Fatalf("expected ErrTransientEnrich, got %+v", batchTrans.Results[0])
	}

	// GeminiSummaryFallback guards and CountSearchQueries.
	var nilGS *GeminiSummaryFallback
	if s, err := nilGS.FetchSummary(context.Background(), SearchQuery{Title: "X"}, "", ""); err != nil || s != "" {
		t.Fatalf("expected empty result on nil GeminiSummaryFallback")
	}
	if s, err := nilGS.fetchSummaryWithServer(context.Background(), SearchQuery{Title: "X"}, "", "", aiclient.Target{}); err != nil || s != "" {
		t.Fatalf("expected empty result on nil fetchSummaryWithServer")
	}
	gs := &GeminiSummaryFallback{}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := gs.FetchSummaryForTarget(canceledCtx, SearchQuery{Title: "X"}, aiclient.ForAPIKey("dummy-key-value"), ""); err == nil {
		t.Fatalf("expected canceled ctx error")
	}
	if got := CountSearchQueries(nil); got != 0 {
		t.Fatalf("expected 0 queries for nil interaction, got %d", got)
	}
	gtType := interactions.GroundingToolCountTypeGoogleSearch
	cnt := 3
	inter := &interactions.Interaction{
		Usage: &interactions.Usage{
			GroundingToolCount: []interactions.GroundingToolCount{{Type: &gtType, Count: &cnt}},
		},
		Steps: []interactions.Step{
			{Type: interactions.StepTypeGoogleSearchCall, GoogleSearchCallStep: &interactions.GoogleSearchCallStep{}},
		},
	}
	if got := CountSearchQueries(inter); got != 3 {
		t.Fatalf("expected 3 (max of usage vs steps), got %d", got)
	}

	// Enqueue trims itemID and handles nil/empty/full queue safely under -race.
	qSvc := &Service{
		queue:  make(chan enrichJob, 2),
		stopCh: make(chan struct{}),
	}
	var qwg sync.WaitGroup
	for i := 0; i < 8; i++ {
		qwg.Add(1)
		go func(idx int) {
			defer qwg.Done()
			qSvc.Enqueue(nil, "  item-trimmed  ")
			qSvc.Enqueue(context.Background(), "   ")
		}(i)
	}
	qwg.Wait()
	if len(qSvc.queue) != 2 {
		t.Fatalf("expected 2 queued items, got %d", len(qSvc.queue))
	}
	job := <-qSvc.queue
	if job.ItemID != "item-trimmed" {
		t.Fatalf("expected trimmed itemID, got %q", job.ItemID)
	}
	if qSvc.DroppedJobs() == 0 {
		t.Fatalf("expected dropped jobs when queue capacity exceeded")
	}

	// NewServiceWithTarget initializes defaults cleanly and EnrichItem handles missing cover file.
	store, err := db.Open(context.Background(), filepath.Join(t.TempDir(), "r128.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()
	fullSvc := NewServiceWithTarget(store, t.TempDir(), aiclient.Target{}, "")
	if fullSvc.GeminiSummary == nil || fullSvc.CoverClient == nil {
		t.Fatalf("expected NewServiceWithTarget to initialize clients")
	}
	if err := fullSvc.EnrichItem(context.Background(), "missing-id"); err == nil {
		t.Fatalf("expected error for missing item")
	}
	var nilEnrich *Service
	if err := nilEnrich.EnrichItem(context.Background(), "x"); err == nil {
		t.Fatalf("expected error on nil service EnrichItem")
	}
	// Verify searchMatchesWithStatus on canceled context returns cleanly.
	if cands, trans := fullSvc.searchMatchesWithStatus(canceledCtx, SearchQuery{Title: "Dune"}); len(cands) != 0 || trans {
		t.Fatalf("expected empty/non-transient on canceled ctx")
	}
}

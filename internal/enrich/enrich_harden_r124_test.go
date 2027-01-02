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
	"github.com/jpaquay/shelfbox/internal/auth"
	"github.com/jpaquay/shelfbox/internal/blob"
	"github.com/jpaquay/shelfbox/internal/db"
	"google.golang.org/genai"
)

type roundTripFuncR124 func(*http.Request) (*http.Response, error)

func (fn roundTripFuncR124) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

type cacheInterceptStoreR124 struct {
	db.Store
	mu          sync.Mutex
	cache       map[string]db.CatalogCacheEntry
	putCount    int
	failGetItem bool
	nilGetItem  bool
}

func (s *cacheInterceptStoreR124) GetItem(ctx context.Context, id string) (*db.Item, error) {
	if s.failGetItem {
		return nil, errors.New("simulated store get error")
	}
	if s.nilGetItem {
		return nil, nil
	}
	return s.Store.GetItem(ctx, id)
}

func (s *cacheInterceptStoreR124) GetCatalogCache(_ context.Context, isbn13, lang string) (*db.CatalogCacheEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cache == nil {
		return nil, nil
	}
	e, ok := s.cache[isbn13+"|"+strings.ToLower(strings.TrimSpace(lang))]
	if !ok {
		return nil, nil
	}
	cp := e
	return &cp, nil
}

func (s *cacheInterceptStoreR124) PutCatalogCache(_ context.Context, entry db.CatalogCacheEntry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cache == nil {
		s.cache = make(map[string]db.CatalogCacheEntry)
	}
	s.cache[entry.ISBN13+"|"+strings.ToLower(strings.TrimSpace(entry.Language))] = entry
	s.putCount++
	return nil
}

func makePNGR124(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: uint8((x * 5) % 256), G: uint8((y * 9) % 256), B: 180, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func makeAnimatedGIFR124(t *testing.T, w, h, frames int) []byte {
	t.Helper()
	pal := color.Palette{color.Black, color.White, color.RGBA{R: 200, G: 40, B: 60, A: 255}}
	g := &gif.GIF{}
	for f := 0; f < frames; f++ {
		img := image.NewPaletted(image.Rect(0, 0, w, h), pal)
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				img.SetColorIndex(x, y, uint8((x+y+f)%len(pal)))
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

func TestEnrichDecodeBoundedJSONEdgesR124(t *testing.T) {
	t.Parallel()

	var dst map[string]any
	if err := decodeBoundedJSON(nil, 128, &dst); err == nil {
		t.Fatal("expected error for nil reader")
	}
	if err := decodeBoundedJSON(strings.NewReader(`{"ok":true}`), 0, &dst); err != nil {
		t.Fatalf("expected default limit to accept small JSON, got %v", err)
	}
	exact := `{"k":"v"}`
	if err := decodeBoundedJSON(strings.NewReader(exact), int64(len(exact)), &dst); err != nil {
		t.Fatalf("expected exact-limit JSON to succeed, got %v", err)
	}
	if err := decodeBoundedJSON(strings.NewReader(exact), int64(len(exact)-1), &dst); err == nil {
		t.Fatal("expected limit+1 rejection")
	}
	if err := decodeBoundedJSON(strings.NewReader("   \n\t  "), 64, &dst); err == nil {
		t.Fatal("expected empty JSON error")
	}
	if err := decodeBoundedJSON(strings.NewReader(`{"a":1} {"b":2}`), 64, &dst); err == nil {
		t.Fatal("expected trailing JSON object rejection")
	}
	if err := decodeBoundedJSON(strings.NewReader(`{"a":1} trailing`), 64, &dst); err == nil {
		t.Fatal("expected trailing non-JSON rejection")
	}
	if err := decodeBoundedJSON(strings.NewReader(`{bad`), 64, &dst); err == nil {
		t.Fatal("expected malformed JSON error")
	}
}

func TestEnrichServiceEnrichItemCacheAndFallbackR124(t *testing.T) {
	ctx := db.WithUserID(context.Background(), db.DefaultUserID)
	baseStore, err := db.Open(ctx, filepath.Join(t.TempDir(), "enrich_r124.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer baseStore.Close()

	store := &cacheInterceptStoreR124{Store: baseStore}
	blobStore := blob.NewLocalStore(t.TempDir())
	coversDir := t.TempDir()
	pngBytes := makePNGR124(t, 40, 60)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/cover-ok.png"):
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBytes)
		case strings.HasPrefix(r.URL.Path, "/cover-503.png"):
			w.WriteHeader(http.StatusServiceUnavailable)
		case strings.HasPrefix(r.URL.Path, "/books/v1/volumes"):
			q := r.URL.Query().Get("q")
			if strings.Contains(q, "TransientOnly") {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			if strings.Contains(q, "MissOnly") || strings.Contains(q, "SummaryOnly") {
				_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []any{
					map[string]any{
						"volumeInfo": map[string]any{
							"title":         "Authoritative Volume",
							"authors":       []string{"Author A"},
							"publisher":     "Press Alpha",
							"publishedDate": "2020",
							"pageCount":     144,
							"language":      "en",
							"description":   "Public catalog description for volume testing.",
							"industryIdentifiers": []any{
								map[string]string{"type": "ISBN_13", "identifier": "9780306406157"},
							},
						},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	svc := &Service{
		Store:       store,
		Blobs:       blobStore,
		CoversDir:   coversDir,
		GoogleBooks: &GoogleBooksClient{BaseURL: srv.URL, HTTPClient: srv.Client()},
		OpenLibrary: &OpenLibraryClient{BaseURL: srv.URL, CoverBaseURL: srv.URL, HTTPClient: srv.Client()},
		AppleBooks:  &AppleBooksClient{BaseURL: srv.URL, HTTPClient: srv.Client()},
		Wikipedia:   &WikipediaClient{BaseURLTemplate: srv.URL + "/%s", HTTPClient: srv.Client()},
		CoverClient: srv.Client(),
	}

	// Nil / canceled / missing-item guards.
	var nilSvc *Service
	if err := nilSvc.EnrichItem(ctx, "x"); err == nil {
		t.Fatal("expected nil service error")
	}
	if err := (&Service{}).EnrichItem(ctx, "x"); err == nil {
		t.Fatal("expected nil store error")
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := svc.EnrichItem(canceledCtx, "x"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	store.nilGetItem = true
	if err := svc.EnrichItem(ctx, "missing"); err == nil {
		t.Fatal("expected item not found error")
	}
	store.nilGetItem = false

	// Seed shared cover blob and catalog_cache entry.
	sharedName := "r124shared.png"
	if err := blobStore.Put(ctx, blob.KindSharedCovers, sharedName, pngBytes, "image/png"); err != nil {
		t.Fatalf("blobStore.Put: %v", err)
	}
	year := 2019
	pages := 200
	store.cache = map[string]db.CatalogCacheEntry{
		"9780306406157|en": {
			ISBN13:         "9780306406157",
			Language:       "en",
			CoverPath:      "shared:" + sharedName,
			CoverSourceURL: "https://example.org/shared.png",
			Summary:        "Cached synopsis from catalog.",
			Publisher:      "Cached Press",
			PublishedYear:  &year,
			PageCount:      &pages,
		},
	}

	itCached, err := baseStore.CreateItem(ctx, db.ItemInput{
		Title:    "Cached Hit Book",
		ISBN13:   "9780306406157",
		Language: "en",
	})
	if err != nil {
		t.Fatalf("CreateItem cached: %v", err)
	}
	if err := svc.EnrichItem(ctx, itCached.ID); err != nil {
		t.Fatalf("EnrichItem cached: %v", err)
	}
	gotCached, _ := baseStore.GetItem(ctx, itCached.ID)
	if gotCached.CoverPath != "shared:"+sharedName || gotCached.Summary != "Cached synopsis from catalog." || gotCached.Publisher != "Cached Press" {
		t.Fatalf("unexpected cached item enrichment: %+v", gotCached)
	}

	// Local CoversDir file < 60 bytes forces re-download when Blobs is nil.
	localSvc := &Service{
		Store:       store,
		CoversDir:   coversDir,
		GoogleBooks: svc.GoogleBooks,
		OpenLibrary: svc.OpenLibrary,
		AppleBooks:  svc.AppleBooks,
		Wikipedia:   svc.Wikipedia,
		CoverClient: srv.Client(),
	}
	itTiny, err := baseStore.CreateItem(ctx, db.ItemInput{
		Title:          "Authoritative Volume",
		Language:       "en",
		CoverSourceURL: srv.URL + "/cover-ok.png",
	})
	if err != nil {
		t.Fatalf("CreateItem tiny: %v", err)
	}
	tinyFile := filepath.Join(coversDir, itTiny.ID+".png")
	if err := os.WriteFile(tinyFile, []byte("tiny"), 0o644); err != nil {
		t.Fatalf("WriteFile tiny: %v", err)
	}
	if err := baseStore.SetItemCover(ctx, itTiny.ID, itTiny.ID+".png", srv.URL+"/cover-ok.png"); err != nil {
		t.Fatalf("SetItemCover: %v", err)
	}
	if err := localSvc.EnrichItem(ctx, itTiny.ID); err != nil {
		t.Fatalf("EnrichItem tiny local cover: %v", err)
	}
	gotTiny, _ := baseStore.GetItem(ctx, itTiny.ID)
	if gotTiny.EnrichStatus != "enriched" || gotTiny.Summary == "" {
		t.Fatalf("expected enriched item after tiny local cover replacement, got %+v", gotTiny)
	}

	// Retryable transient error -> status "pending".
	itTrans, _ := baseStore.CreateItem(ctx, db.ItemInput{
		Title:          "TransientOnly",
		Language:       "en",
		CoverSourceURL: srv.URL + "/cover-503.png",
	})
	if err := svc.EnrichItem(ctx, itTrans.ID); err != nil {
		t.Fatalf("EnrichItem transient: %v", err)
	}
	gotTrans, _ := baseStore.GetItem(ctx, itTrans.ID)
	if gotTrans.EnrichStatus != "pending" {
		t.Fatalf("expected pending status on transient error, got %q (%q)", gotTrans.EnrichStatus, gotTrans.EnrichError)
	}

	// Permanent miss -> status "failed".
	itMiss, _ := baseStore.CreateItem(ctx, db.ItemInput{
		Title:    "MissOnly",
		Language: "en",
	})
	if err := svc.EnrichItem(ctx, itMiss.ID); err != nil {
		t.Fatalf("EnrichItem miss: %v", err)
	}
	gotMiss, _ := baseStore.GetItem(ctx, itMiss.ID)
	if gotMiss.EnrichStatus != "failed" {
		t.Fatalf("expected failed status on miss, got %q", gotMiss.EnrichStatus)
	}

	// Gemini summary fallback via ResolveGeminiTarget does NOT poison catalog_cache.
	store.mu.Lock()
	putsBefore := store.putCount
	store.mu.Unlock()
	fb := &GeminiSummaryFallback{
		clientFactory: func(_ context.Context, _ aiclient.Target) (*genai.Client, error) {
			return nil, errors.New("http 429 rate limited")
		},
	}
	svcGem := &Service{
		Store:         store,
		Blobs:         blobStore,
		CoversDir:     coversDir,
		GoogleBooks:   svc.GoogleBooks,
		OpenLibrary:   svc.OpenLibrary,
		AppleBooks:    svc.AppleBooks,
		Wikipedia:     svc.Wikipedia,
		CoverClient:   srv.Client(),
		GeminiSummary: fb,
		ResolveGeminiTarget: func(context.Context) (aiclient.Target, string) {
			return aiclient.ForAPIKey("dummy-key-r124"), "dummy-model"
		},
	}
	itGem, _ := baseStore.CreateItem(ctx, db.ItemInput{Title: "SummaryOnly", Language: "en"})
	if err := svcGem.EnrichItem(ctx, itGem.ID); err != nil {
		t.Fatalf("EnrichItem gemini retryable: %v", err)
	}
	gotGem, _ := baseStore.GetItem(ctx, itGem.ID)
	if gotGem.EnrichStatus != "pending" {
		t.Fatalf("expected pending status on retryable gemini error, got %q", gotGem.EnrichStatus)
	}
	store.mu.Lock()
	putsAfter := store.putCount
	store.mu.Unlock()
	if putsAfter != putsBefore {
		t.Fatalf("expected no catalog_cache write from gemini fallback, puts went %d -> %d", putsBefore, putsAfter)
	}

	// ReserveDailyBulk edge cases + concurrent race.
	if got := nilSvc.ReserveDailyBulk(10, 2); got != 0 {
		t.Fatalf("nil ReserveDailyBulk = %d, want 0", got)
	}
	if got := svc.ReserveDailyBulk(0, 3); got != 0 {
		t.Fatalf("cap=0 ReserveDailyBulk = %d, want 0", got)
	}
	if got := svc.ReserveDailyBulk(-1, 5); got != 5 {
		t.Fatalf("cap<0 ReserveDailyBulk = %d, want 5", got)
	}
	if got := svc.ReserveDailyBulk(5, 0); got != 0 {
		t.Fatalf("requested=0 ReserveDailyBulk = %d, want 0", got)
	}
	capSvc := &Service{}
	var total atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			total.Add(int64(capSvc.ReserveDailyBulk(7, 2)))
		}()
	}
	wg.Wait()
	if total.Load() != 7 {
		t.Fatalf("concurrent ReserveDailyBulk reserved %d, want exactly 7", total.Load())
	}
	capSvc.dailyReset = time.Now().Add(-time.Minute)
	if got := capSvc.ReserveDailyBulk(7, 3); got != 3 {
		t.Fatalf("ReserveDailyBulk after window reset = %d, want 3", got)
	}
}

func TestEnrichWorkerLifecycleAndQueueRaceR124(t *testing.T) {
	t.Parallel()

	var nilSvc *Service
	nilSvc.Start(nil)
	nilSvc.Stop()
	nilSvc.Enqueue(nil, "item-1")

	svc := &Service{
		queue:  make(chan enrichJob, 2),
		stopCh: make(chan struct{}),
	}
	svc.Start(nil)

	ctx := db.WithUserID(auth.WithUser(context.Background(), &auth.User{UID: "u-r124"}), "u-r124")
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			svc.Enqueue(ctx, fmt.Sprintf("item-%d", n))
			svc.Enqueue(context.Background(), "   ")
		}(i)
	}
	wg.Wait()

	// Concurrent idempotent Stop and Start-after-Stop must be race-free.
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			svc.Stop()
		}()
	}
	wg.Wait()
	svc.Start(context.Background())
}

func TestEnrichOpenLibraryWikipediaAndGIFCoverEdgesR124(t *testing.T) {
	t.Parallel()

	olClient := &OpenLibraryClient{
		BaseURL:      "https://ol.example.invalid",
		CoverBaseURL: "https://covers.example.invalid",
		HTTPClient: &http.Client{
			Transport: roundTripFuncR124(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.URL.Path == "/isbn/9780306406157.json":
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(`{"title":"ISBN Title","publishers":["Pub"],"number_of_pages":120,"publish_date":"May 2001","works":[{"key":"/works/OL1W"}]}`)),
					}, nil
				case r.URL.Path == "/works/OL1W.json":
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(`{"description":{"value":"Work description text."}}`)),
					}, nil
				case r.URL.Path == "/isbn/9780140449136.json":
					return &http.Response{
						StatusCode: http.StatusServiceUnavailable,
						Body:       io.NopCloser(strings.NewReader("busy")),
					}, nil
				case r.URL.Path == "/search.json":
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(`{"docs":[]}`)),
					}, nil
				default:
					return &http.Response{
						StatusCode: http.StatusNotFound,
						Body:       io.NopCloser(strings.NewReader("not found")),
					}, nil
				}
			}),
		},
	}

	cands, err := olClient.Search(nil, SearchQuery{ISBN: "9780306406157", Title: "ISBN Title"})
	if err != nil || len(cands) == 0 || cands[0].Summary != "Work description text." {
		t.Fatalf("expected ISBN candidate with work description, got (%+v, %v)", cands, err)
	}
	if _, err := olClient.Search(context.Background(), SearchQuery{ISBN: "9780140449136", Title: "Fallback"}); err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("expected retryable isbnErr 503 preserved, got %v", err)
	}
	for _, badKey := range []string{"", "/authors/1", "/works/../x", "/works/bad%20id", "/works/bad\x01id", "/works/" + strings.Repeat("a", 130)} {
		if got := olClient.fetchWorkDescription(context.Background(), "https://ol.example.invalid", badKey); got != "" {
			t.Fatalf("expected empty description for bad work key %q, got %q", badKey, got)
		}
	}

	wikiClient := &WikipediaClient{
		BaseURLTemplate: "https://%s.wiki.example.invalid",
		HTTPClient: &http.Client{
			Transport: roundTripFuncR124(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.URL.Path == "/w/api.php":
					if strings.HasPrefix(r.URL.Host, "fr.") {
						return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`["q",["Disambig Page","Target Comic"]]`))}, nil
					}
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`["q"]`))}, nil
				case r.URL.Path == "/api/rest_v1/page/summary/Disambig_Page":
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(`{"title":"Disambig","description":"page d'homonymie","extract":"Choose one."}`)),
					}, nil
				case r.URL.Path == "/api/rest_v1/page/summary/Target_Comic":
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(`{"title":"Target Comic","description":"comic book series","extract":"A classic comic album.","originalimage":{"source":"https://img.example.org/cover.svg"},"thumbnail":{"source":"https://img.example.org/thumb.jpg"}}`)),
					}, nil
				default:
					return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("missing"))}, nil
				}
			}),
		},
	}
	wCands, err := wikiClient.Search(nil, SearchQuery{Title: "Target Comic", Language: "fr"})
	if err != nil || len(wCands) != 1 || wCands[0].CoverURL != "https://img.example.org/thumb.jpg" {
		t.Fatalf("expected wikipedia fallback from SVG originalimage to JPG thumbnail, got (%+v, %v)", wCands, err)
	}
	if _, err := wikiClient.fetchSummary(context.Background(), "https://en.wiki.example.invalid", ".."); err == nil {
		t.Fatal("expected error for .. wikipedia title")
	}
	if titles, err := wikiClient.openSearch(context.Background(), "https://en.wiki.example.invalid", "q"); err != nil || len(titles) != 0 {
		t.Fatalf("expected nil,nil for short opensearch array, got (%v, %v)", titles, err)
	}

	// GIF & large PNG sanitization paths.
	animGIF := makeAnimatedGIFR124(t, 32, 32, 2)
	outGIF, outExt, outMime, err := compressAndSanitizeCover(animGIF, ".gif", "image/gif")
	if err != nil || outExt != ".gif" || outMime != "image/gif" || len(outGIF) == 0 {
		t.Fatalf("expected valid animated GIF re-encode, got (len=%d, %q, %q, %v)", len(outGIF), outExt, outMime, err)
	}
	largePNG := makePNGR124(t, 960, 1200)
	outJPG, jpgExt, jpgMime, err := compressAndSanitizeCover(largePNG, ".png", "image/png")
	if err != nil || jpgExt != ".jpg" || jpgMime != "image/jpeg" || len(outJPG) == 0 {
		t.Fatalf("expected large PNG downscaled to JPEG, got (len=%d, %q, %q, %v)", len(outJPG), jpgExt, jpgMime, err)
	}
	if err := validateCoverSrcBounds([]byte("corrupt")); err == nil {
		t.Fatal("expected corrupt image header error")
	}

	// Volume boundary checks including ranges, qualifiers, and compound volumes.
	cases := []struct {
		title string
		vol   string
		want  bool
	}{
		{"series 1 - title", "1", true},
		{"series 1-2", "1", false},
		{"series 1 – 2", "2", false},
		{"series 1 bis", "1", false},
		{"series 1-ter", "1", false},
		{"series vol02", "2", true},
		{"series t1", "1", true},
		{"series 1-2", "1-2", true},
		{"series hs1", "hs1", true},
		{"series iv", "iv", true},
		{"series 10", "1", false},
		{"", "1", false},
	}
	for _, tc := range cases {
		if got := titleMatchesVolume(tc.title, tc.vol); got != tc.want {
			t.Errorf("titleMatchesVolume(%q, %q) = %v, want %v", tc.title, tc.vol, got, tc.want)
		}
	}
}

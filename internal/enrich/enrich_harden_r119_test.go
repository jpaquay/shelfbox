package enrich

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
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
	"github.com/jpaquay/shelfbox/internal/config"
	"google.golang.org/genai"
	"google.golang.org/genai/interactions/models/interactions"
)

type roundTripFuncR119 func(*http.Request) (*http.Response, error)

func (fn roundTripFuncR119) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

func makeTestPNGR119(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: uint8((x * 7) % 256), G: uint8((y * 11) % 256), B: 140, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func TestGeminiSummaryFallbackTargetsAndSearchQueriesR119(t *testing.T) {
	t.Parallel()

	var nilFallback *GeminiSummaryFallback
	if got := nilFallback.SearchQueriesUsed(); got != 0 {
		t.Fatalf("nil SearchQueriesUsed = %d, want 0", got)
	}
	if _, ok := nilFallback.resolveTarget("dummy-key-r119"); ok {
		t.Fatal("expected nil resolveTarget to return false")
	}
	if _, ok := nilFallback.resolveTargetWithFallback("dummy-key-r119", aiclient.ForAPIKey("dummy-srv-r119")); ok {
		t.Fatal("expected nil resolveTargetWithFallback to return false")
	}
	if s, err := nilFallback.FetchSummary(context.Background(), SearchQuery{Title: "Book"}, "", ""); err != nil || s != "" {
		t.Fatalf("nil FetchSummary = (%q, %v), want (\"\", nil)", s, err)
	}
	if s, err := nilFallback.fetchSummaryWithServer(context.Background(), SearchQuery{Title: "Book"}, "", "", aiclient.Target{}); err != nil || s != "" {
		t.Fatalf("nil fetchSummaryWithServer = (%q, %v), want (\"\", nil)", s, err)
	}
	if s, err := nilFallback.FetchSummaryForTarget(context.Background(), SearchQuery{Title: "Book"}, aiclient.ForAPIKey("dummy-key-r119"), ""); err != nil || s != "" {
		t.Fatalf("nil FetchSummaryForTarget = (%q, %v), want (\"\", nil)", s, err)
	}

	// Target precedence: explicit key, ServerTarget, serverFallback, DefaultAPIKey, none.
	emptyFB := &GeminiSummaryFallback{}
	if _, ok := emptyFB.resolveTarget(""); ok {
		t.Fatal("expected unconfigured fallback to return false")
	}
	srvFallback := aiclient.ForAPIKey("dummy-fallback-r119")
	if tgt, ok := emptyFB.resolveTargetWithFallback("", srvFallback); !ok || tgt.APIKey != "dummy-fallback-r119" {
		t.Fatalf("expected serverFallback target, got (%+v, %v)", tgt, ok)
	}
	keyFB := &GeminiSummaryFallback{DefaultAPIKey: "dummy-default-r119"}
	if tgt, ok := keyFB.resolveTarget(""); !ok || tgt.APIKey != "dummy-default-r119" {
		t.Fatalf("expected DefaultAPIKey target, got (%+v, %v)", tgt, ok)
	}
	if tgt, ok := keyFB.resolveTarget("dummy-override-r119"); !ok || tgt.APIKey != "dummy-override-r119" {
		t.Fatalf("expected override key target, got (%+v, %v)", tgt, ok)
	}

	// resolveSummaryThinkingLevel branches including Gemini 4 Neon minimum upgrade.
	if got := resolveSummaryThinkingLevel("minimal", config.ModelGemini4Neon); got != interactions.ThinkingLevelLow {
		t.Fatalf("Neon minimal override = %q, want low", got)
	}
	if got := resolveSummaryThinkingLevel("high", config.ModelGemini35FlashLite); got != interactions.ThinkingLevelHigh {
		t.Fatalf("high override = %q, want high", got)
	}
	if got := resolveSummaryThinkingLevel("medium", config.ModelGemini4Helium); got != interactions.ThinkingLevelMedium {
		t.Fatalf("medium override = %q, want medium", got)
	}
	if got := resolveSummaryThinkingLevel("low", config.ModelGemini35FlashLite); got != interactions.ThinkingLevelLow {
		t.Fatalf("low override = %q, want low", got)
	}
	if got := resolveSummaryThinkingLevel("", config.ModelGemini35FlashLite); got != interactions.ThinkingLevelMinimal {
		t.Fatalf("flash-lite default = %q, want minimal", got)
	}

	// sanitizeSummaryField strips controls, angle brackets, collapses whitespace, truncates by runes.
	sanitized := sanitizeSummaryField("  Hello\x00<script>\tWorld\x7f  ééééé ", 18)
	if strings.ContainsAny(sanitized, "<>\x00\x7f\t") {
		t.Fatalf("sanitizeSummaryField leaked forbidden chars: %q", sanitized)
	}
	if len([]rune(sanitized)) > 18 {
		t.Fatalf("sanitizeSummaryField exceeded rune limit: %q", sanitized)
	}

	// Offline Interactions server for FetchSummary / fetchSummaryWithServer / SearchQueriesUsed.
	var reqCount atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := reqCount.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{
			"id": "int-r119-%d",
			"status": "completed",
			"usage": {"grounding_tool_count": [{"type": "google_search", "count": 2}]},
			"steps": [{"type": "model_output", "content": [{"type": "text", "text": "Concise offline synopsis."}]}]
		}`, n)
	}))
	defer srv.Close()

	var factoryCalls atomic.Int64
	fb := &GeminiSummaryFallback{
		DefaultAPIKey:         "dummy-default-r119",
		EnableSearchGrounding: true,
		clientFactory: func(ctx context.Context, target aiclient.Target) (*genai.Client, error) {
			factoryCalls.Add(1)
			return genai.NewClient(ctx, &genai.ClientConfig{
				Backend: genai.BackendGeminiAPI,
				APIKey:  target.APIKey,
				HTTPOptions: genai.HTTPOptions{
					BaseURL: srv.URL,
				},
			})
		},
	}

	// Canceled context must fail before invoking factory.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := fb.getClientWithContext(canceledCtx, aiclient.ForAPIKey("dummy-cancel-r119")); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from getClientWithContext, got %v", err)
	}
	if _, err := fb.FetchSummary(canceledCtx, SearchQuery{Title: "Book"}, "", ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from FetchSummary, got %v", err)
	}
	if factoryCalls.Load() != 0 {
		t.Fatalf("expected 0 factory calls on canceled context, got %d", factoryCalls.Load())
	}

	// Concurrent FetchSummary and fetchSummaryWithServer race on client cache and atomic counter.
	const workers = 16
	var wg sync.WaitGroup
	errCh := make(chan error, workers*2)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			q := SearchQuery{
				Title:    fmt.Sprintf("Title %d", id),
				Author:   "Author",
				Language: []string{"en", "fr", "nl", "de"}[id%4],
			}
			var (
				got string
				err error
			)
			if id%2 == 0 {
				got, err = fb.FetchSummary(context.Background(), q, "", "")
			} else {
				got, err = fb.fetchSummaryWithServer(context.Background(), q, "", "", aiclient.ForAPIKey("dummy-default-r119"))
			}
			if err != nil {
				errCh <- err
				return
			}
			if got != "Concise offline synopsis." {
				errCh <- fmt.Errorf("unexpected synopsis: %q", got)
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent FetchSummary error: %v", err)
	}
	if got := fb.SearchQueriesUsed(); got != int64(workers*2) {
		t.Fatalf("SearchQueriesUsed = %d, want %d", got, workers*2)
	}

	// Cache eviction stress across > maxCachedSummaryClients keys under -race.
	evictFB := &GeminiSummaryFallback{
		clientFactory: func(_ context.Context, _ aiclient.Target) (*genai.Client, error) {
			return &genai.Client{}, nil
		},
	}
	for i := 0; i < maxCachedSummaryClients+12; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			_, err := evictFB.getClientWithContext(nil, aiclient.ForAPIKey(fmt.Sprintf("dummy-evict-key-%d", id)))
			if err != nil {
				t.Errorf("eviction getClientWithContext(%d): %v", id, err)
			}
		}(i)
	}
	wg.Wait()

	// Factory error path propagates cleanly.
	errFB := &GeminiSummaryFallback{
		clientFactory: func(_ context.Context, _ aiclient.Target) (*genai.Client, error) {
			return nil, errors.New("factory boom")
		},
	}
	if _, err := errFB.getClientWithContext(context.Background(), aiclient.ForAPIKey("dummy-err-r119")); err == nil {
		t.Fatal("expected factory error")
	}
}

func TestSSRFSafeClientAndRedirectValidationR119(t *testing.T) {
	t.Parallel()

	client := newSSRFSafeClient(time.Second)
	if client == nil || client.CheckRedirect == nil {
		t.Fatal("expected non-nil client and CheckRedirect")
	}
	tr, ok := client.Transport.(*http.Transport)
	if !ok || tr.DialContext == nil {
		t.Fatal("expected *http.Transport with DialContext")
	}

	redirectCases := []struct {
		name    string
		rawURL  string
		viaLen  int
		wantErr bool
	}{
		{name: "too_many_redirects", rawURL: "https://example.com/a.jpg", viaLen: 4, wantErr: true},
		{name: "blocked_scheme_file", rawURL: "file:///etc/hosts", wantErr: true},
		{name: "blocked_scheme_ftp", rawURL: "ftp://example.com/a.jpg", wantErr: true},
		{name: "blocked_port_8080", rawURL: "https://example.com:8080/a.jpg", wantErr: true},
		{name: "blocked_port_22", rawURL: "http://example.com:22/a.jpg", wantErr: true},
		{name: "url_too_long", rawURL: "https://example.com/" + strings.Repeat("a", maxEnrichURLBytes), wantErr: true},
		{name: "userinfo_present", rawURL: "https://user:pass@example.com/a.jpg", wantErr: true},
		{name: "empty_host", rawURL: "https:///a.jpg", wantErr: true},
		{name: "blocked_localhost", rawURL: "http://localhost./a.jpg", wantErr: true},
		{name: "blocked_metadata", rawURL: "http://metadata.google.internal/a.jpg", wantErr: true},
		{name: "blocked_loopback_ip", rawURL: "http://127.0.0.1/a.jpg", wantErr: true},
		{name: "blocked_testnet_ip", rawURL: "https://192.0.2.1/a.jpg", wantErr: true},
		{name: "blocked_ipv6_doc", rawURL: "https://[2001:db8::1]/a.jpg", wantErr: true},
		{name: "allowed_https_443", rawURL: "https://example.com:443/cover.jpg", viaLen: 1, wantErr: false},
		{name: "allowed_http_80", rawURL: "http://example.com:80/cover.jpg", viaLen: 2, wantErr: false},
	}

	for _, tc := range redirectCases {
		t.Run(tc.name, func(t *testing.T) {
			u, err := url.Parse(tc.rawURL)
			if err != nil {
				t.Fatalf("url.Parse(%q): %v", tc.rawURL, err)
			}
			via := make([]*http.Request, tc.viaLen)
			err = client.CheckRedirect(&http.Request{URL: u}, via)
			if (err != nil) != tc.wantErr {
				t.Fatalf("CheckRedirect(%q, via=%d) err=%v, wantErr=%v", tc.rawURL, tc.viaLen, err, tc.wantErr)
			}
		})
	}

	// DialContext must reject malformed addresses, non-80/443 ports, and blocked hosts before DNS/network.
	dialCases := []string{
		"malformed-no-port",
		"example.com:8080",
		"localhost:443",
		"metadata.google.internal:80",
	}
	for _, addr := range dialCases {
		if conn, err := tr.DialContext(context.Background(), "tcp", addr); err == nil {
			_ = conn.Close()
			t.Fatalf("expected DialContext(%q) to fail", addr)
		}
	}
}

func TestDownloadAndCacheCoverBoundariesAndRaceR119(t *testing.T) {
	t.Parallel()

	var nilSvc *Service
	if _, err := nilSvc.DownloadAndCacheCover(context.Background(), "id-1", "https://example.com/a.png"); err == nil {
		t.Fatal("expected error for nil service")
	}

	tmpDir := t.TempDir()
	validPNG := makeTestPNGR119(t, 48, 64)

	svc := &Service{
		CoversDir: tmpDir,
		CoverClient: &http.Client{
			Transport: roundTripFuncR119(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/404":
					return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("missing"))}, nil
				case "/tiny":
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("short"))}, nil
				case "/oversized":
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(make([]byte, 5<<20+1)))}, nil
				case "/text":
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(strings.Repeat("not an image ", 10)))}, nil
				case "/tinygif":
					gifHead := append([]byte("GIF89a"), make([]byte, 80)...)
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(gifHead))}, nil
				case "/ok.png":
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(validPNG))}, nil
				default:
					return nil, errors.New("unexpected path")
				}
			}),
		},
	}

	badInputs := []struct {
		itemID string
		rawURL string
	}{
		{"item-1", ""},
		{"item-1", "https://example.com/" + strings.Repeat("a", maxEnrichURLBytes)},
		{"item-1", "https://example.com/a\x07.png"},
		{"item-1", "https://user:pass@example.com/a.png"},
		{"item-1", "https://localhost/a.png"},
		{"item-1", "https://example.com/404"},
		{"item-1", "https://example.com/tiny"},
		{"item-1", "https://example.com/oversized"},
		{"item-1", "https://example.com/text"},
		{"item-1", "https://example.com/tinygif"},
		{"", "https://example.com/ok.png"},
		{"bad/id/", "https://example.com/ok.png"},
		{"bad\x00id", "https://example.com/ok.png"},
		{"..", "https://example.com/ok.png"},
	}
	for _, tc := range badInputs {
		if _, err := svc.DownloadAndCacheCover(context.Background(), tc.itemID, tc.rawURL); err == nil {
			t.Fatalf("expected error for itemID=%q rawURL=%q", tc.itemID, tc.rawURL)
		}
	}

	// Symlink destination must be rejected.
	symTarget := filepath.Join(tmpDir, "sym-target.png")
	if err := os.WriteFile(symTarget, []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile symTarget: %v", err)
	}
	if err := os.Symlink(symTarget, filepath.Join(tmpDir, "sym-item.png")); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	if _, err := svc.DownloadAndCacheCover(context.Background(), "sym-item", "https://example.com/ok.png"); err == nil {
		t.Fatal("expected symlink cover destination to be rejected")
	}

	// Invalid CoversDir must be rejected.
	badDirSvc := &Service{CoversDir: "  ", CoverClient: svc.CoverClient}
	if _, err := badDirSvc.DownloadAndCacheCover(context.Background(), "ok-item", "https://example.com/ok.png"); err == nil {
		t.Fatal("expected empty CoversDir error")
	}

	// Canceled context while waiting on full cover decode semaphore.
	fullSem := make(chan struct{}, 1)
	fullSem <- struct{}{}
	semSvc := &Service{CoversDir: tmpDir, CoverClient: svc.CoverClient, coverDecodeSem: fullSem}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := semSvc.DownloadAndCacheCover(canceledCtx, "sem-item", "https://example.com/ok.png"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled waiting on semaphore, got %v", err)
	}

	// compressCoverIfLarge returns original bytes on invalid image data.
	badBytes := []byte("not-a-valid-image")
	gotBytes, gotExt, gotMime := compressCoverIfLarge(badBytes, ".png", "image/png")
	if !bytes.Equal(gotBytes, badBytes) || gotExt != ".png" || gotMime != "image/png" {
		t.Fatalf("expected fallback passthrough from compressCoverIfLarge, got len=%d ext=%q mime=%q", len(gotBytes), gotExt, gotMime)
	}

	// Concurrent cover downloads to same CoversDir (distinct + colliding IDs) under -race.
	var wg sync.WaitGroup
	const workers = 12
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			itemID := fmt.Sprintf("r119-item-%d", id%4)
			name, err := svc.DownloadAndCacheCover(context.Background(), itemID, "https://example.com/ok.png")
			if err != nil {
				t.Errorf("concurrent DownloadAndCacheCover(%s): %v", itemID, err)
				return
			}
			if !strings.HasPrefix(name, itemID+".") {
				t.Errorf("unexpected filename %q for %s", name, itemID)
			}
		}(i)
	}
	wg.Wait()
}

func TestEnrichRankingWikiOpenLibraryAndBatchR119(t *testing.T) {
	t.Parallel()

	// candidateRanksBefore full deterministic tie-breaker chain.
	base := MetadataCandidate{
		Score:     10,
		Title:     "Alpha",
		Source:    "openlibrary",
		ISBN13:    "9780000000001",
		Authors:   "Author A",
		Subtitle:  "Sub A",
		Publisher: "Pub A",
	}
	variants := []MetadataCandidate{
		{Score: 11, Title: "Zeta"},
		base,
		{Score: 10, Title: "Beta", Source: "applebooks"},
		{Score: 10, Title: "Alpha", Source: "wikipedia"},
		{Score: 10, Title: "Alpha", Source: "openlibrary", ISBN13: "9780000000002"},
		{Score: 10, Title: "Alpha", Source: "openlibrary", ISBN13: "9780000000001", Authors: "Author B"},
		{Score: 10, Title: "Alpha", Source: "openlibrary", ISBN13: "9780000000001", Authors: "Author A", Subtitle: "Sub B"},
		{Score: 10, Title: "Alpha", Source: "openlibrary", ISBN13: "9780000000001", Authors: "Author A", Subtitle: "Sub A", Publisher: "Pub B"},
	}
	if !candidateRanksBefore(variants[0], base) {
		t.Fatal("expected higher score to rank first")
	}
	for i := 2; i < len(variants); i++ {
		if !candidateRanksBefore(base, variants[i]) {
			t.Fatalf("expected base to rank before variant %d: %+v", i, variants[i])
		}
		if candidateRanksBefore(variants[i], base) {
			t.Fatalf("expected variant %d not to rank before base", i)
		}
	}

	// tokenOverlapScore edge cases.
	if got := tokenOverlapScore("", "hello world"); got != 0 {
		t.Fatalf("empty tokenOverlapScore = %d, want 0", got)
	}
	if got := tokenOverlapScore("   ", "hello world"); got != 0 {
		t.Fatalf("whitespace tokenOverlapScore = %d, want 0", got)
	}
	if got := tokenOverlapScore("dune dune of arrakis", "frank dune saga"); got != 6 {
		t.Fatalf("duplicate/short tokenOverlapScore = %d, want 6", got)
	}

	// isSVGURL & orderedWikiLangs.
	if !isSVGURL("https://example.com/icon.SVG?size=32") {
		t.Fatal("expected uppercase .SVG with query to be detected")
	}
	if !isSVGURL("://bad-url.svg") {
		t.Fatal("expected malformed .svg URL fallback to return true")
	}
	if isSVGURL("https://example.com/cover.jpg") {
		t.Fatal("expected .jpg not to be detected as SVG")
	}
	if langs := orderedWikiLangs("de"); len(langs) != 4 || langs[0] != "de" {
		t.Fatalf("orderedWikiLangs(de) = %v", langs)
	}
	if langs := orderedWikiLangs("nl"); len(langs) != 3 || langs[0] != "nl" {
		t.Fatalf("orderedWikiLangs(nl) = %v", langs)
	}

	// OpenLibraryClient.fetchWorkDescription guards and response variants.
	olSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/works/OL1W.json":
			_, _ = w.Write([]byte(`{"description":"A plain text work summary."}`))
		case "/works/OL2W.json":
			_, _ = w.Write([]byte(`{"description":{"value":"A structured work summary."}}`))
		case "/works/OL404W.json":
			http.NotFound(w, r)
		default:
			http.Error(w, "bad", http.StatusInternalServerError)
		}
	}))
	defer olSrv.Close()
	ol := &OpenLibraryClient{BaseURL: olSrv.URL, HTTPClient: &http.Client{Timeout: 2 * time.Second}}
	for _, badKey := range []string{"", "/authors/OL1A", "/works/../secret", "/works/", "/works/a/b", "/works/bad\x01id", "/works/" + strings.Repeat("x", 130)} {
		if got := ol.fetchWorkDescription(context.Background(), olSrv.URL, badKey); got != "" {
			t.Fatalf("expected empty description for invalid work key %q, got %q", badKey, got)
		}
	}
	if got := ol.fetchWorkDescription(context.Background(), olSrv.URL, "/works/OL1W"); got != "A plain text work summary." {
		t.Fatalf("OL1W description = %q", got)
	}
	if got := ol.fetchWorkDescription(context.Background(), olSrv.URL, "/works/OL2W"); got != "A structured work summary." {
		t.Fatalf("OL2W description = %q", got)
	}
	if got := ol.fetchWorkDescription(context.Background(), olSrv.URL, "/works/OL404W"); got != "" {
		t.Fatalf("OL404W description = %q, want empty", got)
	}

	// BatchSearchMatches on nil *Service isolates errors across concurrent workers.
	var nilSvc *Service
	sum := nilSvc.BatchSearchMatches(
		context.Background(),
		[]SearchQuery{{Title: "A"}, {Title: "B"}, {Title: "C"}},
		BatchEnrichOptions{MaxAttempts: 1, MaxWorkers: 4},
	)
	if sum.FailedItems != 3 || sum.SucceededItems != 0 {
		t.Fatalf("unexpected nil BatchSearchMatches summary: %+v", sum)
	}

	// EnrichItem guards.
	if err := nilSvc.EnrichItem(context.Background(), "item-1"); err == nil {
		t.Fatal("expected error for nil service EnrichItem")
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := (&Service{}).EnrichItem(canceledCtx, "item-1"); err == nil {
		t.Fatal("expected error for nil store EnrichItem")
	}
}

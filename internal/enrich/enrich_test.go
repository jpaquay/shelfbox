package enrich

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jpaquay/shelfbox/internal/db"
	"google.golang.org/genai/interactions/models/interactions"
)

func TestSearchMatchesAndCoverCaching(t *testing.T) {
	// 1x1 valid PNG bytes
	pngBytes := []byte{
		0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
		0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4,
		0x89, 0x00, 0x00, 0x00, 0x0a, 0x49, 0x44, 0x41,
		0x54, 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00,
		0x05, 0x00, 0x01, 0x0d, 0x0a, 0x2d, 0xb4, 0x00,
		0x00, 0x00, 0x00, 0x49, 0x45, 0x4e, 0x44, 0xae,
		0x42, 0x60, 0x82,
	}

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/books/v1/volumes"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []any{
					map[string]any{
						"volumeInfo": map[string]any{
							"title":         "Le Secret de l'Espadon",
							"authors":       []string{"Edgar P. Jacobs"},
							"publisher":     "Le Lombard",
							"publishedDate": "1950",
							"language":      "fr",
							"description":   "Blake et Mortimer tentent de déjouer les plans de l'empereur Basam-Damdu.",
							"imageLinks": map[string]any{
								"thumbnail": srvURL + "/cover.png",
							},
						},
					},
				},
			})
		case strings.HasPrefix(r.URL.Path, "/search.json"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"docs": []any{
					map[string]any{
						"title":              "Le Secret de l'Espadon",
						"author_name":        []string{"Edgar P. Jacobs"},
						"first_publish_year": 1950,
					},
				},
			})
		case strings.Contains(r.URL.Path, "/w/api.php"):
			_ = json.NewEncoder(w).Encode([]any{"query", []string{"Le Secret de l'Espadon"}})
		case strings.Contains(r.URL.Path, "/api/rest_v1/page/summary/"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"title":   "Le Secret de l'Espadon",
				"extract": "Première aventure de Blake et Mortimer.",
			})
		case r.URL.Path == "/cover.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	tmp := t.TempDir()
	st, err := db.Open(context.Background(), filepath.Join(tmp, "test.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer st.Close()

	svc := NewService(st, filepath.Join(tmp, "covers"), "", "")
	svc.GoogleBooks.BaseURL = srv.URL
	svc.OpenLibrary.BaseURL = srv.URL
	svc.Wikipedia = &WikipediaClient{
		BaseURLTemplate: srv.URL + "/%s",
		HTTPClient:      srv.Client(),
	}

	// Verify SSRF protection blocks loopback by default!
	if _, err := svc.DownloadAndCacheCover(context.Background(), "item1", srv.URL+"/cover.png"); err == nil {
		t.Fatal("expected SSRF protection to block loopback cover download")
	}

	// Now allow mock HTTP client in test to verify cover file caching & enrichment
	svc.CoverClient = srv.Client()

	matches := svc.SearchMatches(context.Background(), SearchQuery{
		Title:      "Le Secret de l'Espadon",
		SeriesName: "Blake et Mortimer",
		Author:     "Jacobs",
		Language:   "fr",
	})
	if len(matches) == 0 {
		t.Fatal("expected ranked matches, got 0")
	}
	if matches[0].CoverURL == "" || matches[0].Summary == "" {
		t.Fatalf("expected top match to have cover and summary: %+v", matches[0])
	}

	item, err := st.CreateItem(context.Background(), db.ItemInput{
		Title:      "Le Secret de l'Espadon",
		SeriesName: "Blake et Mortimer",
		ItemType:   "comic",
		Language:   "fr",
	})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}

	if err := svc.EnrichItem(context.Background(), item.ID); err != nil {
		t.Fatalf("EnrichItem: %v", err)
	}
	enriched, err := st.GetItem(context.Background(), item.ID)
	if err != nil {
		t.Fatalf("GetItem: %v", err)
	}
	if enriched.CoverPath == "" || enriched.Summary == "" || enriched.EnrichStatus != "enriched" {
		t.Fatalf("expected enriched item, got %+v", enriched)
	}
	if strings.HasPrefix(enriched.CoverPath, "shared:") {
		sharedFile := strings.TrimPrefix(enriched.CoverPath, "shared:")
		if _, err := os.Stat(filepath.Join(tmp, "shared", "covers", sharedFile)); err != nil {
			t.Fatalf("expected shared cover file on disk: %v", err)
		}
	} else if _, err := os.Stat(filepath.Join(tmp, "covers", enriched.CoverPath)); err != nil {
		t.Fatalf("expected cached cover file on disk: %v", err)
	}
}

func TestAppleBooksAndRejectTinyGif(t *testing.T) {
	tinyGif := []byte{
		0x47, 0x49, 0x46, 0x38, 0x39, 0x61, 0x01, 0x00, 0x01, 0x00, 0x80, 0x00, 0x00,
		0xff, 0xff, 0xff, 0x00, 0x00, 0x00, 0x21, 0xf9, 0x04, 0x01, 0x00, 0x00, 0x00,
		0x00, 0x2c, 0x00, 0x00, 0x00, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0x02, 0x02,
		0x44, 0x01, 0x00, 0x3b,
	}
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/search":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"resultCount": 1,
				"results": []any{
					map[string]any{
						"trackName":     "Black OP - Saison 1 - Tome 1",
						"artistName":    "Stephen Desberg",
						"description":   "<p>Un thriller d'espionnage.<br/>Pendant la guerre froide.</p>",
						"artworkUrl100": srvURL + "/art/100x100bb.jpg",
						"releaseDate":   "2004-11-01T08:00:00Z",
					},
				},
			})
		case r.URL.Path == "/tiny.gif":
			w.Header().Set("Content-Type", "image/gif")
			_, _ = w.Write(tinyGif)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	tmp := t.TempDir()
	st, err := db.Open(context.Background(), filepath.Join(tmp, "test.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer st.Close()

	svc := NewService(st, filepath.Join(tmp, "covers"), "", "")
	svc.AppleBooks.BaseURL = srv.URL
	svc.CoverClient = srv.Client()

	if _, err := svc.DownloadAndCacheCover(context.Background(), "gif1", srv.URL+"/tiny.gif"); err == nil {
		t.Fatal("expected tiny 1x1 placeholder gif to be rejected")
	}

	cands, err := svc.AppleBooks.Search(context.Background(), SearchQuery{
		Title:        "Black Op - Tome 1",
		SeriesName:   "Black Op",
		VolumeNumber: "1",
		Author:       "Stephen Desberg, Hugues Labiano",
		Language:     "fr",
	})
	if err != nil || len(cands) != 1 {
		t.Fatalf("expected 1 apple books candidate, got len=%d err=%v", len(cands), err)
	}
	if !strings.HasSuffix(cands[0].CoverURL, "/600x600bb.jpg") {
		t.Fatalf("expected upgraded 600x600 artwork url, got %q", cands[0].CoverURL)
	}
	if strings.Contains(cands[0].Summary, "<p>") || strings.Contains(cands[0].Summary, "<br") {
		t.Fatalf("expected stripped HTML summary, got %q", cands[0].Summary)
	}
	if isLikelyBookArticle("Soccer card", "A yellow card in football") {
		t.Fatal("expected non-book wikipedia article to be rejected")
	}
	if !isLikelyBookArticle("Bande dessinée belge", "Album publié chez Dargaud") {
		t.Fatal("expected book wikipedia article to be accepted")
	}
}

func TestSummaryThinkingLevel(t *testing.T) {
	if got := summaryThinkingLevel("gemini-3.5-flash-lite"); got != interactions.ThinkingLevelMinimal {
		t.Fatalf("expected minimal thinking for gemini-3.5-flash-lite, got %q", got)
	}
	if got := summaryThinkingLevel("gemini-4-helium"); got != interactions.ThinkingLevelMinimal {
		t.Fatalf("expected minimal thinking for gemini-4-helium, got %q", got)
	}
	if got := summaryThinkingLevel("gemini-4-hydrogen"); got != interactions.ThinkingLevelLow {
		t.Fatalf("expected low thinking for gemini-4-hydrogen, got %q", got)
	}
	if got := summaryThinkingLevel("gemini-4-neon"); got != interactions.ThinkingLevelLow {
		t.Fatalf("expected low thinking for gemini-4-neon, got %q", got)
	}
}

func TestSSRFBlocksCGNATNAT64AndInternalHosts(t *testing.T) {
	blockedIPs := []string{
		"127.0.0.1",
		"10.0.0.1",
		"169.254.169.254",
		"100.64.0.1",
		"198.18.0.1",
		"240.0.0.1",
		"0.0.0.0",
		"::1",
		"fc00::1",
		"::ffff:169.254.169.254",
		"64:ff9b::169.254.169.254",
	}
	for _, raw := range blockedIPs {
		ip := net.ParseIP(raw)
		if !isBlockedIP(ip) {
			t.Fatalf("expected isBlockedIP(%q) == true", raw)
		}
	}
	if isBlockedIP(net.ParseIP("8.8.8.8")) {
		t.Fatal("expected public IP 8.8.8.8 to be allowed")
	}

	tmp := t.TempDir()
	st, err := db.Open(context.Background(), filepath.Join(tmp, "ssrf.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer st.Close()
	svc := NewService(st, filepath.Join(tmp, "covers"), "", "")

	for _, badURL := range []string{
		"http://metadata.google.internal/computeMetadata/v1/",
		"https://localhost/cover.png",
		"https://user:pass@example.com/cover.png",
	} {
		if _, err := svc.DownloadAndCacheCover(context.Background(), "item1", badURL); err == nil {
			t.Fatalf("expected DownloadAndCacheCover(%q) to fail", badURL)
		}
	}
}

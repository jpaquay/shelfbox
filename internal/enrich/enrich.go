package enrich

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jpaquay/shelfbox/internal/aiclient"
	"github.com/jpaquay/shelfbox/internal/auth"
	"github.com/jpaquay/shelfbox/internal/blob"
	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/db"
	xdraw "golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

const (
	userAgent         = "ShelfBox/1.0 (+https://github.com/jpaquay/shelfbox)"
	maxCoverSrcDim    = 4096
	maxCoverSrcPixels = 16_000_000
)

// SearchQuery describes a book or comic to look up across internet sources.
type SearchQuery struct {
	ISBN         string `json:"isbn"`
	Title        string `json:"title"`
	SeriesName   string `json:"series_name"`
	VolumeNumber string `json:"volume_number"`
	Author       string `json:"author"`
	Language     string `json:"language"`
}

// MetadataCandidate represents a ranked internet match with cover and summary.
type MetadataCandidate struct {
	Source        string `json:"source"`
	Title         string `json:"title"`
	Subtitle      string `json:"subtitle,omitempty"`
	Authors       string `json:"authors,omitempty"`
	Publisher     string `json:"publisher,omitempty"`
	PublishedYear *int   `json:"published_year,omitempty"`
	ISBN10        string `json:"isbn10,omitempty"`
	ISBN13        string `json:"isbn13,omitempty"`
	Language      string `json:"language,omitempty"`
	PageCount     *int   `json:"page_count,omitempty"`
	Summary       string `json:"summary,omitempty"`
	CoverURL      string `json:"cover_url,omitempty"`
	Score         int    `json:"score"`
}

type enrichJob struct {
	UserID string
	User   *auth.User
	ItemID string
}

// Service coordinates internet metadata lookups, safe cover caching, and background enrichment.
type Service struct {
	Store               db.Store
	Blobs               blob.Store
	CoversDir           string
	GoogleBooks         *GoogleBooksClient
	OpenLibrary         *OpenLibraryClient
	AppleBooks          *AppleBooksClient
	Wikipedia           *WikipediaClient
	GeminiSummary       *GeminiSummaryFallback
	CoverClient         *http.Client
	ServerTarget        aiclient.Target
	ResolveGemini       func(ctx context.Context) (apiKey string, summaryModel string)
	ResolveGeminiTarget func(ctx context.Context) (target aiclient.Target, summaryModel string)

	queue       chan enrichJob
	stopCh      chan struct{}
	wg          sync.WaitGroup
	droppedJobs atomic.Int64

	dailyMu    sync.Mutex
	dailyUsed  int
	dailyReset time.Time
}

// NewService constructs an enrichment Service with safe HTTP clients and a background worker channel.
func NewService(store db.Store, coversDir, geminiKey, summaryModel string, blobs ...blob.Store) *Service {
	var serverTarget aiclient.Target
	if key := strings.TrimSpace(geminiKey); key != "" {
		serverTarget = aiclient.ForAPIKey(key)
	}
	return NewServiceWithTarget(store, coversDir, serverTarget, summaryModel, blobs...)
}

// NewServiceWithTarget constructs an enrichment Service wired to an explicit aiclient.Target.
func NewServiceWithTarget(store db.Store, coversDir string, serverTarget aiclient.Target, summaryModel string, blobs ...blob.Store) *Service {
	var blobStore blob.Store
	if len(blobs) > 0 && blobs[0] != nil {
		blobStore = blobs[0]
	} else if coversDir != "" {
		blobStore = blob.NewLocalStore(filepath.Dir(coversDir))
	}
	defaultKey := ""
	if serverTarget.IsAIStudio() {
		defaultKey = strings.TrimSpace(serverTarget.APIKey)
	}
	mdl := strings.TrimSpace(summaryModel)
	if mdl == "" {
		mdl = config.DefaultSummaryModel
	}
	apiTransport := &http.Transport{
		MaxIdleConns:        64,
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     60 * time.Second,
		TLSHandshakeTimeout: 5 * time.Second,
	}
	apiClient := &http.Client{
		Timeout:   6 * time.Second,
		Transport: apiTransport,
	}
	return &Service{
		Store:        store,
		Blobs:        blobStore,
		CoversDir:    coversDir,
		GoogleBooks:  &GoogleBooksClient{HTTPClient: apiClient},
		OpenLibrary:  &OpenLibraryClient{HTTPClient: apiClient},
		AppleBooks:   &AppleBooksClient{HTTPClient: apiClient},
		Wikipedia:    &WikipediaClient{HTTPClient: apiClient},
		ServerTarget: serverTarget,
		GeminiSummary: &GeminiSummaryFallback{
			DefaultAPIKey:          defaultKey,
			DefaultModel:           mdl,
			ServerTarget:           serverTarget,
			EnableSearchGrounding:  config.DefaultEnableGeminiSearchGrounding,
			SummaryThinkingLevel:   config.DefaultGeminiSummaryThinkingLevel,
			SummaryMaxOutputTokens: config.DefaultGeminiSummaryMaxOutputTokens,
		},
		CoverClient: newSSRFSafeClient(10 * time.Second),
		queue:       make(chan enrichJob, 4096),
		stopCh:      make(chan struct{}),
	}
}

// DroppedJobs returns the number of Enqueue calls dropped because the background queue was full.
func (s *Service) DroppedJobs() int64 {
	return s.droppedJobs.Load()
}

// ReserveDailyBulk reserves up to requested slots within a 24-hour window capped at cap.
// If cap <= 0, no daily cap is applied.
func (s *Service) ReserveDailyBulk(cap, requested int) int {
	if s == nil || cap <= 0 || requested <= 0 {
		return requested
	}
	now := time.Now()
	s.dailyMu.Lock()
	defer s.dailyMu.Unlock()
	if s.dailyReset.IsZero() || now.After(s.dailyReset) {
		s.dailyUsed = 0
		s.dailyReset = now.Add(24 * time.Hour)
	}
	rem := cap - s.dailyUsed
	if rem <= 0 {
		return 0
	}
	if requested > rem {
		requested = rem
	}
	s.dailyUsed += requested
	return requested
}

// Start launches 3 concurrent background enrichment worker goroutines.
func (s *Service) Start(ctx context.Context) {
	for i := 0; i < 3; i++ {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case <-s.stopCh:
					return
				case job := <-s.queue:
					jobCtx := ctx
					if job.UserID != "" {
						jobCtx = db.WithUserID(jobCtx, job.UserID)
					}
					if job.User != nil {
						jobCtx = auth.WithUser(jobCtx, job.User)
					}
					enrichCtx, cancel := context.WithTimeout(jobCtx, 30*time.Second)
					_ = s.EnrichItem(enrichCtx, job.ItemID)
					cancel()
				}
			}
		}()
	}
}

// Stop signals the background worker to exit and waits for it.
func (s *Service) Stop() {
	close(s.stopCh)
	s.wg.Wait()
}

// Enqueue schedules an item ID for asynchronous cover/summary enrichment, preserving tenant and auth context.
func (s *Service) Enqueue(ctx context.Context, itemID string) {
	if strings.TrimSpace(itemID) == "" {
		return
	}
	uid := db.UserIDFromContext(ctx)
	if uid == "" {
		uid = db.DefaultUserID
	}
	user := auth.UserFromContext(ctx)
	select {
	case s.queue <- enrichJob{UserID: uid, User: user, ItemID: itemID}:
	default:
		dropped := s.droppedJobs.Add(1)
		log.Printf("enrich: background queue full (cap=%d), dropped item=%s user=%s (total_dropped=%d)", cap(s.queue), itemID, uid, dropped)
	}
}

// SearchMatches queries Google Books, Open Library, Apple Books, and Wikipedia concurrently and returns ranked candidates.
func (s *Service) SearchMatches(ctx context.Context, q SearchQuery) []MetadataCandidate {
	cands, _ := s.searchMatchesWithStatus(ctx, q)
	return cands
}

func (s *Service) searchMatchesWithStatus(ctx context.Context, q SearchQuery) ([]MetadataCandidate, bool) {
	ctx, cancel := context.WithTimeout(ctx, 7*time.Second)
	defer cancel()

	type result struct {
		cands []MetadataCandidate
		err   error
	}
	ch := make(chan result, 4)

	var wg sync.WaitGroup
	wg.Add(4)
	go func() {
		defer wg.Done()
		c, err := s.GoogleBooks.Search(ctx, q)
		ch <- result{cands: c, err: err}
	}()
	go func() {
		defer wg.Done()
		c, err := s.OpenLibrary.Search(ctx, q)
		ch <- result{cands: c, err: err}
	}()
	go func() {
		defer wg.Done()
		if s.AppleBooks != nil {
			c, err := s.AppleBooks.Search(ctx, q)
			ch <- result{cands: c, err: err}
			return
		}
		ch <- result{}
	}()
	go func() {
		defer wg.Done()
		c, err := s.Wikipedia.Search(ctx, q)
		ch <- result{cands: c, err: err}
	}()

	go func() {
		wg.Wait()
		close(ch)
	}()

	var all []MetadataCandidate
	hadTransientErr := false
	for res := range ch {
		all = append(all, res.cands...)
		if res.err != nil {
			hadTransientErr = true
		}
	}

	return rankAndDedup(q, all), hadTransientErr
}

// EnrichItem fetches metadata, cover image, and summary for a stored item and persists the result.
func (s *Service) EnrichItem(ctx context.Context, itemID string) error {
	it, err := s.Store.GetItem(ctx, itemID)
	if err != nil {
		return err
	}

	// If caller already set a cover_source_url (e.g. chosen during guided confirmation), try downloading it first.
	coverPath := it.CoverPath
	coverSource := it.CoverSourceURL
	if coverPath != "" {
		if s.Blobs != nil {
			kind := blob.KindCovers
			name := coverPath
			if strings.HasPrefix(coverPath, "shared:") {
				kind = blob.KindSharedCovers
				name = strings.TrimPrefix(coverPath, "shared:")
			}
			if !s.Blobs.Exists(ctx, kind, name) {
				coverPath = ""
			}
		} else {
			full := filepath.Join(s.CoversDir, filepath.Base(coverPath))
			if info, stErr := os.Stat(full); stErr != nil || info.Size() < 60 {
				coverPath = ""
			}
		}
	}
	if coverPath == "" && coverSource != "" {
		if downloaded, dlErr := s.DownloadAndCacheCover(ctx, it.ID, coverSource); dlErr == nil {
			coverPath = downloaded
		}
	}

	summary := it.Summary
	isbn10 := it.ISBN10
	isbn13 := it.ISBN13
	publisher := it.Publisher
	pubYear := it.PublishedYear
	pageCount := it.PageCount

	var existingCache *db.CatalogCacheEntry
	if (coverPath == "" || summary == "") && isbn13 != "" {
		if cached, cErr := s.Store.GetCatalogCache(ctx, isbn13, it.Language); cErr == nil && cached != nil {
			existingCache = cached
			if summary == "" && cached.Summary != "" {
				summary = cached.Summary
			}
			if publisher == "" && cached.Publisher != "" {
				publisher = cached.Publisher
			}
			if pubYear == nil && cached.PublishedYear != nil {
				pubYear = cached.PublishedYear
			}
			if pageCount == nil && cached.PageCount != nil {
				pageCount = cached.PageCount
			}
			if coverPath == "" && strings.HasPrefix(cached.CoverPath, "shared:") && s.Blobs != nil {
				if s.Blobs.Exists(ctx, blob.KindSharedCovers, strings.TrimPrefix(cached.CoverPath, "shared:")) {
					coverPath = cached.CoverPath
					if coverSource == "" {
						coverSource = cached.CoverSourceURL
					}
				}
			}
		}
	}

	hadTransientErr := false
	if coverPath == "" || summary == "" {
		isbn := it.ISBN13
		if isbn == "" {
			isbn = it.ISBN10
		}
		q := SearchQuery{
			ISBN:         isbn,
			Title:        it.Title,
			SeriesName:   it.SeriesName,
			VolumeNumber: it.VolumeNumber,
			Author:       it.Authors,
			Language:     it.Language,
		}
		matches, searchErr := s.searchMatchesWithStatus(ctx, q)
		if searchErr {
			hadTransientErr = true
		}
		for _, m := range matches {
			if summary == "" && m.Summary != "" {
				summary = m.Summary
			}
			if isbn10 == "" && m.ISBN10 != "" {
				isbn10 = m.ISBN10
			}
			if isbn13 == "" && m.ISBN13 != "" {
				isbn13 = m.ISBN13
			}
			if publisher == "" && m.Publisher != "" {
				publisher = m.Publisher
			}
			if pubYear == nil && m.PublishedYear != nil {
				pubYear = m.PublishedYear
			}
			if pageCount == nil && m.PageCount != nil {
				pageCount = m.PageCount
			}
			if coverPath == "" && m.CoverURL != "" {
				if downloaded, dlErr := s.DownloadAndCacheCover(ctx, it.ID, m.CoverURL); dlErr == nil {
					coverPath = downloaded
					coverSource = m.CoverURL
				}
			}
			if coverPath != "" && summary != "" {
				break
			}
		}

		// Optional Gemini summary fallback when public APIs lacked a synopsis.
		if summary == "" && s.GeminiSummary != nil {
			if s.ServerTarget.IsConfigured() && !s.GeminiSummary.ServerTarget.IsConfigured() {
				s.GeminiSummary.ServerTarget = s.ServerTarget
			}
			if s.ResolveGeminiTarget != nil {
				target, sumModel := s.ResolveGeminiTarget(ctx)
				if genSum, genErr := s.GeminiSummary.FetchSummaryForTarget(ctx, q, target, sumModel); genErr == nil && genSum != "" {
					summary = genSum
				} else if genErr != nil {
					hadTransientErr = true
				}
			} else {
				var apiKey, sumModel string
				if s.ResolveGemini != nil {
					apiKey, sumModel = s.ResolveGemini(ctx)
				} else {
					apiKey, _ = s.Store.GetSetting(ctx, "gemini_api_key")
					sumModel, _ = s.Store.GetSetting(ctx, "summary_model")
				}
				if genSum, genErr := s.GeminiSummary.FetchSummary(ctx, q, apiKey, sumModel); genErr == nil && genSum != "" {
					summary = genSum
				} else if genErr != nil {
					hadTransientErr = true
				}
			}
		}
	}

	status := "enriched"
	errMsg := ""
	if coverPath == "" && summary == "" {
		if hadTransientErr {
			status = "pending"
			errMsg = "temporary enrichment error; will retry"
		} else {
			status = "failed"
			errMsg = "no cover or summary found online"
		}
	} else if isbn13 != "" {
		// Never store private per-item cover filenames in cross-tenant catalog_cache,
		// and never overwrite an existing shared:... cover with a private or empty path.
		cacheCoverPath := ""
		cacheCoverSource := ""
		if strings.HasPrefix(coverPath, "shared:") {
			cacheCoverPath = coverPath
			cacheCoverSource = coverSource
		} else {
			if existingCache == nil {
				if cached, cErr := s.Store.GetCatalogCache(ctx, isbn13, it.Language); cErr == nil && cached != nil {
					existingCache = cached
				}
			}
			if existingCache != nil && strings.HasPrefix(existingCache.CoverPath, "shared:") {
				cacheCoverPath = existingCache.CoverPath
				cacheCoverSource = existingCache.CoverSourceURL
			}
		}
		_ = s.Store.PutCatalogCache(ctx, db.CatalogCacheEntry{
			ISBN13:         isbn13,
			Language:       it.Language,
			CoverPath:      cacheCoverPath,
			CoverSourceURL: cacheCoverSource,
			Summary:        summary,
			Publisher:      publisher,
			PublishedYear:  pubYear,
			PageCount:      pageCount,
		})
	}

	return s.Store.SetItemEnrichment(
		ctx, it.ID, coverPath, coverSource, summary,
		isbn10, isbn13, publisher, pubYear, pageCount,
		status, errMsg,
	)
}

// DownloadAndCacheCover validates the URL, blocks private/loopback networks (SSRF defense),
// verifies image content, and atomically saves the cover under CoversDir.
func (s *Service) DownloadAndCacheCover(ctx context.Context, itemID, rawURL string) (string, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return "", errors.New("empty cover URL")
	}
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return "", fmt.Errorf("invalid cover URL")
	}
	if isBlockedHostname(u.Hostname()) {
		return "", fmt.Errorf("blocked cover host")
	}

	client := s.CoverClient
	if client == nil {
		client = newSSRFSafeClient(10 * time.Second)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("cover fetch HTTP %d", resp.StatusCode)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, 5<<20+1))
	if err != nil {
		return "", err
	}
	if len(data) < 60 || len(data) > 5<<20 {
		return "", fmt.Errorf("cover image invalid size (%d bytes)", len(data))
	}

	mimeType := http.DetectContentType(data)
	ext := ""
	switch mimeType {
	case "image/jpeg":
		ext = ".jpg"
	case "image/png":
		ext = ".png"
	case "image/webp":
		ext = ".webp"
	case "image/gif":
		if len(data) < 2048 {
			return "", fmt.Errorf("rejected tiny placeholder gif (%d bytes)", len(data))
		}
		ext = ".gif"
	default:
		return "", fmt.Errorf("unsupported cover content-type: %s", mimeType)
	}

	if err := validateCoverSrcBounds(data); err != nil {
		return "", err
	}
	data, ext, mimeType = compressCoverIfLarge(data, ext, mimeType)

	sum := sha256.Sum256(data)
	hashName := hex.EncodeToString(sum[:]) + ext
	if s.Blobs != nil {
		if !s.Blobs.Exists(ctx, blob.KindSharedCovers, hashName) {
			if err := s.Blobs.Put(ctx, blob.KindSharedCovers, hashName, data, mimeType); err != nil {
				return "", err
			}
		}
		return "shared:" + hashName, nil
	}

	safeID := filepath.Base(strings.TrimSpace(itemID))
	if safeID == "" || safeID == "." || safeID == ".." || strings.ContainsAny(safeID, `/\`) {
		return "", fmt.Errorf("invalid item ID for cover filename")
	}
	filename := safeID + ext
	if err := os.MkdirAll(s.CoversDir, 0o755); err != nil {
		return "", err
	}
	destPath := filepath.Join(s.CoversDir, filename)
	tmpPath := destPath + ".tmp"

	if err := os.WriteFile(tmpPath, data, 0o644); err != nil {
		return "", err
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		_ = os.Remove(tmpPath)
		return "", err
	}
	return filename, nil
}

func validateCoverSrcBounds(data []byte) error {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("invalid cover image header: %w", err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > maxCoverSrcDim || cfg.Height > maxCoverSrcDim || int64(cfg.Width)*int64(cfg.Height) > maxCoverSrcPixels {
		return fmt.Errorf("cover image dimensions out of bounds (%dx%d)", cfg.Width, cfg.Height)
	}
	return nil
}

func compressCoverIfLarge(data []byte, ext, mimeType string) ([]byte, string, string) {
	// Skip GIF to preserve animations.
	if ext == ".gif" {
		return data, ext, mimeType
	}
	if err := validateCoverSrcBounds(data); err != nil {
		return data, ext, mimeType
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return data, ext, mimeType
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	const maxW, maxH = 480, 720
	if w <= maxW && h <= maxH {
		return data, ext, mimeType
	}
	scale := float64(maxW) / float64(w)
	if sh := float64(maxH) / float64(h); sh < scale {
		scale = sh
	}
	nw := max(1, int(float64(w)*scale+0.5))
	nh := max(1, int(float64(h)*scale+0.5))

	// Scale directly into target dimensions first, then composite onto opaque white
	// so large PNG/WebP covers never allocate a full-resolution RGBA buffer.
	scaled := image.NewRGBA(image.Rect(0, 0, nw, nh))
	xdraw.ApproxBiLinear.Scale(scaled, scaled.Bounds(), img, b, xdraw.Src, nil)

	dst := image.NewRGBA(image.Rect(0, 0, nw, nh))
	draw.Draw(dst, dst.Bounds(), image.NewUniform(color.White), image.Point{}, draw.Src)
	draw.Draw(dst, dst.Bounds(), scaled, image.Point{}, draw.Over)

	var out bytes.Buffer
	if err := jpeg.Encode(&out, dst, &jpeg.Options{Quality: 82}); err != nil {
		return data, ext, mimeType
	}
	if out.Len() >= len(data) && ext == ".jpg" {
		return data, ext, mimeType
	}
	return out.Bytes(), ".jpg", "image/jpeg"
}

func newSSRFSafeClient(timeout time.Duration) *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	tr := &http.Transport{
		Proxy:               nil,
		MaxIdleConns:        64,
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     60 * time.Second,
		TLSHandshakeTimeout: 5 * time.Second,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			if isBlockedHostname(host) {
				return nil, fmt.Errorf("blocked host %q", host)
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			for _, ipAddr := range ips {
				if isBlockedIP(ipAddr.IP) {
					return nil, errors.New("blocked non-public IP")
				}
			}
			for _, ipAddr := range ips {
				conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ipAddr.IP.String(), port))
				if dialErr == nil {
					return conn, nil
				}
				err = dialErr
			}
			if err == nil {
				err = errors.New("no resolved addresses")
			}
			return nil, err
		},
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 4 {
				return errors.New("too many redirects")
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return errors.New("blocked redirect scheme")
			}
			if req.URL.User != nil || isBlockedHostname(req.URL.Hostname()) {
				return errors.New("blocked redirect target")
			}
			return nil
		},
	}
}

var (
	_, coverCGNATNet, _      = net.ParseCIDR("100.64.0.0/10")
	_, coverThisNet, _       = net.ParseCIDR("0.0.0.0/8")
	_, coverLinkLocal4, _    = net.ParseCIDR("169.254.0.0/16")
	_, coverBenchmark4Net, _ = net.ParseCIDR("198.18.0.0/15")
	_, coverReserved4Net, _  = net.ParseCIDR("240.0.0.0/4")
	_, coverULA6Net, _       = net.ParseCIDR("fc00::/7")
	_, coverNAT64Net, _      = net.ParseCIDR("64:ff9b::/96")
	_, coverIPv4Compat6, _   = net.ParseCIDR("::/96")
	_, cover6to4Net, _       = net.ParseCIDR("2002::/16")
	_, coverTeredoNet, _     = net.ParseCIDR("2001::/32")
	_, coverSiteLocal6, _    = net.ParseCIDR("fec0::/10")
	_, coverDiscard6, _      = net.ParseCIDR("100::/64")
	_, coverDoc6Net, _       = net.ParseCIDR("2001:db8::/32")
)

func isBlockedHostname(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" || h == "localhost" || strings.HasSuffix(h, ".localhost") ||
		strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".internal") ||
		strings.HasSuffix(h, ".localdomain") || strings.HasSuffix(h, ".corp") ||
		strings.HasSuffix(h, ".lan") || strings.HasSuffix(h, ".home") ||
		h == "metadata" || h == "metadata.google.internal" || h == "metadata.goog" {
		return true
	}
	return false
}

func isBlockedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip4 := ip.To4(); ip4 != nil {
		ip = ip4
	}
	if ip.IsLoopback() ||
		ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() ||
		ip.IsUnspecified() {
		return true
	}
	return coverLinkLocal4.Contains(ip) ||
		coverCGNATNet.Contains(ip) ||
		coverThisNet.Contains(ip) ||
		coverBenchmark4Net.Contains(ip) ||
		coverReserved4Net.Contains(ip) ||
		coverULA6Net.Contains(ip) ||
		coverNAT64Net.Contains(ip) ||
		coverIPv4Compat6.Contains(ip) ||
		cover6to4Net.Contains(ip) ||
		coverTeredoNet.Contains(ip) ||
		coverSiteLocal6.Contains(ip) ||
		coverDiscard6.Contains(ip) ||
		coverDoc6Net.Contains(ip)
}

func rankAndDedup(q SearchQuery, cands []MetadataCandidate) []MetadataCandidate {
	qISBN := cleanISBN(q.ISBN)
	qTitle := strings.ToLower(cleanSearchTitle(q.Title))
	qSeries := strings.ToLower(strings.TrimSpace(q.SeriesName))
	qVol := strings.ToLower(strings.TrimSpace(q.VolumeNumber))
	qAuthor := strings.ToLower(primaryAuthor(q.Author))
	qLang := strings.ToLower(strings.TrimSpace(q.Language))

	seen := make(map[string]bool)
	var unique []MetadataCandidate

	for i := range cands {
		c := cands[i]
		key := strings.ToLower(c.Title) + "|" + c.ISBN13 + "|" + c.Source
		if seen[key] {
			continue
		}
		seen[key] = true

		score := 10
		isbnMatch := qISBN != "" && (c.ISBN13 == qISBN || c.ISBN10 == qISBN)
		if isbnMatch {
			score += 100
		}
		cTitle := strings.ToLower(c.Title)
		titleOverlap := 0
		if qTitle != "" {
			if cTitle == qTitle {
				titleOverlap = 45
			} else if strings.Contains(cTitle, qTitle) || strings.Contains(qTitle, cTitle) {
				titleOverlap = 28
			} else {
				titleOverlap = tokenOverlapScore(qTitle, cTitle)
			}
			score += titleOverlap
		}
		seriesMatch := qSeries != "" && strings.Contains(cTitle, qSeries)
		volMatch := false
		if seriesMatch {
			score += 18
			if qVol != "" && titleMatchesVolume(cTitle, qVol) {
				volMatch = true
				score += 18
			}
		}
		authorMatch := qAuthor != "" && strings.Contains(strings.ToLower(c.Authors), qAuthor)
		if authorMatch {
			score += 16
		}
		// Gate out unrelated search results when ISBN did not match and neither title nor series+(author/volume) matched.
		if !isbnMatch && titleOverlap < 10 && !(seriesMatch && (authorMatch || volMatch)) {
			continue
		}
		if qLang != "" && c.Language == qLang {
			score += 12
		}
		if c.CoverURL != "" {
			score += 20
		}
		if c.Summary != "" {
			score += 15
		}
		if c.Source == "apple_books" || c.Source == "google_books" || c.Source == "open_library" {
			score += 5
		}
		c.Score = score
		unique = append(unique, c)
	}

	sort.SliceStable(unique, func(i, j int) bool {
		if unique[i].Score != unique[j].Score {
			return unique[i].Score > unique[j].Score
		}
		return unique[i].Title < unique[j].Title
	})

	if len(unique) > 6 {
		unique = unique[:6]
	}
	return unique
}

func tokenOverlapScore(a, b string) int {
	toksA := strings.Fields(a)
	if len(toksA) == 0 {
		return 0
	}
	hits := 0
	for _, t := range toksA {
		if len(t) >= 3 && strings.Contains(b, t) {
			hits++
		}
	}
	return (hits * 20) / len(toksA)
}

func cleanISBN(s string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(s)) {
		if (r >= '0' && r <= '9') || r == 'X' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// titleMatchesVolume reports whether candidate title cTitle (already lowercased) contains
// qVol as a complete volume token without substring collisions (e.g. "1" must not match "10", "T12", "#14", "1959", or "1-2").
func titleMatchesVolume(cTitle, qVol string) bool {
	qVol = strings.ToLower(strings.TrimSpace(qVol))
	if qVol == "" || cTitle == "" {
		return false
	}

	// Pure numeric volume (e.g. "1", "01", "12"): match optional leading zeros and common prefixes ("t", "t.", "n", "no", "#", "v", "vol", "tome")
	// with strict alphanumeric boundaries on both ends, and reject range continuations like "1-2" or "1/2".
	if isAllDigits(qVol) {
		target := strings.TrimLeft(qVol, "0")
		if target == "" {
			target = "0"
		}
		runes := []rune(cTitle)
		n := len(runes)
		for i := 0; i < n; i++ {
			if runes[i] < '0' || runes[i] > '9' {
				continue
			}
			// Find full contiguous digit run [i, j)
			j := i
			for j < n && runes[j] >= '0' && runes[j] <= '9' {
				j++
			}
			numStr := strings.TrimLeft(string(runes[i:j]), "0")
			if numStr == "" {
				numStr = "0"
			}
			if numStr == target {
				leftOK := hasVolumeLeftBoundary(runes, i)
				rightOK := hasVolumeRightBoundary(runes, j, true)
				if leftOK && rightOK {
					return true
				}
			}
			i = j - 1
		}
		return false
	}

	// Non-numeric or compound volume (e.g. "1-2", "1 bis", "hs1", "iv"): match with full alphanumeric boundaries.
	runes := []rune(cTitle)
	needle := []rune(qVol)
	nLen := len(needle)
	for i := 0; i+nLen <= len(runes); i++ {
		match := true
		for k := 0; k < nLen; k++ {
			if runes[i+k] != needle[k] {
				match = false
				break
			}
		}
		if !match {
			continue
		}
		leftOK := i == 0 || !isAlnumRune(runes[i-1])
		rightOK := i+nLen == len(runes) || !isAlnumRune(runes[i+nLen])
		if leftOK && rightOK {
			return true
		}
	}
	return false
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isAlnumRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

func hasVolumeLeftBoundary(runes []rune, start int) bool {
	if start == 0 {
		return true
	}
	prev := runes[start-1]
	if !isAlnumRune(prev) {
		// Reject second half of a range like "1-2" or "1/2" when matching "2".
		if (prev == '-' || prev == '/') && start >= 2 && unicode.IsDigit(runes[start-2]) {
			return false
		}
		return true
	}
	// Allow compact volume prefixes directly attached to digits (e.g. "t1", "t01", "v1", "n1", "no1", "vol1", "tome1").
	prefixes := []string{"tome", "vol", "no", "t", "v", "n"}
	for _, p := range prefixes {
		pr := []rune(p)
		if start >= len(pr) && string(runes[start-len(pr):start]) == p {
			before := start - len(pr)
			if before == 0 || !isAlnumRune(runes[before-1]) {
				return true
			}
		}
	}
	return false
}

func hasVolumeRightBoundary(runes []rune, end int, rejectRangeOrQualifier bool) bool {
	if end >= len(runes) {
		return true
	}
	next := runes[end]
	if isAlnumRune(next) {
		return false
	}
	if rejectRangeOrQualifier {
		if (next == '-' || next == '/') && end+1 < len(runes) && unicode.IsDigit(runes[end+1]) {
			return false
		}
		// Reject "1 bis" / "1 ter" when searching specifically for plain "1".
		rest := strings.TrimSpace(string(runes[end:]))
		for _, qual := range []string{"bis", "ter", "quater"} {
			if rest == qual || strings.HasPrefix(rest, qual+" ") {
				return false
			}
		}
	}
	return true
}

func cleanSummary(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
	for strings.Contains(s, "\n\n\n") {
		s = strings.ReplaceAll(s, "\n\n\n", "\n\n")
	}
	const maxSummaryRunes = 1600
	if utf8.RuneCountInString(s) > maxSummaryRunes {
		runes := []rune(s)
		s = strings.TrimSpace(string(runes[:maxSummaryRunes-3])) + "..."
	}
	return s
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

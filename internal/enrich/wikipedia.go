package enrich

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

type WikipediaClient struct {
	// BaseURLTemplate formats language code into base URL, e.g. "https://%s.wikipedia.org".
	BaseURLTemplate string
	HTTPClient      *http.Client
}

type wikiSummaryResp struct {
	Title       string `json:"title"`
	Description string `json:"description"`
	Extract     string `json:"extract"`
	Thumbnail   *struct {
		Source string `json:"source"`
	} `json:"thumbnail"`
	OriginalImage *struct {
		Source string `json:"source"`
	} `json:"originalimage"`
}

func (c *WikipediaClient) Search(ctx context.Context, q SearchQuery) ([]MetadataCandidate, error) {
	if c == nil {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	langs := orderedWikiLangs(q.Language)
	searchText := strings.TrimSpace(q.Title)
	if seriesName := strings.TrimSpace(q.SeriesName); seriesName != "" && !strings.Contains(strings.ToLower(searchText), strings.ToLower(seriesName)) {
		searchText = strings.TrimSpace(seriesName + " " + searchText)
	}
	if searchText == "" {
		return nil, nil
	}

	tmpl := c.BaseURLTemplate
	if tmpl == "" {
		tmpl = "https://%s.wikipedia.org"
	}

	var out []MetadataCandidate
	var lastErr error
	for _, lang := range langs {
		if err := ctx.Err(); err != nil {
			if len(out) == 0 {
				return nil, err
			}
			break
		}
		base := fmt.Sprintf(tmpl, lang)
		titles, err := c.openSearch(ctx, base, searchText)
		if err != nil {
			if lastErr == nil || isRetryableEnrichError(ctx, err) || !isRetryableEnrichError(ctx, lastErr) {
				lastErr = err
			}
			continue
		}
		if len(titles) == 0 {
			continue
		}
		for i, t := range titles {
			if i >= 2 {
				break
			}
			if err := ctx.Err(); err != nil {
				if len(out) == 0 {
					return nil, err
				}
				break
			}
			sum, err := c.fetchSummary(ctx, base, t)
			if err != nil {
				if lastErr == nil || isRetryableEnrichError(ctx, err) || !isRetryableEnrichError(ctx, lastErr) {
					lastErr = err
				}
				continue
			}
			if sum == nil || strings.TrimSpace(sum.Extract) == "" {
				continue
			}
			// Filter obvious disambiguation pages
			if strings.Contains(strings.ToLower(sum.Description), "disambiguation") ||
				strings.Contains(strings.ToLower(sum.Description), "homonymie") ||
				strings.Contains(strings.ToLower(sum.Description), "doorverwijspagina") {
				continue
			}
			cand := MetadataCandidate{
				Source:   "wikipedia_" + lang,
				Title:    truncateEnrichField(sum.Title, maxEnrichTitleRunes),
				Language: lang,
				Summary:  cleanSummary(sum.Extract),
			}
			// Only attach Wikipedia images when the article is clearly about a book/comic/album
			// (avoids grabbing unrelated Commons photos for homonyms like "Carton jaune" or "John May").
			if isLikelyBookArticle(sum.Description, sum.Extract) {
				var imgURL string
				if sum.OriginalImage != nil && sum.OriginalImage.Source != "" {
					if sanitized := sanitizeCoverURL(sum.OriginalImage.Source); sanitized != "" && !isSVGURL(sanitized) {
						imgURL = sanitized
					}
				}
				if imgURL == "" && sum.Thumbnail != nil && sum.Thumbnail.Source != "" {
					if sanitized := sanitizeCoverURL(sum.Thumbnail.Source); sanitized != "" && !isSVGURL(sanitized) {
						imgURL = sanitized
					}
				}
				if imgURL != "" {
					cand.CoverURL = imgURL
				}
			}
			out = append(out, cand)
		}
		if len(out) > 0 {
			break
		}
	}
	if err := ctx.Err(); err != nil && len(out) == 0 {
		return nil, err
	}
	if len(out) == 0 && lastErr != nil {
		return nil, lastErr
	}
	return out, nil
}

func (c *WikipediaClient) openSearch(ctx context.Context, base, query string) ([]string, error) {
	params := url.Values{}
	params.Set("action", "opensearch")
	params.Set("search", query)
	params.Set("limit", "3")
	params.Set("namespace", "0")
	params.Set("format", "json")

	endpoint := fmt.Sprintf("%s/w/api.php?%s", strings.TrimRight(base, "/"), params.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := enrichHTTPClient(c.HTTPClient).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("wikipedia opensearch HTTP %d", resp.StatusCode)
	}

	// OpenSearch returns [query, [titles], [descriptions], [urls]]
	var raw []json.RawMessage
	if err := decodeBoundedJSON(resp.Body, 512<<10, &raw); err != nil {
		return nil, err
	}
	if len(raw) < 2 {
		return nil, nil
	}
	var rawTitles []string
	if err := json.Unmarshal(raw[1], &rawTitles); err != nil {
		return nil, err
	}
	titles := make([]string, 0, min(len(rawTitles), 5))
	for _, t := range rawTitles {
		t = strings.TrimSpace(t)
		if t == "" {
			continue
		}
		titles = append(titles, t)
		if len(titles) >= 5 {
			break
		}
	}
	return titles, nil
}

func (c *WikipediaClient) fetchSummary(ctx context.Context, base, pageTitle string) (*wikiSummaryResp, error) {
	trimmed := strings.TrimSpace(pageTitle)
	if trimmed == "" || trimmed == "." || trimmed == ".." {
		return nil, fmt.Errorf("invalid wikipedia page title")
	}
	escaped := url.PathEscape(strings.ReplaceAll(trimmed, " ", "_"))
	endpoint := fmt.Sprintf("%s/api/rest_v1/page/summary/%s", strings.TrimRight(base, "/"), escaped)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := enrichHTTPClient(c.HTTPClient).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("wikipedia summary HTTP %d", resp.StatusCode)
	}

	var parsed wikiSummaryResp
	if err := decodeBoundedJSON(resp.Body, 512<<10, &parsed); err != nil {
		return nil, err
	}
	return &parsed, nil
}

func isSVGURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return strings.HasSuffix(strings.ToLower(raw), ".svg")
	}
	return strings.HasSuffix(strings.ToLower(u.Path), ".svg")
}

func orderedWikiLangs(preferred string) []string {
	preferred = strings.ToLower(strings.TrimSpace(preferred))
	defaults := []string{"fr", "en", "nl"}
	if preferred != "fr" && preferred != "en" && preferred != "nl" {
		if len(preferred) == 2 && preferred[0] >= 'a' && preferred[0] <= 'z' && preferred[1] >= 'a' && preferred[1] <= 'z' {
			return append([]string{preferred}, defaults...)
		}
		return defaults
	}
	out := []string{preferred}
	for _, d := range defaults {
		if d != preferred {
			out = append(out, d)
		}
	}
	return out
}

func isLikelyBookArticle(desc, extract string) bool {
	text := strings.ToLower(desc + " " + extract)
	keywords := []string{
		"bande dessinée", "album", "roman", "livre", "ouvrage", "essai", "manga",
		"comic", "graphic novel", "novel", "book", "non-fiction", "anthology",
		"encyclopédie", "scénario", "dessinateur", "publié", "published", "éditions",
		"stripalbum", "stripreeks", "boek", "tome", "volume",
	}
	for _, kw := range keywords {
		if strings.Contains(text, kw) {
			return true
		}
	}
	return false
}

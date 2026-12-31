package enrich

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

type GoogleBooksClient struct {
	BaseURL    string
	HTTPClient *http.Client
}

type gbVolumesResponse struct {
	Items []struct {
		ID         string `json:"id"`
		VolumeInfo struct {
			Title               string   `json:"title"`
			Subtitle            string   `json:"subtitle"`
			Authors             []string `json:"authors"`
			Publisher           string   `json:"publisher"`
			PublishedDate       string   `json:"publishedDate"`
			Description         string   `json:"description"`
			PageCount           int      `json:"pageCount"`
			Language            string   `json:"language"`
			IndustryIdentifiers []struct {
				Type       string `json:"type"`
				Identifier string `json:"identifier"`
			} `json:"industryIdentifiers"`
			ImageLinks struct {
				SmallThumbnail string `json:"smallThumbnail"`
				Thumbnail      string `json:"thumbnail"`
				Small          string `json:"small"`
				Medium         string `json:"medium"`
				Large          string `json:"large"`
			} `json:"imageLinks"`
		} `json:"volumeInfo"`
	} `json:"items"`
}

func (c *GoogleBooksClient) Search(ctx context.Context, q SearchQuery) ([]MetadataCandidate, error) {
	if c == nil {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	base := strings.TrimRight(c.BaseURL, "/")
	if base == "" {
		base = "https://www.googleapis.com"
	}

	var terms []string
	if isbn := cleanISBN(q.ISBN); isbn != "" {
		terms = append(terms, "isbn:"+isbn)
	} else {
		if t := cleanSearchTitle(q.Title); t != "" {
			if s := strings.TrimSpace(q.SeriesName); s != "" && !strings.Contains(strings.ToLower(t), strings.ToLower(s)) {
				terms = append(terms, fmt.Sprintf(`"%s" %s`, s, t))
			} else {
				terms = append(terms, t)
			}
		} else if s := strings.TrimSpace(q.SeriesName); s != "" {
			terms = append(terms, fmt.Sprintf(`"%s"`, s))
		}
		if v := strings.TrimSpace(q.VolumeNumber); v != "" {
			terms = append(terms, v)
		}
		if a := primaryAuthor(q.Author); a != "" {
			terms = append(terms, fmt.Sprintf(`inauthor:"%s"`, a))
		}
	}
	if len(terms) == 0 {
		return nil, nil
	}

	params := url.Values{}
	params.Set("q", strings.Join(terms, " "))
	params.Set("maxResults", "6")
	params.Set("printType", "books")
	if lang := strings.ToLower(strings.TrimSpace(q.Language)); len(lang) == 2 && lang[0] >= 'a' && lang[0] <= 'z' && lang[1] >= 'a' && lang[1] <= 'z' {
		params.Set("langRestrict", lang)
	}

	endpoint := fmt.Sprintf("%s/books/v1/volumes?%s", base, params.Encode())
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
		return nil, fmt.Errorf("google books HTTP %d", resp.StatusCode)
	}

	var parsed gbVolumesResponse
	if err := decodeBoundedJSON(resp.Body, 2<<20, &parsed); err != nil {
		return nil, err
	}

	var out []MetadataCandidate
	for _, item := range parsed.Items {
		if len(out) >= maxEnrichCandidatesPerSource {
			break
		}
		vi := item.VolumeInfo
		title := truncateEnrichField(vi.Title, maxEnrichTitleRunes)
		if title == "" {
			continue
		}
		cand := MetadataCandidate{
			Source:    "google_books",
			Title:     title,
			Subtitle:  truncateEnrichField(vi.Subtitle, maxEnrichTitleRunes),
			Authors:   truncateEnrichField(strings.Join(vi.Authors, ", "), maxEnrichMetaRunes),
			Publisher: truncateEnrichField(vi.Publisher, maxEnrichMetaRunes),
			Language:  strings.ToLower(truncateEnrichField(vi.Language, maxEnrichLangRunes)),
			Summary:   cleanSummary(vi.Description),
		}
		pubDate := strings.TrimSpace(vi.PublishedDate)
		if len(pubDate) >= 4 {
			if yr, err := strconv.Atoi(pubDate[:4]); err == nil && yr > 1000 && yr < 2100 {
				cand.PublishedYear = &yr
			}
		}
		if vi.PageCount > 0 && vi.PageCount <= maxEnrichPageCount {
			pc := vi.PageCount
			cand.PageCount = &pc
		}
		for _, id := range vi.IndustryIdentifiers {
			switch id.Type {
			case "ISBN_13":
				if v := cleanISBN(id.Identifier); len(v) == 13 && cand.ISBN13 == "" {
					cand.ISBN13 = v
				}
			case "ISBN_10":
				if v := cleanISBN(id.Identifier); len(v) == 10 && cand.ISBN10 == "" {
					cand.ISBN10 = v
				}
			}
		}
		cand.CoverURL = sanitizeCoverURL(normalizeGoogleCoverURL(firstNonEmpty(
			vi.ImageLinks.Large,
			vi.ImageLinks.Medium,
			vi.ImageLinks.Small,
			vi.ImageLinks.Thumbnail,
			vi.ImageLinks.SmallThumbnail,
		)))
		out = append(out, cand)
	}
	return out, nil
}

func normalizeGoogleCoverURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "http://books.google.") {
		raw = "https://" + strings.TrimPrefix(raw, "http://")
	}
	raw = strings.ReplaceAll(raw, "&edge=curl", "")
	return raw
}

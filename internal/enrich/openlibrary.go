package enrich

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
)

type OpenLibraryClient struct {
	BaseURL      string
	CoverBaseURL string
	HTTPClient   *http.Client
}

type olSearchResponse struct {
	Docs []struct {
		Title            string   `json:"title"`
		AuthorName       []string `json:"author_name"`
		Publisher        []string `json:"publisher"`
		FirstPublishYear int      `json:"first_publish_year"`
		ISBN             []string `json:"isbn"`
		CoverI           int      `json:"cover_i"`
		Key              string   `json:"key"`
		Language         []string `json:"language"`
		NumberOfPages    int      `json:"number_of_pages_median"`
	} `json:"docs"`
}

type olEdition struct {
	Title         string   `json:"title"`
	Subtitle      string   `json:"subtitle"`
	Publishers    []string `json:"publishers"`
	PublishDate   string   `json:"publish_date"`
	NumberOfPages int      `json:"number_of_pages"`
	Covers        []int    `json:"covers"`
	ISBN10        []string `json:"isbn_10"`
	ISBN13        []string `json:"isbn_13"`
	Description   any      `json:"description"`
	Works         []struct {
		Key string `json:"key"`
	} `json:"works"`
}

type olWork struct {
	Description any `json:"description"`
}

func (c *OpenLibraryClient) Search(ctx context.Context, q SearchQuery) ([]MetadataCandidate, error) {
	if c == nil {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	base := strings.TrimRight(c.BaseURL, "/")
	if base == "" {
		base = "https://openlibrary.org"
	}
	coverBase := strings.TrimRight(c.CoverBaseURL, "/")
	if coverBase == "" {
		coverBase = "https://covers.openlibrary.org"
	}

	var isbnErr error
	if isbn := cleanISBN(q.ISBN); isbn != "" {
		cand, err := c.fetchByISBN(ctx, base, coverBase, isbn)
		if err == nil && cand != nil {
			if cand.CoverURL != "" {
				return []MetadataCandidate{*cand}, nil
			}
			// Keep ISBN metadata match, and also run search to try finding a cover_i hit.
			var out []MetadataCandidate
			out = append(out, *cand)
			if ctx.Err() == nil {
				if searchCands, sErr := c.searchDocs(ctx, base, coverBase, q); sErr == nil {
					out = append(out, searchCands...)
				}
			}
			return out, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		isbnErr = err
	}

	cands, err := c.searchDocs(ctx, base, coverBase, q)
	if ctxErr := ctx.Err(); ctxErr != nil && len(cands) == 0 {
		return nil, ctxErr
	}
	if len(cands) == 0 && isbnErr != nil && isRetryableEnrichError(ctx, isbnErr) && (err == nil || !isRetryableEnrichError(ctx, err)) {
		return nil, isbnErr
	}
	return cands, err
}

func (c *OpenLibraryClient) searchDocs(ctx context.Context, base, coverBase string, q SearchQuery) ([]MetadataCandidate, error) {
	cleanedTitle := cleanSearchTitle(q.Title)
	queryTitle := cleanedTitle
	seriesName := strings.TrimSpace(q.SeriesName)
	if seriesName != "" && !strings.Contains(strings.ToLower(queryTitle), strings.ToLower(seriesName)) {
		queryTitle = strings.TrimSpace(seriesName + " " + queryTitle)
	}
	if queryTitle == "" {
		return nil, nil
	}

	// Prefer free-form `q=` (with primary author) over strict `title=` + multi-author `author=`,
	// falling back to title/series only when needed.
	queries := []string{}
	author := primaryAuthor(q.Author)
	if author != "" {
		queries = append(queries, queryTitle+" "+author)
	}
	queries = append(queries, queryTitle)
	if seriesName != "" && strings.TrimSpace(q.VolumeNumber) != "" {
		queries = append(queries, strings.TrimSpace(seriesName+" tome "+strings.TrimSpace(q.VolumeNumber)))
	}

	for _, term := range queries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		params := url.Values{}
		params.Set("q", term)
		params.Set("limit", "5")
		params.Set("fields", "title,author_name,publisher,first_publish_year,isbn,cover_i,key,language,number_of_pages_median")

		endpoint := fmt.Sprintf("%s/search.json?%s", base, params.Encode())
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", userAgent)

		resp, err := enrichHTTPClient(c.HTTPClient).Do(req)
		if err != nil {
			return nil, err
		}

		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return nil, fmt.Errorf("openlibrary HTTP %d", resp.StatusCode)
		}

		var parsed olSearchResponse
		err = decodeBoundedJSON(resp.Body, 2<<20, &parsed)
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		if len(parsed.Docs) == 0 {
			continue
		}

		type workFetch struct {
			outIdx  int
			workKey string
		}
		var out []MetadataCandidate
		var workFetches []workFetch
		for idx, doc := range parsed.Docs {
			if len(out) >= maxEnrichCandidatesPerSource {
				break
			}
			title := truncateEnrichField(doc.Title, maxEnrichTitleRunes)
			if title == "" {
				continue
			}
			cand := MetadataCandidate{
				Source:  "open_library",
				Title:   title,
				Authors: truncateEnrichField(strings.Join(doc.AuthorName, ", "), maxEnrichMetaRunes),
			}
			if len(doc.Publisher) > 0 {
				cand.Publisher = truncateEnrichField(doc.Publisher[0], maxEnrichMetaRunes)
			}
			if doc.FirstPublishYear > 1000 && doc.FirstPublishYear < 2100 {
				yr := doc.FirstPublishYear
				cand.PublishedYear = &yr
			}
			if doc.NumberOfPages > 0 && doc.NumberOfPages <= maxEnrichPageCount {
				pc := doc.NumberOfPages
				cand.PageCount = &pc
			}
			for _, code := range doc.ISBN {
				cISBN := cleanISBN(code)
				if len(cISBN) == 13 && cand.ISBN13 == "" {
					cand.ISBN13 = cISBN
				} else if len(cISBN) == 10 && cand.ISBN10 == "" {
					cand.ISBN10 = cISBN
				}
			}
			if doc.CoverI > 0 {
				cand.CoverURL = sanitizeCoverURL(fmt.Sprintf("%s/b/id/%d-L.jpg?default=false", coverBase, doc.CoverI))
			} else if cand.ISBN13 != "" {
				cand.CoverURL = sanitizeCoverURL(fmt.Sprintf("%s/b/isbn/%s-L.jpg?default=false", coverBase, cand.ISBN13))
			}
			outIdx := len(out)
			out = append(out, cand)
			// Fetch work descriptions concurrently for the top 2 hits to stay fast and polite.
			if idx < 2 && strings.HasPrefix(doc.Key, "/works/") {
				workFetches = append(workFetches, workFetch{outIdx: outIdx, workKey: doc.Key})
			}
		}
		if len(out) == 0 {
			continue
		}
		if len(workFetches) > 0 {
			var wg sync.WaitGroup
			for _, wf := range workFetches {
				wg.Add(1)
				go func(slot int, key string) {
					defer wg.Done()
					out[slot].Summary = c.fetchWorkDescription(ctx, base, key)
				}(wf.outIdx, wf.workKey)
			}
			wg.Wait()
		}
		return out, nil
	}
	return nil, nil
}

func (c *OpenLibraryClient) fetchByISBN(ctx context.Context, base, coverBase, isbn string) (*MetadataCandidate, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/isbn/%s.json", base, isbn), nil)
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
		return nil, fmt.Errorf("openlibrary isbn HTTP %d", resp.StatusCode)
	}

	var ed olEdition
	if err := decodeBoundedJSON(resp.Body, 1<<20, &ed); err != nil {
		return nil, err
	}

	cand := &MetadataCandidate{
		Source:   "open_library",
		Title:    truncateEnrichField(ed.Title, maxEnrichTitleRunes),
		Subtitle: truncateEnrichField(ed.Subtitle, maxEnrichTitleRunes),
		Summary:  extractOLDescription(ed.Description),
	}
	if len(ed.Publishers) > 0 {
		cand.Publisher = truncateEnrichField(ed.Publishers[0], maxEnrichMetaRunes)
	}
	if ed.NumberOfPages > 0 && ed.NumberOfPages <= maxEnrichPageCount {
		pc := ed.NumberOfPages
		cand.PageCount = &pc
	}
	for _, raw := range ed.ISBN13 {
		if v := cleanISBN(raw); len(v) == 13 {
			cand.ISBN13 = v
			break
		}
	}
	if cand.ISBN13 == "" && len(isbn) == 13 {
		cand.ISBN13 = isbn
	}
	for _, raw := range ed.ISBN10 {
		if v := cleanISBN(raw); len(v) == 10 {
			cand.ISBN10 = v
			break
		}
	}
	if cand.ISBN10 == "" && len(isbn) == 10 {
		cand.ISBN10 = isbn
	}
	if yr := extractYear(ed.PublishDate); yr != nil {
		cand.PublishedYear = yr
	}
	for _, cid := range ed.Covers {
		if cid > 0 {
			cand.CoverURL = sanitizeCoverURL(fmt.Sprintf("%s/b/id/%d-L.jpg?default=false", coverBase, cid))
			break
		}
	}
	if cand.CoverURL == "" {
		cand.CoverURL = sanitizeCoverURL(fmt.Sprintf("%s/b/isbn/%s-L.jpg?default=false", coverBase, isbn))
	}
	if cand.Summary == "" && len(ed.Works) > 0 && ctx.Err() == nil {
		cand.Summary = c.fetchWorkDescription(ctx, base, ed.Works[0].Key)
	}
	return cand, nil
}

func (c *OpenLibraryClient) fetchWorkDescription(ctx context.Context, base, workKey string) string {
	workKey = strings.TrimSpace(workKey)
	if !strings.HasPrefix(workKey, "/works/") || strings.Contains(workKey, "..") {
		return ""
	}
	id := strings.TrimPrefix(workKey, "/works/")
	if id == "" || len(id) > 128 || strings.ContainsAny(id, "/\\%?#@^ \t\r\n") {
		return ""
	}
	for _, r := range id {
		if r <= 0x20 || r == 0x7f {
			return ""
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+workKey+".json", nil)
	if err != nil {
		return ""
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := enrichHTTPClient(c.HTTPClient).Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	var wk olWork
	if err := decodeBoundedJSON(resp.Body, 512<<10, &wk); err != nil {
		return ""
	}
	return extractOLDescription(wk.Description)
}

func extractOLDescription(v any) string {
	switch t := v.(type) {
	case string:
		return cleanSummary(t)
	case map[string]any:
		if val, ok := t["value"].(string); ok {
			return cleanSummary(val)
		}
	}
	return ""
}

func extractYear(s string) *int {
	for _, tok := range strings.FieldsFunc(s, func(r rune) bool { return r < '0' || r > '9' }) {
		if len(tok) == 4 {
			if yr, err := strconv.Atoi(tok); err == nil && yr > 1000 && yr < 2100 {
				return &yr
			}
		}
	}
	return nil
}

package enrich

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

var (
	htmlTagRe    = regexp.MustCompile(`<[^>]+>`)
	copySuffixRe = regexp.MustCompile(`(?i)\s*\((?:copy\s*\d+|partiel|partially obscured)\)\s*$`)
	tomePrefixRe = regexp.MustCompile(`(?i)\s*[-–:]\s*(?:tome|livre|acte|vol\.?)\s*\d+(?:\s*[-–:]\s*|\s*$)`)
	appleArtSzRe = regexp.MustCompile(`/\d+x\d+bb(\.[a-z]+)$`)
)

// AppleBooksClient queries the public iTunes / Apple Books Search API for book & BD metadata and artwork.
type AppleBooksClient struct {
	BaseURL    string
	HTTPClient *http.Client
}

type appleSearchResponse struct {
	ResultCount int `json:"resultCount"`
	Results     []struct {
		TrackName     string   `json:"trackName"`
		ArtistName    string   `json:"artistName"`
		Description   string   `json:"description"`
		ArtworkURL100 string   `json:"artworkUrl100"`
		ArtworkURL60  string   `json:"artworkUrl60"`
		ReleaseDate   string   `json:"releaseDate"`
		Genres        []string `json:"genres"`
	} `json:"results"`
}

func (c *AppleBooksClient) Search(ctx context.Context, q SearchQuery) ([]MetadataCandidate, error) {
	if c == nil {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	base := strings.TrimRight(c.BaseURL, "/")
	if base == "" {
		base = "https://itunes.apple.com"
	}

	country := appleCountry(q.Language)
	queries := buildAppleQueries(q)
	if len(queries) == 0 {
		return nil, nil
	}

	var out []MetadataCandidate
	for _, term := range queries {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		cands, err := c.runSearch(ctx, base, country, q.Language, term)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return out, ctxErr
			}
			return out, err
		}
		if len(cands) > 0 {
			out = append(out, cands...)
			break
		}
	}
	return out, nil
}

func (c *AppleBooksClient) runSearch(ctx context.Context, base, country, langHint, term string) ([]MetadataCandidate, error) {
	params := url.Values{}
	params.Set("media", "ebook")
	params.Set("country", country)
	params.Set("limit", "5")
	params.Set("term", term)

	endpoint := fmt.Sprintf("%s/search?%s", base, params.Encode())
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
		return nil, fmt.Errorf("apple books HTTP %d", resp.StatusCode)
	}

	var parsed appleSearchResponse
	if err := decodeBoundedJSON(resp.Body, 2<<20, &parsed); err != nil {
		return nil, err
	}

	var out []MetadataCandidate
	for _, item := range parsed.Results {
		if len(out) >= maxEnrichCandidatesPerSource {
			break
		}
		title := truncateEnrichField(item.TrackName, maxEnrichTitleRunes)
		if title == "" {
			continue
		}
		cand := MetadataCandidate{
			Source:   "apple_books",
			Title:    title,
			Authors:  truncateEnrichField(item.ArtistName, maxEnrichMetaRunes),
			Language: strings.ToLower(truncateEnrichField(langHint, maxEnrichLangRunes)),
			Summary:  cleanAppleDescription(item.Description),
			CoverURL: sanitizeCoverURL(upgradeAppleArtwork(firstNonEmpty(item.ArtworkURL100, item.ArtworkURL60))),
		}
		releaseDate := strings.TrimSpace(item.ReleaseDate)
		if len(releaseDate) >= 4 {
			if yr, err := strconv.Atoi(releaseDate[:4]); err == nil && yr > 1000 && yr < 2100 {
				cand.PublishedYear = &yr
			}
		}
		out = append(out, cand)
	}
	return out, nil
}

func appleCountry(lang string) string {
	switch strings.ToLower(strings.TrimSpace(lang)) {
	case "en":
		return "us"
	case "nl":
		return "nl"
	case "es":
		return "es"
	default:
		return "fr"
	}
}

func buildAppleQueries(q SearchQuery) []string {
	title := cleanSearchTitle(q.Title)
	series := strings.TrimSpace(q.SeriesName)
	author := primaryAuthor(q.Author)
	vol := strings.TrimSpace(q.VolumeNumber)

	var baseTerm string
	if series != "" && title != "" {
		if strings.Contains(strings.ToLower(title), strings.ToLower(series)) {
			baseTerm = title
		} else {
			baseTerm = series + " " + title
		}
	} else {
		baseTerm = firstNonEmpty(title, series)
	}
	if baseTerm == "" {
		return nil
	}

	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		s = strings.Join(strings.Fields(s), " ")
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}

	if author != "" {
		add(baseTerm + " " + author)
	}
	add(baseTerm)
	if series != "" && vol != "" {
		if author != "" {
			add(series + " tome " + vol + " " + author)
		}
		add(series + " tome " + vol)
	}
	return out
}

func cleanSearchTitle(t string) string {
	t = strings.TrimSpace(t)
	t = copySuffixRe.ReplaceAllString(t, "")
	t = tomePrefixRe.ReplaceAllString(t, " ")
	return strings.Join(strings.Fields(t), " ")
}

func primaryAuthor(authors string) string {
	authors = strings.TrimSpace(authors)
	if authors == "" {
		return ""
	}
	parts := strings.Split(authors, ",")
	first := strings.TrimSpace(parts[0])
	// Ignore placeholder author strings like "Collectif"
	if strings.EqualFold(first, "collectif") {
		return ""
	}
	return first
}

func upgradeAppleArtwork(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	return appleArtSzRe.ReplaceAllString(raw, "/600x600bb$1")
}

func cleanAppleDescription(s string) string {
	s = strings.ReplaceAll(s, "<br />", "\n")
	s = strings.ReplaceAll(s, "<br/>", "\n")
	s = strings.ReplaceAll(s, "<br>", "\n")
	s = strings.ReplaceAll(s, "</p>", "\n\n")
	s = htmlTagRe.ReplaceAllString(s, "")
	return cleanSummary(s)
}

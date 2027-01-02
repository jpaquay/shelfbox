package db

import (
	"math"
	"net/url"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// CoverURLForItem builds the item cover API URL, appending a short content-hash version
// query parameter for content-addressed shared covers so immutable caching never serves stale artwork.
func CoverURLForItem(itemID, coverPath string) string {
	if coverPath == "" || itemID == "" {
		return ""
	}
	base := "/api/items/" + url.PathEscape(itemID) + "/cover"
	if strings.HasPrefix(coverPath, "shared:") {
		rawName := strings.ReplaceAll(strings.TrimPrefix(coverPath, "shared:"), `\`, `/`)
		name := path.Base(rawName)
		if name == "." || name == ".." || name == "/" {
			return base
		}
		hash := strings.TrimSuffix(name, filepath.Ext(name))
		if len(hash) >= 12 {
			end := 12
			if !utf8.ValidString(hash[:end]) {
				if end < len(hash) {
					for end > 0 && !utf8.RuneStart(hash[end]) {
						end--
					}
				} else {
					for end > 0 {
						r, size := utf8.DecodeLastRuneInString(hash[:end])
						if r != utf8.RuneError || size != 1 {
							break
						}
						end--
					}
				}
			}
			if end == 0 {
				return base
			}
			return base + "?v=" + url.QueryEscape(hash[:end])
		}
		if hash != "" && hash != "." && hash != ".." {
			return base + "?v=" + url.QueryEscape(hash)
		}
	}
	return base
}

func foldLatin(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range strings.ToLower(s) {
		switch r {
		case 'à', 'á', 'â', 'ã', 'ä', 'å':
			b.WriteByte('a')
		case 'æ':
			b.WriteString("ae")
		case 'ç':
			b.WriteByte('c')
		case 'è', 'é', 'ê', 'ë':
			b.WriteByte('e')
		case 'ì', 'í', 'î', 'ï':
			b.WriteByte('i')
		case 'ñ':
			b.WriteByte('n')
		case 'ò', 'ó', 'ô', 'õ', 'ö', 'ø':
			b.WriteByte('o')
		case 'œ':
			b.WriteString("oe")
		case 'ù', 'ú', 'û', 'ü':
			b.WriteByte('u')
		case 'ý', 'ÿ':
			b.WriteByte('y')
		case 'ß':
			b.WriteString("ss")
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

const (
	maxSearchQueryBytes  = 200
	maxSearchQueryTokens = 12

	maxItemTitleRunes   = 500
	maxItemMetaRunes    = 500
	maxItemSummaryRunes = 4096
	maxItemNotesRunes   = 16384
)

func truncateRunes(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return strings.TrimSpace(string(runes[:maxRunes]))
}

func boundedSearchTerms(q string) []string {
	q = strings.ToValidUTF8(strings.TrimSpace(q), " ")
	if len(q) > maxSearchQueryBytes {
		b := q[:maxSearchQueryBytes]
		// Trim only a trailing incomplete multi-byte UTF-8 sequence.
		for len(b) > 0 {
			r, size := utf8.DecodeLastRuneInString(b)
			if r != utf8.RuneError || size != 1 {
				break
			}
			b = b[:len(b)-1]
		}
		q = b
	}
	var cleaned strings.Builder
	cleaned.Grow(len(q))
	for _, r := range q {
		if r == '"' {
			continue
		}
		if r < 0x20 || r == 0x7f {
			cleaned.WriteByte(' ')
			continue
		}
		cleaned.WriteRune(r)
	}
	rawFields := strings.Fields(cleaned.String())
	if len(rawFields) == 0 {
		return nil
	}
	seen := make(map[string]bool, min(len(rawFields), maxSearchQueryTokens))
	var out []string
	for _, f := range rawFields {
		f = strings.TrimSpace(f)
		if f == "" || !hasAlnum(f) {
			continue
		}
		if len(rawFields) > 4 && utf8.RuneCountInString(f) < 2 {
			continue
		}
		low := strings.ToLower(f)
		if seen[low] {
			continue
		}
		seen[low] = true
		out = append(out, f)
		if len(out) >= maxSearchQueryTokens {
			break
		}
	}
	return out
}

func sanitizeFTSQuery(q string) string {
	fields := boundedSearchTerms(q)
	if len(fields) == 0 {
		return ""
	}
	terms := make([]string, 0, len(fields))
	for _, f := range fields {
		terms = append(terms, `"`+f+`"*`)
	}
	return strings.Join(terms, " AND ")
}

func hasAlnum(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

const (
	// DefaultListItemsLimit is used when ItemFilter.Limit is unset or non-positive.
	DefaultListItemsLimit = 200
	// MaxListItemsLimit bounds ItemFilter.Limit and ListItemsNeedingEnrichment queries.
	MaxListItemsLimit = 2000
	// MaxListScanSessionsLimit bounds ListScanSessions queries.
	MaxListScanSessionsLimit = 200
	maxLabelNameRunes        = 100
)

func normalizeListLimit(limit int) int {
	if limit <= 0 {
		return DefaultListItemsLimit
	}
	if limit > MaxListItemsLimit {
		return MaxListItemsLimit
	}
	return limit
}

func normalizeListOffset(offset int) int {
	if offset < 0 {
		return 0
	}
	return offset
}

func normalizeSortOrder(sortBy string) string {
	return strings.ToLower(strings.TrimSpace(sortBy))
}

func normalizeReadingStatusValue(v string) string {
	return normalizeReadingStatus(v)
}

func buildLocationTree(locs []Location) []Location {
	byID := make(map[string]*Location, len(locs))
	children := make(map[string][]string)

	for i := range locs {
		byID[locs[i].ID] = &locs[i]
		if locs[i].ParentID != "" {
			children[locs[i].ParentID] = append(children[locs[i].ParentID], locs[i].ID)
		}
	}

	var calcTotal func(id string, seen map[string]bool) int
	calcTotal = func(id string, seen map[string]bool) int {
		if seen[id] {
			return 0
		}
		seen[id] = true
		loc := byID[id]
		if loc == nil {
			return 0
		}
		total := loc.DirectCount
		for _, cid := range children[id] {
			total += calcTotal(cid, seen)
		}
		return total
	}

	buildPath := func(id string) string {
		var parts []string
		cur := id
		seen := make(map[string]bool)
		for cur != "" && !seen[cur] {
			seen[cur] = true
			loc := byID[cur]
			if loc == nil {
				break
			}
			parts = append(parts, loc.Name)
			cur = loc.ParentID
		}
		for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
			parts[i], parts[j] = parts[j], parts[i]
		}
		return strings.Join(parts, " › ")
	}

	for i := range locs {
		locs[i].Path = buildPath(locs[i].ID)
		locs[i].TotalCount = calcTotal(locs[i].ID, make(map[string]bool))
	}

	sort.SliceStable(locs, func(i, j int) bool {
		pi := strings.ToLower(locs[i].Path)
		pj := strings.ToLower(locs[j].Path)
		if pi != pj {
			return pi < pj
		}
		return locs[i].ID < locs[j].ID
	})
	return locs
}

func collectSubtreeIDs(locs []Location, rootID string) ([]string, bool) {
	children := make(map[string][]string)
	exists := false
	for _, l := range locs {
		if l.ID == rootID {
			exists = true
		}
		if l.ParentID != "" {
			children[l.ParentID] = append(children[l.ParentID], l.ID)
		}
	}
	if !exists {
		return nil, false
	}

	var result []string
	queue := []string{rootID}
	seen := map[string]bool{rootID: true}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		result = append(result, cur)
		for _, ch := range children[cur] {
			if !seen[ch] {
				seen[ch] = true
				queue = append(queue, ch)
			}
		}
	}
	return result, true
}

func computeSeriesMetrics(sr *Series, items []Item, includeItems bool) {
	sortItems(items, "series_asc")
	sr.OwnedVolumes = []int{}
	sr.WishlistVolumes = []int{}
	sr.MissingVolumes = []int{}
	sr.OwnedCount = 0
	sr.WishlistCount = 0
	sr.CoverItemID = ""
	sr.CoverURL = ""

	ownedSet := make(map[int]bool)
	wishlistSet := make(map[int]bool)
	maxVol := 0

	for _, it := range items {
		if sr.CoverItemID == "" && it.CoverPath != "" {
			sr.CoverItemID = it.ID
			sr.CoverURL = it.CoverURL
		}
		isWhole := false
		volInt := 0
		if it.VolumeNumSort != nil {
			v := *it.VolumeNumSort
			if !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 1 && v <= 1_000_000 && v == math.Floor(v) {
				isWhole = true
				volInt = int(v)
			}
		}
		if it.ReadingStatus == "wishlist" {
			sr.WishlistCount++
			if isWhole {
				wishlistSet[volInt] = true
				if volInt > maxVol {
					maxVol = volInt
				}
			}
		} else {
			sr.OwnedCount++
			if isWhole {
				ownedSet[volInt] = true
				if volInt > maxVol {
					maxVol = volInt
				}
			}
		}
	}

	for v := range ownedSet {
		sr.OwnedVolumes = append(sr.OwnedVolumes, v)
	}
	sort.Ints(sr.OwnedVolumes)

	for v := range wishlistSet {
		sr.WishlistVolumes = append(sr.WishlistVolumes, v)
	}
	sort.Ints(sr.WishlistVolumes)

	sr.MaxVolume = maxVol
	upper := maxVol
	if sr.ExpectedTotal != nil && *sr.ExpectedTotal > upper {
		upper = *sr.ExpectedTotal
	}
	if upper > 0 && upper <= 500 {
		for v := 1; v <= upper; v++ {
			if !ownedSet[v] {
				sr.MissingVolumes = append(sr.MissingVolumes, v)
			}
		}
	}

	if includeItems {
		sr.Items = items
	}
}

func matchesSearchTokens(it Item, query string) bool {
	fields := boundedSearchTerms(query)
	if len(fields) == 0 {
		return true
	}
	hay := foldLatin(strings.Join([]string{
		it.Title,
		it.Subtitle,
		it.SeriesName,
		it.Authors,
		it.Illustrators,
		it.Publisher,
		it.ISBN10,
		it.ISBN13,
		it.Summary,
		it.Notes,
	}, " "))
	for _, tok := range fields {
		tok = foldLatin(strings.TrimSpace(tok))
		if tok == "" || !hasAlnum(tok) {
			continue
		}
		if !strings.Contains(hay, tok) {
			return false
		}
	}
	return true
}

func sortItems(items []Item, sortBy string) {
	switch normalizeSortOrder(sortBy) {
	case "title_asc":
		sort.SliceStable(items, func(i, j int) bool {
			ti := strings.ToLower(items[i].Title)
			tj := strings.ToLower(items[j].Title)
			if ti != tj {
				return ti < tj
			}
			return items[i].ID < items[j].ID
		})
	case "series_asc":
		sort.SliceStable(items, func(i, j int) bool {
			aEmpty := items[i].SeriesName == ""
			bEmpty := items[j].SeriesName == ""
			if aEmpty != bEmpty {
				return !aEmpty
			}
			sa := strings.ToLower(items[i].SeriesName)
			sb := strings.ToLower(items[j].SeriesName)
			if sa != sb {
				return sa < sb
			}
			va := 999999.0
			if items[i].VolumeNumSort != nil && !math.IsNaN(*items[i].VolumeNumSort) && !math.IsInf(*items[i].VolumeNumSort, 0) {
				va = *items[i].VolumeNumSort
			}
			vb := 999999.0
			if items[j].VolumeNumSort != nil && !math.IsNaN(*items[j].VolumeNumSort) && !math.IsInf(*items[j].VolumeNumSort, 0) {
				vb = *items[j].VolumeNumSort
			}
			if va != vb {
				return va < vb
			}
			ti := strings.ToLower(items[i].Title)
			tj := strings.ToLower(items[j].Title)
			if ti != tj {
				return ti < tj
			}
			return items[i].ID < items[j].ID
		})
	case "year_desc":
		sort.SliceStable(items, func(i, j int) bool {
			ya := 0
			if items[i].PublishedYear != nil {
				ya = *items[i].PublishedYear
			}
			yb := 0
			if items[j].PublishedYear != nil {
				yb = *items[j].PublishedYear
			}
			if ya != yb {
				return ya > yb
			}
			ti := strings.ToLower(items[i].Title)
			tj := strings.ToLower(items[j].Title)
			if ti != tj {
				return ti < tj
			}
			return items[i].ID < items[j].ID
		})
	case "created_desc":
		sort.SliceStable(items, func(i, j int) bool {
			if items[i].CreatedAt != items[j].CreatedAt {
				return items[i].CreatedAt > items[j].CreatedAt
			}
			return items[i].ID < items[j].ID
		})
	default: // updated_desc
		sort.SliceStable(items, func(i, j int) bool {
			if items[i].UpdatedAt != items[j].UpdatedAt {
				return items[i].UpdatedAt > items[j].UpdatedAt
			}
			return items[i].ID < items[j].ID
		})
	}
}

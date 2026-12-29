package db

import (
	"math"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
)

// CoverURLForItem builds the item cover API URL, appending a short content-hash version
// query parameter for content-addressed shared covers so immutable caching never serves stale artwork.
func CoverURLForItem(itemID, coverPath string) string {
	itemID = strings.TrimSpace(itemID)
	coverPath = strings.TrimSpace(coverPath)
	if coverPath == "" || itemID == "" {
		return ""
	}
	base := "/api/items/" + url.PathEscape(itemID) + "/cover"
	if strings.HasPrefix(coverPath, "shared:") {
		name := filepath.Base(strings.TrimPrefix(coverPath, "shared:"))
		hash := strings.TrimSuffix(name, filepath.Ext(name))
		if hash == "" || hash == "." || hash == ".." {
			return base
		}
		if len(hash) >= 12 {
			return base + "?v=" + url.QueryEscape(hash[:12])
		}
		return base + "?v=" + url.QueryEscape(hash)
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

func hasAlnum(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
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

	sort.Slice(locs, func(i, j int) bool {
		return strings.ToLower(locs[i].Path) < strings.ToLower(locs[j].Path)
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
		if it.VolumeNumSort != nil && !math.IsNaN(*it.VolumeNumSort) && !math.IsInf(*it.VolumeNumSort, 0) &&
			*it.VolumeNumSort >= 1 && *it.VolumeNumSort <= 1_000_000 && *it.VolumeNumSort == math.Floor(*it.VolumeNumSort) {
			isWhole = true
			volInt = int(*it.VolumeNumSort)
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
	fields := strings.Fields(strings.TrimSpace(query))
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
		tok = strings.ReplaceAll(tok, `"`, "")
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
	switch sortBy {
	case "title_asc":
		sort.SliceStable(items, func(i, j int) bool {
			return strings.ToLower(items[i].Title) < strings.ToLower(items[j].Title)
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
			if items[i].VolumeNumSort != nil {
				va = *items[i].VolumeNumSort
			}
			vb := 999999.0
			if items[j].VolumeNumSort != nil {
				vb = *items[j].VolumeNumSort
			}
			if va != vb {
				return va < vb
			}
			return strings.ToLower(items[i].Title) < strings.ToLower(items[j].Title)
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
			return strings.ToLower(items[i].Title) < strings.ToLower(items[j].Title)
		})
	case "created_desc":
		sort.SliceStable(items, func(i, j int) bool {
			return items[i].CreatedAt > items[j].CreatedAt
		})
	default: // updated_desc
		sort.SliceStable(items, func(i, j int) bool {
			return items[i].UpdatedAt > items[j].UpdatedAt
		})
	}
}

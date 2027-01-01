package vision

import (
	"regexp"
	"sort"
	"strings"
	"unicode"
)

var (
	nonAlnumRe    = regexp.MustCompile(`[^a-z0-9]+`)
	volPrefixRe   = regexp.MustCompile(`\b(?:tome|vol|volume|t|n|no|num|numero|episode|cycle)\b`)
	compactHSRe   = regexp.MustCompile(`\bhs(\d+)\b`)
	compactQualRe = regexp.MustCompile(`(\d+)(bis|ter|quater)\b`)
	digitsRe      = regexp.MustCompile(`\d+`)
	romanToNum    = map[string]string{
		"i": "1", "ii": "2", "iii": "3", "iv": "4", "v": "5",
		"vi": "6", "vii": "7", "viii": "8", "ix": "9", "x": "10",
		"xi": "11", "xii": "12", "xiii": "13", "xiv": "14", "xv": "15",
		"xvi": "16", "xvii": "17", "xviii": "18", "xix": "19", "xx": "20",
	}
	stopWords = map[string]bool{
		"le": true, "la": true, "les": true, "de": true, "du": true, "des": true,
		"d": true, "l": true, "et": true, "tome": true, "vol": true, "volume": true,
		"un": true, "une": true, "au": true, "aux": true, "en": true, "a": true,
		"bd": true, "the": true, "of": true, "and": true,
	}
)

// FoldLatin replaces common accented Latin characters with ASCII equivalents.
func FoldLatin(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range strings.ToLower(s) {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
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

// NormalizeText canonicalizes titles/series for comparison by folding accents and stripping punctuation.
func NormalizeText(s string) string {
	if strings.TrimSpace(s) == "" {
		return ""
	}
	f := FoldLatin(s)
	f = nonAlnumRe.ReplaceAllString(f, " ")
	return strings.TrimSpace(f)
}

// NormalizeVolume canonicalizes volume designations (e.g. "Tome 04", "IV", "Intégrale 1-2", "1-2", "1 bis", "HS1").
func NormalizeVolume(v string) string {
	vn := NormalizeText(v)
	if vn == "" {
		return ""
	}
	if strings.Contains(vn, "integrale") || hasWord(vn, "int") {
		nums := extractNormalizedNumbers(vn)
		if len(nums) == 0 {
			return "integrale"
		}
		return "integrale-" + strings.Join(nums, "-")
	}
	if hasWord(vn, "hs") || strings.Contains(vn, "hors serie") || compactHSRe.MatchString(vn) {
		nums := extractNormalizedNumbers(vn)
		if len(nums) > 0 {
			return "hs-" + strings.Join(nums, "-")
		}
		return "hs"
	}
	vn = compactQualRe.ReplaceAllString(vn, "$1 $2")
	vn = strings.TrimSpace(volPrefixRe.ReplaceAllString(vn, " "))

	qual := ""
	for _, q := range []string{"bis", "ter", "quater"} {
		if hasWord(vn, q) {
			qual = q
			break
		}
	}

	var nums []string
	for _, tok := range strings.Fields(vn) {
		if tok == "bis" || tok == "ter" || tok == "quater" {
			continue
		}
		if num, ok := romanToNum[tok]; ok {
			nums = append(nums, num)
			continue
		}
		if ds := digitsRe.FindAllString(tok, -1); len(ds) > 0 {
			for _, d := range ds {
				nums = append(nums, stripLeadingZeros(d))
			}
		}
	}
	if len(nums) > 0 {
		res := strings.Join(nums, "-")
		if qual != "" {
			res += "-" + qual
		}
		return res
	}
	return vn
}

func extractNormalizedNumbers(vn string) []string {
	nums := digitsRe.FindAllString(vn, -1)
	for i := range nums {
		nums[i] = stripLeadingZeros(nums[i])
	}
	return nums
}

func hasWord(text, word string) bool {
	for _, tok := range strings.Fields(text) {
		if tok == word {
			return true
		}
	}
	return false
}

func stripLeadingZeros(num string) string {
	trimmed := strings.TrimLeft(num, "0")
	if trimmed == "" {
		return "0"
	}
	return trimmed
}

// BookMatchKeys generates canonical matching keys (valid ISBN, series+vol, title+author/series)
// used for deduplication across scans and existing collection records.
func BookMatchKeys(seriesName, volumeNumber, title, authors, isbn string) []string {
	var keys []string
	if clean := SanitizeISBN(isbn); clean != "" {
		keys = append(keys, "isbn:"+clean)
	}

	sn := NormalizeText(seriesName)
	vol := NormalizeVolume(volumeNumber)
	tl := NormalizeText(title)

	if sn != "" && vol != "" {
		keys = append(keys, "sv:"+sn+"|"+vol)
		return keys
	}
	if sn != "" && tl != "" {
		toks := significantTokens(tl)
		if len(toks) > 0 {
			keys = append(keys, "st:"+sn+"|"+strings.Join(toks, " "))
		} else {
			keys = append(keys, "st:"+sn+"|"+tl)
		}
		return keys
	}
	if tl != "" {
		if au := NormalizeText(authors); au != "" {
			keys = append(keys, "ta:"+tl+"|"+au)
		}
		toks := significantTokens(tl)
		if len(toks) >= 2 {
			keys = append(keys, "tok:"+strings.Join(toks, " ")+"|"+vol)
		} else if len(toks) == 1 {
			keys = append(keys, "title:"+toks[0]+"|"+vol)
		} else {
			keys = append(keys, "title:"+tl+"|"+vol)
		}
	}
	return keys
}

func significantTokens(normStr string) []string {
	var out []string
	for _, tok := range strings.Fields(normStr) {
		if stopWords[tok] {
			continue
		}
		// Keep single-digit numbers (e.g. "1", "3") so titles like "Blacksad 1" vs "Blacksad 3" never collide.
		if len(tok) == 1 && (tok[0] < '0' || tok[0] > '9') {
			continue
		}
		out = append(out, tok)
	}
	return out
}

func stripSeriesFromTitle(normTitle, normSeries string) string {
	if normTitle == "" || normSeries == "" {
		return normTitle
	}
	seriesSet := make(map[string]bool)
	for _, tok := range significantTokens(normSeries) {
		seriesSet[tok] = true
	}
	if len(seriesSet) == 0 {
		return normTitle
	}
	var kept []string
	for _, tok := range significantTokens(normTitle) {
		if !seriesSet[tok] {
			kept = append(kept, tok)
		}
	}
	return strings.Join(kept, " ")
}

// SameBookMetadata reports whether two detections likely refer to the same bibliographic work.
func SameBookMetadata(a, b DetectedBook) bool {
	if ia, ib := SanitizeISBN(a.ISBN), SanitizeISBN(b.ISBN); ia != "" && ib != "" && ia == ib {
		return true
	}
	sa, sb := NormalizeText(a.SeriesName), NormalizeText(b.SeriesName)
	va, vb := NormalizeVolume(a.VolumeNumber), NormalizeVolume(b.VolumeNumber)
	ta, tb := NormalizeText(a.Title), NormalizeText(b.Title)

	// Explicitly different normalized volumes (e.g. "1" vs "2", "1" vs "1-2", "1" vs "1-bis") are never the same book.
	if va != "" && vb != "" && va != vb {
		return false
	}

	sameSeries := false
	if sa != "" && sb != "" {
		sameSeries = sa == sb || tokenOverlapRatio(sa, sb) >= 0.66
		if !sameSeries {
			return false
		}
		if va != "" && vb != "" {
			return va == vb
		}
	}

	if ta != "" && tb != "" {
		seriesRef := sa
		if seriesRef == "" {
			seriesRef = sb
		}
		sta := stripSeriesFromTitle(ta, seriesRef)
		stb := stripSeriesFromTitle(tb, seriesRef)

		if va == vb {
			if ta == tb {
				return true
			}
			if tokenOverlapRatio(ta, tb) >= 0.80 {
				return true
			}
			if sta != "" && stb != "" && (sta == stb || tokenOverlapRatio(sta, stb) >= 0.80) {
				return true
			}
		} else {
			// One side is missing volume_number: allow match only when the album title itself
			// is distinctive beyond the series name and matches strongly.
			if sta != "" && stb != "" && (sta == stb || tokenOverlapRatio(sta, stb) >= 0.80) {
				return true
			}
		}
	}
	return false
}

func tokenOverlapRatio(a, b string) float64 {
	ta := significantTokens(a)
	tb := significantTokens(b)
	if len(ta) == 0 || len(tb) == 0 {
		return 0
	}
	setB := make(map[string]bool, len(tb))
	for _, t := range tb {
		setB[t] = true
	}
	inter := 0
	setA := make(map[string]bool, len(ta))
	for _, t := range ta {
		setA[t] = true
		if setB[t] {
			inter++
		}
	}
	union := len(setA) + len(setB) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

// bookCompletenessScore ranks duplicate detections deterministically by confidence
// and metadata completeness so the highest-quality entry wins deduplication.
func bookCompletenessScore(b DetectedBook) int {
	score := 0
	switch strings.ToLower(strings.TrimSpace(b.Confidence)) {
	case "high":
		score += 300
	case "medium":
		score += 150
	case "low":
		score += 20
	}
	if SanitizeISBN(b.ISBN) != "" {
		score += 60
	}
	if strings.TrimSpace(b.SeriesName) != "" {
		score += 30
	}
	if strings.TrimSpace(b.VolumeNumber) != "" {
		score += 30
	}
	if strings.TrimSpace(b.Authors) != "" {
		score += 25
	}
	if strings.TrimSpace(b.Illustrators) != "" {
		score += 10
	}
	if strings.TrimSpace(b.Publisher) != "" {
		score += 15
	}
	if strings.TrimSpace(b.Language) != "" {
		score += 10
	}
	if strings.TrimSpace(b.Subtitle) != "" {
		score += 5
	}
	if strings.TrimSpace(b.RawSpineText) != "" {
		score += 5
	}
	score += min(len(strings.TrimSpace(b.Title)), 40)
	return score
}

// mergeDetectedBookFields keeps primary's values and fills any empty fields from secondary.
func mergeDetectedBookFields(primary, secondary DetectedBook) DetectedBook {
	out := primary
	out.ISBN = SanitizeISBN(out.ISBN)
	if out.ISBN == "" {
		out.ISBN = SanitizeISBN(secondary.ISBN)
	}
	if strings.TrimSpace(out.Title) == "" {
		out.Title = secondary.Title
	}
	if strings.TrimSpace(out.Subtitle) == "" {
		out.Subtitle = secondary.Subtitle
	}
	if strings.TrimSpace(out.SeriesName) == "" {
		out.SeriesName = secondary.SeriesName
	}
	if strings.TrimSpace(out.VolumeNumber) == "" {
		out.VolumeNumber = secondary.VolumeNumber
	}
	if strings.TrimSpace(out.Authors) == "" {
		out.Authors = secondary.Authors
	}
	if strings.TrimSpace(out.Illustrators) == "" {
		out.Illustrators = secondary.Illustrators
	}
	if strings.TrimSpace(out.Publisher) == "" {
		out.Publisher = secondary.Publisher
	}
	if strings.TrimSpace(out.ItemType) == "" {
		out.ItemType = secondary.ItemType
	}
	if strings.TrimSpace(out.Language) == "" {
		out.Language = secondary.Language
	}
	if strings.TrimSpace(out.RawSpineText) == "" {
		out.RawSpineText = secondary.RawSpineText
	}
	return out
}

type normalizedBookMeta struct {
	isbn   string
	series string
	vol    string
	title  string
	key    string
}

func precomputeBookMeta(b DetectedBook) normalizedBookMeta {
	return normalizedBookMeta{
		isbn:   SanitizeISBN(b.ISBN),
		series: NormalizeText(b.SeriesName),
		vol:    NormalizeVolume(b.VolumeNumber),
		title:  NormalizeText(b.Title),
		key:    normalizedBookKey(b),
	}
}

func sameBookMetadataNorm(a, b normalizedBookMeta) bool {
	if a.isbn != "" && b.isbn != "" && a.isbn == b.isbn {
		return true
	}
	if a.vol != "" && b.vol != "" && a.vol != b.vol {
		return false
	}
	if a.series != "" && b.series != "" {
		if !(a.series == b.series || tokenOverlapRatio(a.series, b.series) >= 0.66) {
			return false
		}
		if a.vol != "" && b.vol != "" {
			return a.vol == b.vol
		}
	}
	if a.title != "" && b.title != "" {
		seriesRef := a.series
		if seriesRef == "" {
			seriesRef = b.series
		}
		sta := stripSeriesFromTitle(a.title, seriesRef)
		stb := stripSeriesFromTitle(b.title, seriesRef)
		if a.vol == b.vol {
			if a.title == b.title || tokenOverlapRatio(a.title, b.title) >= 0.80 {
				return true
			}
			if sta != "" && stb != "" && (sta == stb || tokenOverlapRatio(sta, stb) >= 0.80) {
				return true
			}
		} else if sta != "" && stb != "" && (sta == stb || tokenOverlapRatio(sta, stb) >= 0.80) {
			return true
		}
	}
	return false
}

// DeduplicateAcrossScans removes duplicate entries across multiple scan batches while
// preserving first-seen slot order, enforcing valid ISBN checksums, keeping the
// highest-confidence/most-complete entry, and merging complementary fields.
func DeduplicateAcrossScans(books []DetectedBook) []DetectedBook {
	keyToIdx := make(map[string]int, len(books)*2)
	out := make([]DetectedBook, 0, len(books))
	outMeta := make([]normalizedBookMeta, 0, len(books))
	for _, b := range books {
		b.ISBN = SanitizeISBN(b.ISBN)
		bm := precomputeBookMeta(b)
		keys := BookMatchKeys(b.SeriesName, b.VolumeNumber, b.Title, b.Authors, b.ISBN)
		matchIdx := -1
		for _, k := range keys {
			if idx, ok := keyToIdx[k]; ok {
				matchIdx = idx
				break
			}
		}
		if matchIdx < 0 {
			for i := range outMeta {
				if sameBookMetadataNorm(outMeta[i], bm) {
					matchIdx = i
					break
				}
			}
		}
		if matchIdx >= 0 {
			if bookCompletenessScore(b) > bookCompletenessScore(out[matchIdx]) {
				out[matchIdx] = mergeDetectedBookFields(b, out[matchIdx])
			} else {
				out[matchIdx] = mergeDetectedBookFields(out[matchIdx], b)
			}
			outMeta[matchIdx] = precomputeBookMeta(out[matchIdx])
			for _, k := range keys {
				keyToIdx[k] = matchIdx
			}
			for _, k := range BookMatchKeys(out[matchIdx].SeriesName, out[matchIdx].VolumeNumber, out[matchIdx].Title, out[matchIdx].Authors, out[matchIdx].ISBN) {
				keyToIdx[k] = matchIdx
			}
			continue
		}
		idx := len(out)
		for _, k := range keys {
			keyToIdx[k] = idx
		}
		out = append(out, b)
		outMeta = append(outMeta, bm)
	}
	return out
}

// DeduplicateRoutedDetections collapses duplicate or heavily overlapping detections
// across spines/batches, keeping the highest-confidence/most-complete entry deterministically
// and merging complementary fields and warnings.
func DeduplicateRoutedDetections(items []RoutedDetection) []RoutedDetection {
	keyToIdx := make(map[string]int, len(items)*2)
	out := make([]RoutedDetection, 0, len(items))
	outMeta := make([]normalizedBookMeta, 0, len(items))
	for _, item := range items {
		item.Book.ISBN = SanitizeISBN(item.Book.ISBN)
		im := precomputeBookMeta(item.Book)
		keys := BookMatchKeys(item.Book.SeriesName, item.Book.VolumeNumber, item.Book.Title, item.Book.Authors, item.Book.ISBN)
		matchIdx := -1
		for _, k := range keys {
			if idx, ok := keyToIdx[k]; ok {
				matchIdx = idx
				break
			}
		}
		if matchIdx < 0 {
			for i := range outMeta {
				if sameBookMetadataNorm(outMeta[i], im) ||
					(boxIoU(out[i].Book.Box2D, item.Book.Box2D) > 0.75 && outMeta[i].key == im.key) {
					matchIdx = i
					break
				}
			}
		}
		if matchIdx >= 0 {
			prev := out[matchIdx]
			var merged RoutedDetection
			if routedBeats(item, prev) {
				merged = item
				merged.Book = mergeDetectedBookFields(item.Book, prev.Book)
			} else {
				merged = prev
				merged.Book = mergeDetectedBookFields(prev.Book, item.Book)
			}
			merged.Warnings = mergeStringSets(merged.Warnings, prev.Warnings, item.Warnings)
			out[matchIdx] = merged
			outMeta[matchIdx] = precomputeBookMeta(merged.Book)
			for _, k := range keys {
				keyToIdx[k] = matchIdx
			}
			for _, k := range BookMatchKeys(merged.Book.SeriesName, merged.Book.VolumeNumber, merged.Book.Title, merged.Book.Authors, merged.Book.ISBN) {
				keyToIdx[k] = matchIdx
			}
			continue
		}
		idx := len(out)
		for _, k := range keys {
			keyToIdx[k] = idx
		}
		if len(item.Warnings) > 0 {
			item.Warnings = append([]string(nil), item.Warnings...)
		}
		out = append(out, item)
		outMeta = append(outMeta, im)
	}
	return out
}

func routedBeats(cand, existing RoutedDetection) bool {
	if cand.ReviewStatus != existing.ReviewStatus {
		return cand.ReviewStatus == ReviewStatusAccepted
	}
	if cand.ConfidenceScore != existing.ConfidenceScore {
		return cand.ConfidenceScore > existing.ConfidenceScore
	}
	return bookCompletenessScore(cand.Book) > bookCompletenessScore(existing.Book)
}

func mergeStringSets(groups ...[]string) []string {
	var out []string
	seen := make(map[string]bool)
	for _, g := range groups {
		for _, s := range g {
			if s != "" && !seen[s] {
				seen[s] = true
				out = append(out, s)
			}
		}
	}
	return out
}

// SortRoutedDetectionsByShelf orders routed detections top-to-bottom by shelf row, then left-to-right.
func SortRoutedDetectionsByShelf(items []RoutedDetection) {
	if len(items) <= 1 {
		return
	}
	order := make([]int, len(items))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		ba := items[order[a]].Book.Box2D
		bb := items[order[b]].Book.Box2D
		midA := (ba[0] + ba[2]) / 2
		midB := (bb[0] + bb[2]) / 2
		if midA != midB {
			return midA < midB
		}
		return ba[1] < bb[1]
	})

	type shelfRow struct {
		sumYMin int
		sumYMax int
		indices []int
	}
	var rows []shelfRow
	for _, idx := range order {
		box := items[idx].Book.Box2D
		placed := false
		for r := range rows {
			n := len(rows[r].indices)
			avgYMin := rows[r].sumYMin / n
			avgYMax := rows[r].sumYMax / n
			if verticalOverlapRatio(avgYMin, avgYMax, box[0], box[2]) > 0.35 {
				rows[r].indices = append(rows[r].indices, idx)
				rows[r].sumYMin += box[0]
				rows[r].sumYMax += box[2]
				placed = true
				break
			}
		}
		if !placed {
			rows = append(rows, shelfRow{
				sumYMin: box[0],
				sumYMax: box[2],
				indices: []int{idx},
			})
		}
	}

	sort.SliceStable(rows, func(i, j int) bool {
		ni := len(rows[i].indices)
		nj := len(rows[j].indices)
		avgI := (rows[i].sumYMin + rows[i].sumYMax) / (2 * ni)
		avgJ := (rows[j].sumYMin + rows[j].sumYMax) / (2 * nj)
		return avgI < avgJ
	})

	sorted := make([]RoutedDetection, 0, len(items))
	for _, r := range rows {
		sort.SliceStable(r.indices, func(i, j int) bool {
			bi := items[r.indices[i]].Book.Box2D
			bj := items[r.indices[j]].Book.Box2D
			if bi[1] != bj[1] {
				return bi[1] < bj[1]
			}
			return bi[0] < bj[0]
		})
		for _, idx := range r.indices {
			sorted = append(sorted, items[idx])
		}
	}
	copy(items, sorted)
}

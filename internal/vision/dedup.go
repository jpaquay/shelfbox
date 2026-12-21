package vision

import (
	"regexp"
	"strings"
)

var (
	nonAlnumRe     = regexp.MustCompile(`[^a-z0-9]+`)
	volPrefixRe    = regexp.MustCompile(`\b(?:tome|vol|volume|t|n|no|num|numero|episode|cycle)\b`)
	compactHSRe    = regexp.MustCompile(`\bhs(\d+)\b`)
	compactQualRe  = regexp.MustCompile(`(\d+)(bis|ter|quater)\b`)
	digitsRe       = regexp.MustCompile(`\d+`)
	romanToNum = map[string]string{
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

// DeduplicateAcrossScans removes duplicate entries across multiple scan batches while preserving order.
func DeduplicateAcrossScans(books []DetectedBook) []DetectedBook {
	seen := make(map[string]bool, len(books)*2)
	out := make([]DetectedBook, 0, len(books))
	for _, b := range books {
		b.ISBN = SanitizeISBN(b.ISBN)
		keys := BookMatchKeys(b.SeriesName, b.VolumeNumber, b.Title, b.Authors, b.ISBN)
		dup := false
		for _, k := range keys {
			if seen[k] {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		for _, k := range keys {
			seen[k] = true
		}
		out = append(out, b)
	}
	return out
}

package vision

import (
	"regexp"
	"strings"
)

var (
	nonAlnumRe = regexp.MustCompile(`[^a-z0-9]+`)
	volPrefixRe = regexp.MustCompile(`\b(?:tome|vol|volume|t|n|no|num|numero|episode|cycle)\b`)
	digitsRe   = regexp.MustCompile(`\d+`)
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

// NormalizeVolume canonicalizes volume designations (e.g. "Tome 04", "IV", "Intégrale 1-2").
func NormalizeVolume(v string) string {
	vn := NormalizeText(v)
	if vn == "" {
		return ""
	}
	if strings.Contains(vn, "integrale") || hasWord(vn, "int") {
		nums := digitsRe.FindAllString(vn, -1)
		if len(nums) == 0 {
			return "integrale"
		}
		for i := range nums {
			nums[i] = stripLeadingZeros(nums[i])
		}
		return "integrale-" + strings.Join(nums, "-")
	}
	if hasWord(vn, "hs") || strings.Contains(vn, "hors serie") {
		nums := digitsRe.FindAllString(vn, -1)
		if len(nums) > 0 {
			return "hs-" + stripLeadingZeros(nums[0])
		}
		return "hs"
	}
	vn = strings.TrimSpace(volPrefixRe.ReplaceAllString(vn, " "))
	for _, tok := range strings.Fields(vn) {
		if num, ok := romanToNum[tok]; ok {
			return num
		}
	}
	if m := digitsRe.FindString(vn); m != "" {
		return stripLeadingZeros(m)
	}
	return vn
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
		if len(tok) <= 1 || stopWords[tok] {
			continue
		}
		out = append(out, tok)
	}
	return out
}

// SameBookMetadata reports whether two detections likely refer to the same bibliographic work.
func SameBookMetadata(a, b DetectedBook) bool {
	if ia, ib := SanitizeISBN(a.ISBN), SanitizeISBN(b.ISBN); ia != "" && ib != "" && ia == ib {
		return true
	}
	sa, sb := NormalizeText(a.SeriesName), NormalizeText(b.SeriesName)
	va, vb := NormalizeVolume(a.VolumeNumber), NormalizeVolume(b.VolumeNumber)
	ta, tb := NormalizeText(a.Title), NormalizeText(b.Title)

	if sa != "" && sb != "" {
		if sa == sb || tokenOverlapRatio(sa, sb) >= 0.66 {
			if va != "" && vb != "" {
				return va == vb
			}
		}
	}
	if ta != "" && tb != "" {
		if ta == tb && va == vb {
			return true
		}
		if (sa == sb || sa == "" || sb == "") && va == vb && tokenOverlapRatio(ta, tb) >= 0.80 {
			return true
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

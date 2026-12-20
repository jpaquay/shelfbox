package vision

import (
	"fmt"
	"strings"
)

// GoldenExpectation pairs expected detections with forbidden hallucinated series gaps.
type GoldenExpectation struct {
	Expected      []DetectedBook `json:"expected"`
	ForbiddenGaps []string       `json:"forbidden_gaps"`
}

// EvalScorecard captures offline deterministic quality metrics for the vision pipeline.
type EvalScorecard struct {
	TruePositives        int
	FalsePositives       int
	FalseNegatives       int
	Precision            float64
	Recall               float64
	F1                   float64
	OverlapDuplicates    int
	OverlapDuplicateRate float64
	InvalidISBNCount     int
	InvalidISBNRate      float64
	PlaceholderFPCount   int
	PlaceholderFPRate    float64
	SeriesGapPreserved   bool
	HallucinatedGaps     []string
}

// ScoreDetections evaluates predicted books against golden ground truth without any API calls.
// Forbidden gaps use canonical "normalized series|normalized volume" syntax (e.g. "asterix|2").
func ScoreDetections(predicted, expected []DetectedBook, rawISBNCount int, forbiddenGaps []string) EvalScorecard {
	sc := EvalScorecard{SeriesGapPreserved: true}

	// Track duplicate predictions and placeholder false positives.
	seenKeys := make(map[string]bool, len(predicted)*2)
	for _, p := range predicted {
		if isPlaceholderTitle(p) {
			sc.PlaceholderFPCount++
		}
		if strings.TrimSpace(p.ISBN) != "" && SanitizeISBN(p.ISBN) == "" {
			sc.InvalidISBNCount++
		}
		keys := BookMatchKeys(p.SeriesName, p.VolumeNumber, p.Title, p.Authors, p.ISBN)
		isDup := false
		for _, k := range keys {
			if seenKeys[k] {
				isDup = true
				break
			}
		}
		if isDup {
			sc.OverlapDuplicates++
		} else {
			for _, k := range keys {
				seenKeys[k] = true
			}
		}
	}

	// Check forbidden missing volumes were not extrapolated/invented.
	gapSet := make(map[string]bool, len(forbiddenGaps))
	for _, g := range forbiddenGaps {
		norm := strings.ToLower(strings.TrimSpace(g))
		if norm != "" {
			gapSet[norm] = true
		}
	}
	for _, p := range predicted {
		sn := NormalizeText(p.SeriesName)
		vn := NormalizeVolume(p.VolumeNumber)
		if sn != "" && vn != "" && gapSet[sn+"|"+vn] {
			sc.SeriesGapPreserved = false
			sc.HallucinatedGaps = append(sc.HallucinatedGaps, sn+"|"+vn)
		}
	}

	// Greedy 1:1 matching between predicted and expected books.
	matchedExp := make([]bool, len(expected))
	for _, p := range predicted {
		matched := false
		for i, e := range expected {
			if matchedExp[i] {
				continue
			}
			if SameBookMetadata(p, e) {
				matchedExp[i] = true
				matched = true
				break
			}
		}
		if matched {
			sc.TruePositives++
		} else {
			sc.FalsePositives++
		}
	}
	for _, m := range matchedExp {
		if !m {
			sc.FalseNegatives++
		}
	}

	if totalPred := sc.TruePositives + sc.FalsePositives; totalPred > 0 {
		sc.Precision = float64(sc.TruePositives) / float64(totalPred)
		sc.OverlapDuplicateRate = float64(sc.OverlapDuplicates) / float64(totalPred)
		sc.PlaceholderFPRate = float64(sc.PlaceholderFPCount) / float64(totalPred)
	}
	if totalExp := sc.TruePositives + sc.FalseNegatives; totalExp > 0 {
		sc.Recall = float64(sc.TruePositives) / float64(totalExp)
	}
	if sc.Precision+sc.Recall > 0 {
		sc.F1 = 2 * sc.Precision * sc.Recall / (sc.Precision + sc.Recall)
	}
	isbnDenom := rawISBNCount
	if isbnDenom <= 0 {
		isbnDenom = len(predicted)
	}
	if isbnDenom > 0 {
		sc.InvalidISBNRate = float64(sc.InvalidISBNCount) / float64(isbnDenom)
	}
	return sc
}

// FormatScorecard renders a concise one-line summary for CI test logs.
func FormatScorecard(name string, sc EvalScorecard) string {
	return fmt.Sprintf(
		"golden[%s] TP=%d FP=%d FN=%d P=%.3f R=%.3f F1=%.3f dup_rate=%.3f invalid_isbn_rate=%.3f placeholder_fp_rate=%.3f gaps_preserved=%v",
		name, sc.TruePositives, sc.FalsePositives, sc.FalseNegatives,
		sc.Precision, sc.Recall, sc.F1,
		sc.OverlapDuplicateRate, sc.InvalidISBNRate, sc.PlaceholderFPRate,
		sc.SeriesGapPreserved,
	)
}

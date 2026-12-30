package vision

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	// ConfidenceAcceptThreshold is the minimum normalized confidence score
	// required to auto-accept an extracted book without human review.
	ConfidenceAcceptThreshold = 0.70

	// ReviewStatusAccepted indicates an extraction passed confidence and schema gates.
	ReviewStatusAccepted = "accepted"
	// ReviewStatusNeedsReview indicates an extraction must be reviewed by a human.
	ReviewStatusNeedsReview = "needs_review"

	maxVisionResponseBytes = 4 << 20 // 4 MiB
	maxVisionItems         = 500
	maxVisionFieldRunes    = 512
)

func truncateVisionField(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if s == "" || maxRunes <= 0 {
		return s
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return strings.TrimSpace(string(runes[:maxRunes]))
}

// ValidationWarning captures a non-fatal field-level issue stripped or flagged during strict parsing.
type ValidationWarning struct {
	Index    int    `json:"index"`
	Code     string `json:"code"`
	Field    string `json:"field"`
	RawValue string `json:"raw_value,omitempty"`
	Message  string `json:"message"`
}

// RoutedDetection pairs a sanitized DetectedBook with its normalized confidence score
// and deterministic review routing decision.
type RoutedDetection struct {
	Book            DetectedBook `json:"book"`
	ConfidenceScore float64      `json:"confidence_score"`
	ReviewStatus    string       `json:"review_status"`
	Warnings        []string     `json:"warnings,omitempty"`
}

// VisionExtractionResult is the output of strict schema validation and confidence routing.
type VisionExtractionResult struct {
	Items       []RoutedDetection   `json:"items"`
	Accepted    []RoutedDetection   `json:"accepted"`
	NeedsReview []RoutedDetection   `json:"needs_review"`
	Warnings    []ValidationWarning `json:"warnings,omitempty"`
}

type strictShelfItem struct {
	Box2D           []int    `json:"box_2d"`
	RawSpineText    string   `json:"raw_spine_text"`
	Title           string   `json:"title"`
	Subtitle        string   `json:"subtitle"`
	SeriesName      string   `json:"series_name"`
	VolumeNumber    string   `json:"volume_number"`
	Authors         string   `json:"authors"`
	Illustrators    string   `json:"illustrators"`
	Publisher       string   `json:"publisher"`
	ItemType        string   `json:"item_type"`
	Language        string   `json:"language"`
	ISBN            string   `json:"isbn"`
	Confidence      string   `json:"confidence"`
	ConfidenceScore *float64 `json:"confidence_score"`
}

// ClampConfidence validates a numeric confidence score in [0, 1].
// Non-finite values (NaN, +/-Inf) return (0, false). Out-of-range finite values
// are clamped to [0, 1] and return ok=false so callers never auto-accept them.
func ClampConfidence(score float64) (float64, bool) {
	if math.IsNaN(score) || math.IsInf(score, 0) {
		return 0, false
	}
	if score < 0 {
		return 0, false
	}
	if score > 1 {
		return 1, false
	}
	return score, true
}

// NormalizeConfidenceScore converts an optional numeric score or string label
// ("high", "medium", "low", or a decimal string) into a normalized [0, 1] score.
// Returns ok=false when the input is missing, unparseable, non-finite, or out of [0, 1].
func NormalizeConfidenceScore(label string, numeric *float64) (float64, bool) {
	if numeric != nil {
		return ClampConfidence(*numeric)
	}
	norm := strings.ToLower(strings.TrimSpace(label))
	switch norm {
	case "high":
		return 0.90, true
	case "medium":
		return 0.60, true
	case "low":
		return 0.35, true
	case "":
		return 0, false
	default:
		parsed, err := strconv.ParseFloat(norm, 64)
		if err != nil {
			return 0, false
		}
		return ClampConfidence(parsed)
	}
}

// RouteByConfidence deterministically maps a confidence score to "accepted" (>= 0.70)
// or "needs_review" (< 0.70, NaN, Inf, < 0, or > 1).
func RouteByConfidence(score float64) string {
	clamped, ok := ClampConfidence(score)
	if !ok || clamped < ConfidenceAcceptThreshold {
		return ReviewStatusNeedsReview
	}
	return ReviewStatusAccepted
}

// RouteConfidenceLevel resolves a string label and optional numeric score to a
// clamped score, validity flag, and deterministic review status.
func RouteConfidenceLevel(label string, numeric *float64) (float64, bool, string) {
	score, ok := NormalizeConfidenceScore(label, numeric)
	if !ok || score < ConfidenceAcceptThreshold {
		return score, ok, ReviewStatusNeedsReview
	}
	return score, true, ReviewStatusAccepted
}

func confidenceLabelFromScore(score float64, valid bool) string {
	if !valid || score < 0.50 {
		return "low"
	}
	if score < ConfidenceAcceptThreshold {
		return "medium"
	}
	return "high"
}

// RouteDetectedBook sanitizes a DetectedBook (including ISBN checksum enforcement)
// and assigns its deterministic confidence score and review status.
func RouteDetectedBook(b DetectedBook, numeric *float64) RoutedDetection {
	var warns []string
	rawISBN := strings.TrimSpace(b.ISBN)
	cleanISBN := SanitizeISBN(rawISBN)
	if rawISBN != "" && cleanISBN == "" {
		warns = append(warns, "invalid_isbn")
	}
	b.ISBN = cleanISBN

	score, ok, status := RouteConfidenceLevel(b.Confidence, numeric)
	if !ok {
		warns = append(warns, "invalid_confidence")
	}
	// If both an explicit qualitative label and numeric score are present and strongly disagree
	// (e.g. "low" label paired with 0.99 numeric score), fail safe to needs_review.
	label := strings.ToLower(strings.TrimSpace(b.Confidence))
	if numeric != nil && label != "" {
		if labelScore, labelOK := NormalizeConfidenceScore(label, nil); labelOK {
			labelAccept := labelScore >= ConfidenceAcceptThreshold
			numAccept := status == ReviewStatusAccepted
			if labelAccept != numAccept {
				status = ReviewStatusNeedsReview
				warns = append(warns, "confidence_mismatch")
				if labelScore < score {
					score = labelScore
				}
			}
		}
	}
	if label == "" && numeric != nil {
		b.Confidence = confidenceLabelFromScore(score, ok)
	}
	return RoutedDetection{
		Book:            b,
		ConfidenceScore: score,
		ReviewStatus:    status,
		Warnings:        warns,
	}
}

// decodeStrictObject strips markdown fences, enforces a single JSON object root,
// rejects trailing tokens/garbage, and unmarshals into dst.
func decodeStrictObject(raw string, dst any) error {
	if len(raw) > maxVisionResponseBytes {
		return fmt.Errorf("json response exceeds %d byte limit", maxVisionResponseBytes)
	}
	cleaned := cleanJSONFence(raw)
	if cleaned == "" {
		return errors.New("empty json response")
	}
	if cleaned[0] != '{' {
		return fmt.Errorf("expected json object root, got %q", cleaned[0])
	}
	dec := json.NewDecoder(strings.NewReader(cleaned))
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("decode json object: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		if err == nil {
			return errors.New("unexpected trailing json value")
		}
		return fmt.Errorf("unexpected trailing content: %w", err)
	}
	return nil
}

// ParseVisionResponseStrict validates a structured vision extraction JSON object,
// rejects malformed/non-object/trailing payloads, strips invalid-checksum ISBNs
// (recording warnings), routes items around ConfidenceAcceptThreshold (0.70),
// and deterministically deduplicates overlapping detections.
func ParseVisionResponseStrict(rawJSON string) (*VisionExtractionResult, error) {
	return parseVisionResponseStrict(rawJSON, true)
}

func parseVisionResponseStrict(rawJSON string, dedupAndSort bool) (*VisionExtractionResult, error) {
	var root map[string]json.RawMessage
	if err := decodeStrictObject(rawJSON, &root); err != nil {
		return nil, fmt.Errorf("parse vision response strict: %w", err)
	}

	rawItems, ok := root["items"]
	if !ok {
		return nil, errors.New("parse vision response strict: missing required \"items\" array")
	}
	trimmedItems := bytes.TrimSpace(rawItems)
	if len(trimmedItems) == 0 || trimmedItems[0] != '[' {
		return nil, errors.New("parse vision response strict: \"items\" must be a json array")
	}

	var rawSlice []json.RawMessage
	if err := json.Unmarshal(trimmedItems, &rawSlice); err != nil {
		return nil, fmt.Errorf("parse vision response strict: invalid \"items\" array: %w", err)
	}
	if len(rawSlice) > maxVisionItems {
		return nil, fmt.Errorf("parse vision response strict: \"items\" exceeds maximum of %d entries", maxVisionItems)
	}

	result := &VisionExtractionResult{
		Items:       make([]RoutedDetection, 0, len(rawSlice)),
		Accepted:    make([]RoutedDetection, 0),
		NeedsReview: make([]RoutedDetection, 0),
	}

	var routed []RoutedDetection
	for idx, elem := range rawSlice {
		trimmedElem := bytes.TrimSpace(elem)
		if len(trimmedElem) == 0 || trimmedElem[0] != '{' {
			return nil, fmt.Errorf("parse vision response strict: item[%d] must be a json object", idx)
		}

		// Inspect raw JSON keys for non-finite numeric strings or type mismatches before unmarshal.
		var item strictShelfItem
		if err := json.Unmarshal(trimmedElem, &item); err != nil {
			return nil, fmt.Errorf("parse vision response strict: item[%d] invalid schema: %w", idx, err)
		}

		var box [4]int
		if len(item.Box2D) != 4 {
			result.Warnings = append(result.Warnings, ValidationWarning{
				Index:   idx,
				Code:    "invalid_box_2d",
				Field:   "box_2d",
				Message: fmt.Sprintf("expected 4 coordinates, got %d; skipped item", len(item.Box2D)),
			})
			continue
		}
		for j := 0; j < 4; j++ {
			box[j] = clampCoord(item.Box2D[j])
		}
		if box[2] <= box[0] || box[3] <= box[1] {
			result.Warnings = append(result.Warnings, ValidationWarning{
				Index:   idx,
				Code:    "degenerate_box_2d",
				Field:   "box_2d",
				Message: fmt.Sprintf("non-positive box area %v; skipped item", box),
			})
			continue
		}

		book := DetectedBook{
			Box2D:        box,
			RawSpineText: truncateVisionField(item.RawSpineText, maxVisionFieldRunes),
			Title:        truncateVisionField(item.Title, maxVisionFieldRunes),
			Subtitle:     truncateVisionField(item.Subtitle, maxVisionFieldRunes),
			SeriesName:   truncateVisionField(item.SeriesName, maxVisionFieldRunes),
			VolumeNumber: truncateVisionField(item.VolumeNumber, 64),
			Authors:      truncateVisionField(item.Authors, maxVisionFieldRunes),
			Illustrators: truncateVisionField(item.Illustrators, maxVisionFieldRunes),
			Publisher:    truncateVisionField(item.Publisher, maxVisionFieldRunes),
			ItemType:     truncateVisionField(item.ItemType, 64),
			Language:     truncateVisionField(item.Language, 16),
			ISBN:         truncateVisionField(item.ISBN, 64),
			Confidence:   truncateVisionField(item.Confidence, 32),
		}

		if book.Title == "" && book.SeriesName == "" && book.RawSpineText == "" {
			continue
		}
		if book.Title == "" {
			if book.SeriesName != "" {
				book.Title = book.SeriesName
				if book.VolumeNumber != "" {
					book.Title += " #" + book.VolumeNumber
				}
			} else {
				book.Title = book.RawSpineText
			}
		}
		if isPlaceholderTitle(book) {
			if book.SeriesName != "" && book.VolumeNumber != "" {
				book.Title = book.SeriesName + " #" + book.VolumeNumber
			} else {
				result.Warnings = append(result.Warnings, ValidationWarning{
					Index:    idx,
					Code:     "placeholder_filtered",
					Field:    "title",
					RawValue: book.Title,
					Message:  "filtered placeholder spine entry",
				})
				continue
			}
		}

		rawISBN := book.ISBN
		rd := RouteDetectedBook(book, item.ConfidenceScore)
		if rawISBN != "" && rd.Book.ISBN == "" {
			result.Warnings = append(result.Warnings, ValidationWarning{
				Index:    idx,
				Code:     "invalid_isbn",
				Field:    "isbn",
				RawValue: rawISBN,
				Message:  "stripped ISBN failing checksum validation",
			})
		}
		if hasWarning(rd.Warnings, "invalid_confidence") {
			rawConf := book.Confidence
			if item.ConfidenceScore != nil {
				rawConf = strconv.FormatFloat(*item.ConfidenceScore, 'g', -1, 64)
			}
			result.Warnings = append(result.Warnings, ValidationWarning{
				Index:    idx,
				Code:     "invalid_confidence",
				Field:    "confidence",
				RawValue: rawConf,
				Message:  "confidence missing or outside [0,1]; routed to needs_review",
			})
		}
		routed = append(routed, rd)
	}

	if dedupAndSort {
		routed = DeduplicateRoutedDetections(routed)
		SortRoutedDetectionsByShelf(routed)
	}
	result.Items = routed
	for _, rd := range routed {
		if rd.ReviewStatus == ReviewStatusAccepted {
			result.Accepted = append(result.Accepted, rd)
		} else {
			result.NeedsReview = append(result.NeedsReview, rd)
		}
	}
	return result, nil
}

func hasWarning(warns []string, code string) bool {
	for _, w := range warns {
		if w == code {
			return true
		}
	}
	return false
}

package vision

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/genai/interactions/models/interactions"
)

func makeSyntheticJPEG(t testing.TB, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: uint8(x % 256), G: uint8(y % 256), B: 120, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}

func injectJPEGEXIFSegment(t testing.TB, baseJPEG []byte, endian byte, orient uint16) []byte {
	t.Helper()
	if len(baseJPEG) < 2 || baseJPEG[0] != 0xFF || baseJPEG[1] != 0xD8 {
		t.Fatalf("invalid JPEG header")
	}
	tiff := make([]byte, 26)
	var bo binary.ByteOrder
	if endian == 'I' {
		tiff[0], tiff[1] = 'I', 'I'
		bo = binary.LittleEndian
	} else {
		tiff[0], tiff[1] = 'M', 'M'
		bo = binary.BigEndian
	}
	bo.PutUint16(tiff[2:4], 42)
	bo.PutUint32(tiff[4:8], 8)
	bo.PutUint16(tiff[8:10], 1)
	bo.PutUint16(tiff[10:12], 0x0112)
	bo.PutUint16(tiff[12:14], 3)
	bo.PutUint32(tiff[14:18], 1)
	bo.PutUint16(tiff[18:20], orient)

	payload := append([]byte("Exif\x00\x00"), tiff...)
	segLen := uint16(len(payload) + 2)
	var out bytes.Buffer
	out.Write([]byte{0xFF, 0xD8, 0xFF, 0xE1})
	_ = binary.Write(&out, binary.BigEndian, segLen)
	out.Write(payload)
	out.Write(baseJPEG[2:])
	return out.Bytes()
}

func TestISBNValidationEdgeCases(t *testing.T) {
	if IsValidISBN13("978030640615") || IsValidISBN13("9770306406157") || IsValidISBN13("97803064061A7") || IsValidISBN13("978030640615X") || IsValidISBN13("9780306406158") {
		t.Fatal("expected invalid ISBN-13 inputs rejected")
	}
	if !IsValidISBN13("9780306406157") || !IsValidISBN13("9791032702963") {
		t.Fatal("expected valid ISBN-13 inputs accepted")
	}

	if IsValidISBN10("080442957") || IsValidISBN10("08044295AX") || IsValidISBN10("080442957Z") || IsValidISBN10("0804429570") {
		t.Fatal("expected invalid ISBN-10 inputs rejected")
	}
	if !IsValidISBN10("080442957X") || !IsValidISBN10("080442957x") || !IsValidISBN10("0306406152") {
		t.Fatal("expected valid ISBN-10 inputs accepted")
	}

	if got := SanitizeISBN(" 978-0-306-40615-7 "); got != "9780306406157" {
		t.Fatalf("expected sanitized ISBN-13, got %q", got)
	}
	if got := SanitizeISBN("0-8044-2957-x"); got != "080442957X" {
		t.Fatalf("expected sanitized ISBN-10, got %q", got)
	}
	if got := SanitizeISBN("invalid-isbn"); got != "" {
		t.Fatalf("expected empty string for invalid ISBN, got %q", got)
	}
}

func TestClassifyProbeErrorEdgeCases(t *testing.T) {
	if code, _ := classifyProbeError(http.StatusUnauthorized, `{"error":{"message":"bad"}}`); code != "INVALID_KEY" {
		t.Fatalf("expected INVALID_KEY, got %q", code)
	}
	if code, _ := classifyProbeError(http.StatusBadRequest, `{"error":{"message":"API_KEY_INVALID"}}`); code != "INVALID_KEY" {
		t.Fatalf("expected INVALID_KEY from body, got %q", code)
	}
	if code, _ := classifyProbeError(http.StatusForbidden, `{"error":{"message":"blocked"}}`); code != "KEY_RESTRICTED" {
		t.Fatalf("expected KEY_RESTRICTED, got %q", code)
	}
	if code, _ := classifyProbeError(http.StatusBadRequest, `{"error":{"message":"Requests from referer are blocked"}}`); code != "KEY_RESTRICTED" {
		t.Fatalf("expected KEY_RESTRICTED for referer, got %q", code)
	}
	if code, _ := classifyProbeError(http.StatusTooManyRequests, `{}`); code != "QUOTA_EXCEEDED" {
		t.Fatalf("expected QUOTA_EXCEEDED, got %q", code)
	}
	if code, msg := classifyProbeError(http.StatusInternalServerError, `not-json`); code != "PROBE_FAILED" || !strings.Contains(msg, "Internal Server Error") {
		t.Fatalf("expected PROBE_FAILED with HTTP status text, got (%q, %q)", code, msg)
	}
	if code, msg := classifyProbeError(http.StatusBadRequest, `{"error":{"message":"custom upstream detail"}}`); code != "PROBE_FAILED" || msg != "custom upstream detail" {
		t.Fatalf("expected PROBE_FAILED with message, got (%q, %q)", code, msg)
	}
}

func TestEvalScoreEdgeCases(t *testing.T) {
	predicted := []DetectedBook{
		{Title: "Asterix the Gaul", SeriesName: "Asterix", VolumeNumber: "1", ISBN: "978-0-306-40615-7"},
		{Title: "Asterix the Gaul", SeriesName: "Asterix", VolumeNumber: "1", ISBN: "978-0-306-40615-7"}, // dup
		{Title: "Asterix and the Golden Sickle", SeriesName: "Asterix", VolumeNumber: "2", ISBN: "bad-isbn"},
		{Title: "Unknown Book", Confidence: "low"},
	}
	expected := []DetectedBook{
		{Title: "Asterix the Gaul", SeriesName: "Asterix", VolumeNumber: "1", ISBN: "9780306406157"},
		{Title: "Asterix and the Banquet", SeriesName: "Asterix", VolumeNumber: "5"},
	}
	sc := ScoreDetections(predicted, expected, 0, []string{"asterix|2", " "})
	if sc.OverlapDuplicates != 1 {
		t.Fatalf("expected 1 overlap duplicate, got %d", sc.OverlapDuplicates)
	}
	if sc.InvalidISBNCount != 1 {
		t.Fatalf("expected 1 invalid ISBN, got %d", sc.InvalidISBNCount)
	}
	if sc.SeriesGapPreserved || len(sc.HallucinatedGaps) != 1 || sc.HallucinatedGaps[0] != "asterix|2" {
		t.Fatalf("expected hallucinated gap asterix|2, got preserved=%v gaps=%v", sc.SeriesGapPreserved, sc.HallucinatedGaps)
	}
	if sc.TruePositives != 1 || sc.FalseNegatives != 1 || sc.FalsePositives != 3 {
		t.Fatalf("unexpected confusion matrix: %+v", sc)
	}
	if sc.InvalidISBNRate <= 0 || sc.F1 <= 0 {
		t.Fatalf("expected non-zero rates, got %+v", sc)
	}
	if summary := FormatScorecard("edge", sc); !strings.Contains(summary, "golden[edge]") {
		t.Fatalf("unexpected summary: %q", summary)
	}

	// Empty inputs should produce zero-valued scorecard with preserved gaps.
	empty := ScoreDetections(nil, nil, 0, nil)
	if !empty.SeriesGapPreserved || empty.Precision != 0 || empty.Recall != 0 || empty.F1 != 0 {
		t.Fatalf("unexpected empty scorecard: %+v", empty)
	}
}

func TestIsSimpleFenceLangAndRecoverTruncatedItemsEdgeCases(t *testing.T) {
	if !isSimpleFenceLang("") || !isSimpleFenceLang("json") || !isSimpleFenceLang("json_v2-beta") {
		t.Fatal("expected valid fence langs accepted")
	}
	if isSimpleFenceLang("abcdefghijklmnopq") || isSimpleFenceLang("json;rm") {
		t.Fatal("expected invalid fence langs rejected")
	}

	if _, ok := recoverTruncatedItems(`{"items" "bad"}`); ok {
		t.Fatal("expected missing colon rejected")
	}
	if _, ok := recoverTruncatedItems(`{"items": {}}`); ok {
		t.Fatal("expected non-array rejected")
	}
	if _, ok := recoverTruncatedItems(`{"not_items": []}`); ok {
		t.Fatal("expected missing items key rejected")
	}
	if _, ok := recoverTruncatedItems(`{"items": []}`); ok {
		t.Fatal("expected empty items array to return false")
	}
	items, ok := recoverTruncatedItems(`[{"title":"A \"quoted\" \\\\ book"},{"title":"Incomplete`)
	if !ok || len(items) != 1 || items[0].Title != `A "quoted" \\ book` {
		t.Fatalf("expected 1 salvaged item from bare array, got ok=%v items=%+v", ok, items)
	}
	if _, ok := recoverTruncatedItems(`[{"title":"One"}]`); !ok {
		t.Fatal("expected closed bare array to return ok=true")
	}
}

func TestSameBookMetadataNormAndRoutedBeats(t *testing.T) {
	// Matching ISBN wins immediately.
	if !sameBookMetadataNorm(
		normalizedBookMeta{isbn: "9780306406157", vol: "1"},
		normalizedBookMeta{isbn: "9780306406157", vol: "2"},
	) {
		t.Fatal("expected identical ISBN to match")
	}
	// Conflicting volumes without ISBN must not match.
	if sameBookMetadataNorm(
		normalizedBookMeta{series: "asterix", vol: "1", title: "asterix 1"},
		normalizedBookMeta{series: "asterix", vol: "2", title: "asterix 1"},
	) {
		t.Fatal("expected conflicting volumes to not match")
	}
	// Series mismatch rejects.
	if sameBookMetadataNorm(
		normalizedBookMeta{series: "asterix", title: "album"},
		normalizedBookMeta{series: "tintin", title: "album"},
	) {
		t.Fatal("expected mismatched series to not match")
	}
	// Stripped series title match.
	if !sameBookMetadataNorm(
		normalizedBookMeta{series: "asterix", title: "asterix the gaul"},
		normalizedBookMeta{series: "asterix", title: "the gaul"},
	) {
		t.Fatal("expected stripped title to match")
	}

	accepted := RoutedDetection{ReviewStatus: ReviewStatusAccepted, ConfidenceScore: 0.7}
	needsRev := RoutedDetection{ReviewStatus: ReviewStatusNeedsReview, ConfidenceScore: 0.99}
	if !routedBeats(accepted, needsRev) || routedBeats(needsRev, accepted) {
		t.Fatal("expected accepted to beat needs_review")
	}
	higher := RoutedDetection{ReviewStatus: ReviewStatusAccepted, ConfidenceScore: 0.9}
	if !routedBeats(higher, accepted) || routedBeats(accepted, higher) {
		t.Fatal("expected higher confidence to win")
	}
	richer := RoutedDetection{
		ReviewStatus:    ReviewStatusAccepted,
		ConfidenceScore: 0.9,
		Book:            DetectedBook{Title: "Full", ISBN: "9780306406157", Authors: "Author"},
	}
	if !routedBeats(richer, higher) {
		t.Fatal("expected higher completeness to break ties")
	}
}

func TestSleepWithContextEdgeCases(t *testing.T) {
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := sleepWithContext(canceledCtx, time.Second, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	called := false
	if err := sleepWithContext(context.Background(), 5*time.Millisecond, func(_ context.Context, d time.Duration) error {
		called = d == 5*time.Millisecond
		return nil
	}); err != nil || !called {
		t.Fatalf("expected custom sleepFn called, got called=%v err=%v", called, err)
	}

	if err := sleepWithContext(context.Background(), time.Millisecond, nil); err != nil {
		t.Fatalf("expected short timer sleep ok, got %v", err)
	}

	shortCtx, cancelShort := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancelShort()
	if err := sleepWithContext(shortCtx, 5*time.Second, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded mid-sleep, got %v", err)
	}
}

func TestReadJPEGEXIFOrientationAndNormalizeEdgeCases(t *testing.T) {
	// Non-JPEG / truncated / standalone marker / EOI.
	if got := readJPEGEXIFOrientation([]byte("not-a-jpeg")); got != 1 {
		t.Fatalf("expected 1 for non-JPEG, got %d", got)
	}
	if got := readJPEGEXIFOrientation([]byte{0xFF, 0xD8, 0xFF, 0xD9}); got != 1 {
		t.Fatalf("expected 1 for immediate EOI, got %d", got)
	}
	if got := readJPEGEXIFOrientation([]byte{0xFF, 0xD8, 0xFF, 0x01, 0xFF, 0xDA}); got != 1 {
		t.Fatalf("expected 1 for standalone+SOS, got %d", got)
	}
	if got := readJPEGEXIFOrientation([]byte{0xFF, 0xD8, 0xFF, 0xE1, 0x00}); got != 1 {
		t.Fatalf("expected 1 for truncated marker length, got %d", got)
	}

	// Bad TIFF inputs.
	if got := parseTIFFOrientation([]byte("short")); got != 1 {
		t.Fatalf("expected 1 for short TIFF, got %d", got)
	}
	if got := parseTIFFOrientation([]byte("XX\x2a\x00\x08\x00\x00\x00")); got != 1 {
		t.Fatalf("expected 1 for bad byte order, got %d", got)
	}
	if got := parseTIFFOrientation([]byte("II\x2b\x00\x08\x00\x00\x00")); got != 1 {
		t.Fatalf("expected 1 for bad TIFF magic, got %d", got)
	}
	if got := parseTIFFOrientation([]byte("II\x2a\x00\x04\x00\x00\x00")); got != 1 {
		t.Fatalf("expected 1 for bad IFD offset, got %d", got)
	}

	// Valid little-endian and big-endian EXIF Orientation=6.
	base := makeSyntheticJPEG(t, 48, 32)
	leJPEG := injectJPEGEXIFSegment(t, base, 'I', 6)
	beJPEG := injectJPEGEXIFSegment(t, base, 'M', 6)
	if got := readJPEGEXIFOrientation(leJPEG); got != 6 {
		t.Fatalf("expected LE orient 6, got %d", got)
	}
	if got := readJPEGEXIFOrientation(beJPEG); got != 6 {
		t.Fatalf("expected BE orient 6, got %d", got)
	}

	// normalizeImageForVision rotates EXIF-tagged image (48x32 -> 32x48).
	img, outBytes, outMime, err := normalizeImageForVision(leJPEG, "image/jpeg")
	if err != nil {
		t.Fatalf("normalizeImageForVision oriented: %v", err)
	}
	if outMime != "image/jpeg" || len(outBytes) == 0 || img.Bounds().Dx() != 32 || img.Bounds().Dy() != 48 {
		t.Fatalf("expected rotated 32x48 JPEG, got %dx%d mime=%s len=%d", img.Bounds().Dx(), img.Bounds().Dy(), outMime, len(outBytes))
	}

	// Corrupt bytes return decode error while passing original slice through.
	if _, gotBytes, _, err := normalizeImageForVision([]byte("corrupt"), "image/jpeg"); err == nil || string(gotBytes) != "corrupt" {
		t.Fatalf("expected error + passthrough for corrupt bytes, got err=%v", err)
	}

	// Downscale branch when side > maxVisionWorkSidePx.
	largeJPEG := makeSyntheticJPEG(t, maxVisionWorkSidePx+120, 400)
	scaledImg, scaledBytes, scaledMime, err := normalizeImageForVision(largeJPEG, "image/jpeg")
	if err != nil {
		t.Fatalf("normalizeImageForVision downscale: %v", err)
	}
	if scaledMime != "image/jpeg" || len(scaledBytes) == 0 || scaledImg.Bounds().Dx() != maxVisionWorkSidePx {
		t.Fatalf("expected downscaled width %d, got %dx%d", maxVisionWorkSidePx, scaledImg.Bounds().Dx(), scaledImg.Bounds().Dy())
	}
}

func TestAnalyzerSinglePassAndVisionErrorPaths(t *testing.T) {
	ctx := context.Background()
	imgBytes := makeSyntheticJPEG(t, 64, 64)

	// Missing API key fails fast in runVisionInteractionWithConfig.
	noKey := NewGeminiAnalyzer("", "")
	if _, err := noKey.runVisionInteractionWithConfig(ctx, "p", nil, imgBytes, "image/jpeg", "", "", interactions.MediaResolutionLow, interactions.ThinkingLevelLow, 64); !errors.Is(err, ErrMissingAPIKey) {
		t.Fatalf("expected ErrMissingAPIKey, got %v", err)
	}
	if _, err := noKey.TriageImage(ctx, imgBytes, "image/jpeg", ""); !errors.Is(err, ErrMissingAPIKey) {
		t.Fatalf("expected ErrMissingAPIKey from TriageImage, got %v", err)
	}

	// analyzeSinglePass full_shelf mode via mock hook.
	var capturedMaxTok int
	mock := NewGeminiAnalyzer("", "")
	mock.runVisionFunc = func(_ context.Context, _ string, _ map[string]any, _ []byte, _, _, _ string, _ interactions.MediaResolution, _ interactions.ThinkingLevel, maxOut int) (string, error) {
		capturedMaxTok = maxOut
		return `{"items":[{"box_2d":[10,10,200,80],"title":"Single Pass Book","item_type":"book","confidence":"high"}]}`, nil
	}
	books, err := mock.analyzeSinglePass(ctx, imgBytes, "image/jpeg", "AIza-fake", "", ScanModeFullShelf)
	if err != nil || len(books) != 1 || capturedMaxTok != 32768 {
		t.Fatalf("expected 1 book with 32768 max tokens, got len=%d maxTok=%d err=%v", len(books), capturedMaxTok, err)
	}

	// analyzeSinglePass error propagation.
	boom := errors.New("vision boom")
	mock.runVisionFunc = func(_ context.Context, _ string, _ map[string]any, _ []byte, _, _, _ string, _ interactions.MediaResolution, _ interactions.ThinkingLevel, _ int) (string, error) {
		return "", boom
	}
	if _, err := mock.analyzeSinglePass(ctx, imgBytes, "image/jpeg", "AIza-fake", "", ScanModeSingleShelf); !errors.Is(err, boom) {
		t.Fatalf("expected vision error propagated, got %v", err)
	}

	// IdentifySingleItem error when no book detected.
	mock.runSingleTriageFunc = func(_ context.Context, _ []byte, _, _ string) (*SingleItemTriage, error) {
		return &SingleItemTriage{ContainsBookProb: 0.99, ShotSubject: "front_cover"}, nil
	}
	mock.runVisionFunc = func(_ context.Context, _ string, _ map[string]any, _ []byte, _, _, _ string, _ interactions.MediaResolution, _ interactions.ThinkingLevel, _ int) (string, error) {
		return `{}`, nil
	}
	if _, err := mock.IdentifySingleItem(ctx, imgBytes, "image/jpeg", "AIza-fake", ""); err == nil {
		t.Fatal("expected error when no book detected in single item")
	}

	// IdentifySingleItem not_books triage short-circuits with ErrNoBooksDetected.
	mock.runSingleTriageFunc = func(_ context.Context, _ []byte, _, _ string) (*SingleItemTriage, error) {
		return &SingleItemTriage{ContainsBookProb: 0.01}, nil
	}
	if _, err := mock.IdentifySingleItem(ctx, imgBytes, "image/jpeg", "AIza-fake", ""); !errors.Is(err, ErrNoBooksDetected) {
		t.Fatalf("expected ErrNoBooksDetected, got %v", err)
	}

	// AnalyzeBookshelf propagates missing API key error.
	if _, err := noKey.AnalyzeBookshelf(ctx, imgBytes, "image/jpeg", "", "", ScanModeSingleShelf); !errors.Is(err, ErrMissingAPIKey) {
		t.Fatalf("expected ErrMissingAPIKey from AnalyzeBookshelf, got %v", err)
	}
}

func TestVisionPurePipelineConcurrentRace(t *testing.T) {
	raw := `{"items":[{"box_2d":[10,10,200,80],"title":"Asterix","series_name":"Asterix","volume_number":"1","isbn":"978-0-306-40615-7","confidence":"high"}]}`
	imgBytes := makeSyntheticJPEG(t, 64, 64)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			books, err := ParseAndSortShelfResponse(raw)
			if err != nil || len(books) != 1 {
				t.Errorf("ParseAndSortShelfResponse failed: len=%d err=%v", len(books), err)
				return
			}
			_ = DeduplicateAcrossScans(books)
			_ = ScoreDetections(books, books, 1, []string{"asterix|2"})
			_ = SanitizeISBN("978-0-306-40615-7")
			if _, _, _, err := normalizeImageForVision(imgBytes, "image/jpeg"); err != nil {
				t.Errorf("normalizeImageForVision failed: %v", err)
			}
		}()
	}
	wg.Wait()
}

func BenchmarkParseAndSortShelfResponse(b *testing.B) {
	var items []string
	for i := 0; i < 40; i++ {
		items = append(items, fmt.Sprintf(`{"box_2d":[%d,%d,%d,%d],"title":"Book %d","series_name":"Series %d","volume_number":"%d","isbn":"9780306406157","confidence":"high"}`,
			(i/10)*200, (i%10)*90, (i/10)*200+180, (i%10)*90+70, i, i%5, i+1))
	}
	raw := `{"items":[` + strings.Join(items, ",") + `]}`
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := ParseAndSortShelfResponse(raw); err != nil {
			b.Fatalf("ParseAndSortShelfResponse: %v", err)
		}
	}
}

func BenchmarkRecoverTruncatedItems(b *testing.B) {
	var items []string
	for i := 0; i < 25; i++ {
		items = append(items, fmt.Sprintf(`{"title":"Album %d","series_name":"BD","volume_number":"%d"}`, i, i+1))
	}
	raw := `{"items":[` + strings.Join(items, ",") + `,{"title":"CutOff`
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, ok := recoverTruncatedItems(raw); !ok {
			b.Fatal("expected recovery ok")
		}
	}
}

func BenchmarkSanitizeISBN(b *testing.B) {
	for i := 0; i < b.N; i++ {
		_ = SanitizeISBN("978-0-306-40615-7")
		_ = SanitizeISBN("0-8044-2957-x")
	}
}

func BenchmarkScoreDetections(b *testing.B) {
	predicted := make([]DetectedBook, 60)
	expected := make([]DetectedBook, 60)
	for i := range predicted {
		db := DetectedBook{
			Title:        fmt.Sprintf("Title %d", i),
			SeriesName:   fmt.Sprintf("Series %d", i%10),
			VolumeNumber: fmt.Sprintf("%d", i%15+1),
			ISBN:         "9780306406157",
		}
		predicted[i] = db
		expected[i] = db
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = ScoreDetections(predicted, expected, len(predicted), []string{"series 1|99"})
	}
}

func BenchmarkNormalizeImageForVision(b *testing.B) {
	data := makeSyntheticJPEG(b, 640, 480)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, _, err := normalizeImageForVision(data, "image/jpeg"); err != nil {
			b.Fatalf("normalizeImageForVision: %v", err)
		}
	}
}

func BenchmarkEncodeJPEGNormalizedCrop(b *testing.B) {
	src := image.NewRGBA(image.Rect(0, 0, 800, 600))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := encodeJPEGNormalizedCrop(src, [4]int{100, 100, 700, 500}, minUpscaleWidthPx); err != nil {
			b.Fatalf("encodeJPEGNormalizedCrop: %v", err)
		}
	}
}

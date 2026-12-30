package vision

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"
	"sync/atomic"
	"testing"
)

func TestPass2RouteDetectedBookContradictionFailsSafe(t *testing.T) {
	highNum := 0.99
	rd := RouteDetectedBook(DetectedBook{
		Title:      "Test",
		Confidence: "low",
	}, &highNum)
	if rd.ReviewStatus != ReviewStatusNeedsReview {
		t.Fatalf("expected low+0.99 contradiction to route to needs_review, got %q", rd.ReviewStatus)
	}
	if !hasWarning(rd.Warnings, "confidence_mismatch") {
		t.Fatalf("expected confidence_mismatch warning, got %v", rd.Warnings)
	}
	if rd.ConfidenceScore >= ConfidenceAcceptThreshold {
		t.Fatalf("expected downgraded confidence score < %.2f, got %.2f", ConfidenceAcceptThreshold, rd.ConfidenceScore)
	}

	lowNum := 0.25
	rd2 := RouteDetectedBook(DetectedBook{
		Title:      "Test2",
		Confidence: "high",
	}, &lowNum)
	if rd2.ReviewStatus != ReviewStatusNeedsReview {
		t.Fatalf("expected high+0.25 contradiction to route to needs_review, got %q", rd2.ReviewStatus)
	}
}

func TestPass2EncodeJPEGNormalizedCropCapsUpscaleHeight(t *testing.T) {
	// Tall narrow source crop: 300x3400 inside a 1000x3400 image.
	src := image.NewRGBA(image.Rect(0, 0, 1000, 3400))
	raw, err := encodeJPEGNormalizedCrop(src, [4]int{0, 0, 1000, 300}, minUpscaleWidthPx)
	if err != nil {
		t.Fatalf("encodeJPEGNormalizedCrop: %v", err)
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("jpeg.DecodeConfig: %v", err)
	}
	if cfg.Height > 4096 {
		t.Fatalf("expected upscaled height <= 4096, got %dx%d", cfg.Width, cfg.Height)
	}
	if int64(cfg.Width)*int64(cfg.Height) > 4_000_000 {
		t.Fatalf("expected upscaled pixels <= 4M, got %dx%d", cfg.Width, cfg.Height)
	}
}

func TestPass2RunBatchExtractionCapsAndWorkers(t *testing.T) {
	items := make([]BatchItemRequest, maxBatchExtractionItems+5)
	for i := range items {
		items[i] = BatchItemRequest{ID: fmt.Sprintf("img-%d", i)}
	}
	var inFlight, peak atomic.Int32
	sum := RunBatchExtraction(context.Background(), items, func(_ context.Context, item BatchItemRequest) (string, error) {
		cur := inFlight.Add(1)
		for {
			old := peak.Load()
			if cur <= old || peak.CompareAndSwap(old, cur) {
				break
			}
		}
		defer inFlight.Add(-1)
		return fmt.Sprintf(`{"items":[{"box_2d":[10,10,100,100],"title":"%s","item_type":"book","confidence":"high"}]}`, item.ID), nil
	}, BatchOptions{MaxWorkers: 3})

	if sum.SucceededItems != maxBatchExtractionItems || sum.FailedItems != 5 {
		t.Fatalf("expected %d succeeded / 5 failed (cap), got succeeded=%d failed=%d",
			maxBatchExtractionItems, sum.SucceededItems, sum.FailedItems)
	}
	if peak.Load() > 3 {
		t.Fatalf("expected peak workers <= 3, got %d", peak.Load())
	}
}

func TestPass2SortRoutedDetectionsByShelfOrder(t *testing.T) {
	items := []RoutedDetection{
		{Book: DetectedBook{Title: "Row2-Right", Box2D: [4]int{500, 300, 800, 400}}},
		{Book: DetectedBook{Title: "Row1-Right", Box2D: [4]int{50, 200, 350, 300}}},
		{Book: DetectedBook{Title: "Row2-Left", Box2D: [4]int{510, 50, 810, 150}}},
		{Book: DetectedBook{Title: "Row1-Left", Box2D: [4]int{50, 20, 350, 120}}},
	}
	SortRoutedDetectionsByShelf(items)
	want := []string{"Row1-Left", "Row1-Right", "Row2-Left", "Row2-Right"}
	for i, w := range want {
		if items[i].Book.Title != w {
			t.Fatalf("pos %d: got %q, want %q", i, items[i].Book.Title, w)
		}
	}
}

func BenchmarkDeduplicateRoutedDetections(b *testing.B) {
	items := make([]RoutedDetection, 300)
	for i := range items {
		items[i] = RoutedDetection{
			Book: DetectedBook{
				Box2D:        [4]int{(i / 30) * 100, (i % 30) * 30, (i/30)*100 + 90, (i%30)*30 + 25},
				Title:        fmt.Sprintf("Album %d", i%200),
				SeriesName:   fmt.Sprintf("Series %d", i%40),
				VolumeNumber: fmt.Sprintf("%d", (i%20)+1),
				Confidence:   "high",
			},
			ConfidenceScore: 0.9,
			ReviewStatus:    ReviewStatusAccepted,
		}
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = DeduplicateRoutedDetections(items)
	}
}

func BenchmarkSortRoutedDetectionsByShelf(b *testing.B) {
	base := make([]RoutedDetection, 300)
	for i := range base {
		base[i] = RoutedDetection{
			Book: DetectedBook{
				Box2D: [4]int{((i * 37) % 800), ((i * 53) % 900), ((i * 37) % 800) + 120, ((i * 53) % 900) + 40},
				Title: fmt.Sprintf("Book %d", i),
			},
		}
	}
	buf := make([]RoutedDetection, len(base))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		copy(buf, base)
		SortRoutedDetectionsByShelf(buf)
	}
}

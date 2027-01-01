package vision

import (
	"testing"
)

func TestVisionHardenR31_ISBNAndTileBounds(t *testing.T) {
	isbn := SanitizeISBN("  978-3-16-148410-0 (bound)  ")
	if !IsValidISBN13(isbn) {
		t.Fatalf("expected valid ISBN-13, got %q", isbn)
	}

	bands := []shelfBand{
		{Box2D: [4]int{0, 0, 100, 1000}, EstimatedBooks: 5},
	}
	tiles := planTiles(bands, 1000)
	if len(tiles) == 0 {
		t.Fatal("expected non-empty tile plan")
	}
}

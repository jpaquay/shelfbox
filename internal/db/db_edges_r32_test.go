package db

import (
	"testing"
)

func TestDBHelpersEdgesR32_CoverURLAndSearch(t *testing.T) {
	// Test CoverURLForItem edge cases
	url1 := CoverURLForItem("item-123", "shared:abcd1234567890ef.jpg")
	if url1 == "" {
		t.Fatal("expected non-empty cover URL")
	}

	url2 := CoverURLForItem("", "cover.jpg")
	if url2 != "" {
		t.Fatalf("expected empty cover URL for empty itemID, got %q", url2)
	}

	url3 := CoverURLForItem("item-123", "")
	if url3 != "" {
		t.Fatalf("expected empty cover URL for empty coverPath, got %q", url3)
	}
}

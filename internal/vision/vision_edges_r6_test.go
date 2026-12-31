package vision

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestVisionEdgesR6_ISBNAndNormalizationConcurrencyAndEdgeCases(t *testing.T) {
	// Concurrent ISBN validation & sanitization, title folding, and key probing under -race.
	var wg sync.WaitGroup
	workers := 20
	iterations := 50

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(time.Millisecond * 2)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"candidates":[]}`))
	}))
	defer srv.Close()

	safeKey := "AIza" + strings.Repeat("X", 35)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				// ISBN sanitization & checks
				isbnRaw := " 978-0-306-40615-7 "
				sanitized := SanitizeISBN(isbnRaw)
				if sanitized != "9780306406157" {
					t.Errorf("unexpected sanitized ISBN: %q", sanitized)
				}
				if !IsValidISBN13("9780306406157") {
					t.Errorf("expected valid ISBN-13")
				}
				if IsValidISBN13("9780306406150") {
					t.Errorf("expected invalid ISBN-13 checksum")
				}

				// FoldLatin & string utilities
				folded := FoldLatin("ÀâÉîçÔù")
				if folded == "" {
					t.Errorf("expected non-empty folded string")
				}

				// Key probe under concurrent load
				ctx, cancel := context.WithTimeout(context.Background(), time.Second*2)
				res := ProbeGeminiAPIKey(ctx, safeKey, srv.URL)
				cancel()
				_ = res
			}
		}(i)
	}
	wg.Wait()
}

func TestVisionEdgesR6_InvalidKeyFormats(t *testing.T) {
	// Test various invalid formats without using synthetic AIzaSy literals
	invalidKeys := []string{
		"",
		"short",
		"AIza_too_short",
		"AIza" + strings.Repeat("X", 5), // too short
	}
	for _, k := range invalidKeys {
		res := ProbeGeminiAPIKey(context.Background(), k)
		if res.Valid {
			t.Errorf("expected key %q to be invalid", k)
		}
	}
}

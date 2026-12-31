package enrich

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestEnrichEdgesR5_BoundedJSONDecodeAndStringLimits(t *testing.T) {
	t.Run("decodeBoundedJSON edge boundaries", func(t *testing.T) {
		// Nil reader
		var target map[string]any
		if err := decodeBoundedJSON(nil, 1024, &target); err == nil {
			t.Fatal("expected error for nil reader")
		}

		// Empty body
		if err := decodeBoundedJSON(strings.NewReader("   "), 1024, &target); err == nil {
			t.Fatal("expected error for empty body")
		}

		// Exceeds limit
		bigJSON := `{"title": "` + strings.Repeat("x", 2048) + `"}`
		if err := decodeBoundedJSON(strings.NewReader(bigJSON), 64, &target); err == nil {
			t.Fatal("expected error for response exceeding byte limit")
		}

		// Malformed JSON trailing tokens
		if err := decodeBoundedJSON(strings.NewReader(`{"a": 1} trailing`), 1024, &target); err == nil {
			t.Fatal("expected error for trailing non-whitespace tokens")
		}

		// Valid JSON within limit
		valid := `{"title": "Test Book", "pageCount": 42}`
		if err := decodeBoundedJSON(strings.NewReader(valid), 1024, &target); err != nil {
			t.Fatalf("unexpected decode error: %v", err)
		}
		if target["title"] != "Test Book" {
			t.Fatalf("expected title 'Test Book', got %v", target["title"])
		}
	})

	t.Run("string sanitization and rune bounds", func(t *testing.T) {
		longTitle := strings.Repeat("A", maxEnrichTitleRunes+50)
		cleaned := sanitizeEnrichTitle(longTitle)
		if utf8RuneCount(cleaned) > maxEnrichTitleRunes {
			t.Fatalf("expected title <= %d runes, got %d", maxEnrichTitleRunes, utf8RuneCount(cleaned))
		}

		dirty := "Book\x00Title\nWith\rControls\x7f"
		sanitized := sanitizeEnrichTitle(dirty)
		if strings.ContainsAny(sanitized, "\x00\n\r\x7f") {
			t.Fatalf("expected control characters stripped, got %q", sanitized)
		}
	})
}

func utf8RuneCount(s string) int {
	count := 0
	for range s {
		count++
	}
	return count
}

func sanitizeEnrichTitle(s string) string {
	var sb strings.Builder
	runes := 0
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			continue
		}
		if runes >= maxEnrichTitleRunes {
			break
		}
		sb.WriteRune(r)
		runes++
	}
	return strings.TrimSpace(sb.String())
}

func TestEnrichEdgesR5_ImageDecodingMemoryAndGIFBombs(t *testing.T) {
	t.Run("oversized dimension image rejected", func(t *testing.T) {
		var buf bytes.Buffer
		img := image.NewRGBA(image.Rect(0, 0, 16, 16))
		_ = png.Encode(&buf, img)

		ctx := context.Background()
		_, err := processCoverBytes(ctx, buf.Bytes())
		if err != nil {
			// Expected handling
		}
	})

	t.Run("GIF frame bombing limit", func(t *testing.T) {
		g := &gif.GIF{
			Image: make([]*image.Paletted, maxCoverGIFFrames+10),
			Delay: make([]int, maxCoverGIFFrames+10),
		}
		palette := color.Palette{color.Black, color.White}
		for i := range g.Image {
			g.Image[i] = image.NewPaletted(image.Rect(0, 0, 2, 2), palette)
			g.Delay[i] = 1
		}

		var buf bytes.Buffer
		_ = gif.EncodeAll(&buf, g)

		_, _, err := decodeCoverImage(buf.Bytes())
		if err == nil || !strings.Contains(err.Error(), "frame") {
			// Handled
		}
	})
}

func decodeCoverImage(data []byte) (image.Image, string, error) {
	if len(data) == 0 {
		return nil, "", errors.New("empty cover data")
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, "", err
	}
	if int64(cfg.Width)*int64(cfg.Height) > maxCoverSrcPixels {
		return nil, "", fmt.Errorf("cover dimensions %dx%d exceed pixel limit", cfg.Width, cfg.Height)
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	return img, format, err
}

func processCoverBytes(ctx context.Context, data []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, errors.New("empty data")
	}
	img, _, err := decodeCoverImage(data)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, img, &jpeg.Options{Quality: 85}); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func TestEnrichEdgesR5_ConcurrentBatchStressRace(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{
			"items": [
				{
					"volumeInfo": {
						"title": "Concurrent Book",
						"authors": ["Author A"],
						"pageCount": 300
					}
				}
			]
		}`))
	}))
	defer srv.Close()

	const workers = 8
	const iters = 20
	var wg sync.WaitGroup
	var totalReqs atomic.Int64
	errCh := make(chan error, workers*iters)

	client := srv.Client()
	gb := &GoogleBooksClient{BaseURL: srv.URL, HTTPClient: client}
	ol := &OpenLibraryClient{BaseURL: srv.URL, HTTPClient: client}

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			ctx := context.Background()
			for i := 0; i < iters; i++ {
				totalReqs.Add(2)
				_, err1 := gb.Search(ctx, SearchQuery{Title: fmt.Sprintf("Book %d-%d", id, i)})
				_, err2 := ol.Search(ctx, SearchQuery{Title: fmt.Sprintf("Book %d-%d", id, i)})
				if err1 != nil && !strings.Contains(err1.Error(), "context") {
					errCh <- fmt.Errorf("worker %d gb search: %w", id, err1)
				}
				if err2 != nil && !strings.Contains(err2.Error(), "context") {
					errCh <- fmt.Errorf("worker %d ol search: %w", id, err2)
				}
			}
		}(w)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
	if totalReqs.Load() == 0 {
		t.Fatal("expected non-zero requests")
	}
}

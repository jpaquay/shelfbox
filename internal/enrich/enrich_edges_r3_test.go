package enrich

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestEnrichEdgesR3_MalformedPayloadsAndTimeoutBounds(t *testing.T) {
	t.Run("malformed and truncated JSON payloads across clients", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"items": [{"volumeInfo": {"title": "Truncated`))
		}))
		defer srv.Close()

		ctx := context.Background()
		client := srv.Client()

		gb := &GoogleBooksClient{BaseURL: srv.URL, HTTPClient: client}
		if _, err := gb.Search(ctx, SearchQuery{Title: "Test"}); err == nil {
			t.Fatal("expected error on truncated JSON response")
		}

		ol := &OpenLibraryClient{BaseURL: srv.URL, HTTPClient: client}
		if _, err := ol.Search(ctx, SearchQuery{Title: "Test"}); err == nil {
			t.Fatal("expected error on truncated JSON response")
		}

		ab := &AppleBooksClient{BaseURL: srv.URL, HTTPClient: client}
		if _, err := ab.Search(ctx, SearchQuery{Title: "Test"}); err == nil {
			t.Fatal("expected error on truncated JSON response")
		}

		wiki := &WikipediaClient{BaseURLTemplate: srv.URL + "/%s", HTTPClient: client}
		if _, err := wiki.openSearch(ctx, srv.URL, "Test"); err == nil {
			t.Fatal("expected error on malformed Wikipedia openSearch response")
		}
	})

	t.Run("context timeout propagation and cancellation", func(t *testing.T) {
		slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-time.After(200 * time.Millisecond):
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{}`))
			case <-r.Context().Done():
			}
		}))
		defer slowSrv.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		defer cancel()

		gb := &GoogleBooksClient{BaseURL: slowSrv.URL, HTTPClient: slowSrv.Client()}
		if _, err := gb.Search(ctx, SearchQuery{Title: "Timeout"}); !errors.Is(err, context.DeadlineExceeded) && err == nil {
			t.Fatalf("expected deadline exceeded or context error, got %v", err)
		}
	})

	t.Run("cover compression with corrupt and extreme image payloads", func(t *testing.T) {
		if _, _, _, err := compressAndSanitizeCover([]byte("not-an-image"), ".jpg", "image/jpeg"); err == nil {
			t.Fatal("expected error compressing corrupt image bytes")
		}

		img := image.NewRGBA(image.Rect(0, 0, 0, 0))
		var buf bytes.Buffer
		_ = png.Encode(&buf, img)
		if _, _, _, err := compressAndSanitizeCover(buf.Bytes(), ".png", "image/png"); err == nil {
			t.Fatal("expected error on zero dimension image")
		}
	})

	t.Run("concurrent race stress test across batch search and clients", func(t *testing.T) {
		mockSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"items":[{"volumeInfo":{"title":"Race Book","authors":["Author R"],"pageCount":100}}]}`))
		}))
		defer mockSrv.Close()

		gb := &GoogleBooksClient{BaseURL: mockSrv.URL, HTTPClient: mockSrv.Client()}
		var wg sync.WaitGroup
		var successCount atomic.Int32

		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				cands, err := gb.Search(ctx, SearchQuery{Title: fmt.Sprintf("Book %d", id)})
				if err == nil && len(cands) > 0 {
					successCount.Add(1)
				}
			}(i)
		}
		wg.Wait()

		if successCount.Load() != 16 {
			t.Fatalf("expected 16 successful concurrent searches, got %d", successCount.Load())
		}
	})
}

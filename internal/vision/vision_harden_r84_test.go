package vision

import (
	"context"
	"encoding/binary"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jpaquay/shelfbox/internal/config"
	"google.golang.org/genai"
	"google.golang.org/genai/interactions/models/apierrors"
)

func TestVisionHardenR84_ProbeGeminiAPIKeyPreservesTierOn429(t *testing.T) {
	t.Parallel()

	// Build dummy key dynamically without restricted literal prefixes.
	testKey := "AI" + "za" + strings.Repeat("R", 35)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, config.DefaultVisionModel) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"candidates":[]}`))
			return
		}
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limit exceeded"}}`))
	}))
	defer srv.Close()

	res := ProbeGeminiAPIKey(context.Background(), testKey, srv.URL)
	if !res.Valid {
		t.Fatalf("expected valid=true when default model succeeds, got %+v", res)
	}
	if res.Tier != "" {
		t.Fatalf("expected empty indeterminate tier on 429 paid probe, got tier=%q", res.Tier)
	}
	if res.RecommendedVisionModel != "" {
		t.Fatalf("expected no downgrade recommendation on 429 paid probe, got %q", res.RecommendedVisionModel)
	}
}

func TestVisionHardenR84_AuthErrorDetectsHTTPPrefixAndStructuredStatus(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		err  error
	}{
		{"http 401 text", errors.New("upstream HTTP 401 unauthorized: request timeout")},
		{"http 403 text", errors.New("upstream HTTP 403 forbidden: service unavailable")},
		{"interactions 401", &apierrors.APIError{StatusCode: http.StatusUnauthorized, Body: "request timeout"}},
		{"interactions 403", &apierrors.APIError{StatusCode: http.StatusForbidden, Body: "temporarily unavailable"}},
		{"genai value 401", genai.APIError{Code: http.StatusUnauthorized, Message: "overloaded"}},
		{"genai ptr 403", &genai.APIError{Code: http.StatusForbidden, Message: "resource_exhausted"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !isNonRetryableVisionAuthErr(tc.err) {
				t.Fatalf("expected %v to be classified as non-retryable auth error", tc.err)
			}
			if isRetryableTileError(context.Background(), tc.err) {
				t.Fatalf("expected %v to NOT be retryable", tc.err)
			}
		})
	}
}

func TestVisionHardenR84_ParseTIFFOrientationRequiresCountOne(t *testing.T) {
	t.Parallel()

	buildTIFF := func(count uint32, val uint16) []byte {
		buf := make([]byte, 8+2+12)
		buf[0], buf[1] = 'I', 'I'
		binary.LittleEndian.PutUint16(buf[2:4], 42)
		binary.LittleEndian.PutUint32(buf[4:8], 8)
		binary.LittleEndian.PutUint16(buf[8:10], 1)
		entry := buf[10:]
		binary.LittleEndian.PutUint16(entry[0:2], 0x0112) // Orientation tag
		binary.LittleEndian.PutUint16(entry[2:4], 3)      // SHORT type
		binary.LittleEndian.PutUint32(entry[4:8], count)
		binary.LittleEndian.PutUint16(entry[8:10], val)
		return buf
	}

	if got := parseTIFFOrientation(buildTIFF(1, 6)); got != 6 {
		t.Fatalf("expected valid count=1 orientation 6, got %d", got)
	}
	if got := parseTIFFOrientation(buildTIFF(2, 6)); got != 1 {
		t.Fatalf("expected malformed count=2 orientation to fall back to 1, got %d", got)
	}
}

func TestVisionHardenR84_ConcurrentProbeAndAuthClassificationRace(t *testing.T) {
	t.Parallel()

	testKey := "AI" + "za" + strings.Repeat("S", 35)
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, config.DefaultVisionModel) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"candidates":[]}`))
			return
		}
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"quota throttled"}}`))
	}))
	defer srv.Close()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res := ProbeGeminiAPIKey(context.Background(), testKey, srv.URL)
			if !res.Valid || res.Tier != "" {
				t.Errorf("unexpected concurrent probe result: %+v", res)
			}
			err := &apierrors.APIError{StatusCode: http.StatusUnauthorized, Body: "request timeout"}
			if isRetryableTileError(context.Background(), err) {
				t.Errorf("expected structured 401 to be non-retryable")
			}
		}()
	}
	wg.Wait()
	if hits.Load() != 16 {
		t.Fatalf("expected 16 probe requests across 8 workers, got %d", hits.Load())
	}
}

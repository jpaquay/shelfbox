package vision

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"google.golang.org/genai/interactions/models/apierrors"
)

func TestVisionParserBoundsAndTruncatedRecoveryCaps(t *testing.T) {
	// 1. Oversized payloads rejected before JSON decode.
	oversized := `{"items":[{"box_2d":[0,0,10,10],"title":"` + strings.Repeat("a", maxVisionResponseBytes) + `"}]}`
	if _, err := ParseVisionResponseStrict(oversized); err == nil || !strings.Contains(err.Error(), "byte limit") {
		t.Fatalf("expected strict parser byte limit error, got %v", err)
	}
	if _, err := ParseAndSortShelfResponse(oversized); err == nil || !strings.Contains(err.Error(), "byte limit") {
		t.Fatalf("expected shelf parser byte limit error, got %v", err)
	}

	// 2. Excess item count rejected.
	var many strings.Builder
	many.WriteString(`{"items":[`)
	for i := 0; i < maxVisionItems+1; i++ {
		if i > 0 {
			many.WriteByte(',')
		}
		fmt.Fprintf(&many, `{"box_2d":[10,%d,100,%d],"title":"Book %d","confidence":"high"}`, (i%900)+1, (i%900)+10, i)
	}
	many.WriteString(`]}`)
	if _, err := ParseVisionResponseStrict(many.String()); err == nil || !strings.Contains(err.Error(), "maximum") {
		t.Fatalf("expected strict parser item cap error, got %v", err)
	}
	if _, err := ParseAndSortShelfResponse(many.String()); err == nil || !strings.Contains(err.Error(), "maximum") {
		t.Fatalf("expected shelf parser item cap error, got %v", err)
	}

	// 3. recoverTruncatedItems caps recovered objects at maxVisionItems.
	var trunc strings.Builder
	trunc.WriteString(`{"items":[`)
	for i := 0; i < maxVisionItems+15; i++ {
		if i > 0 {
			trunc.WriteByte(',')
		}
		fmt.Fprintf(&trunc, `{"box_2d":[10,10,100,50],"title":"T%d"}`, i)
	}
	// intentionally omit closing ]} to trigger truncation recovery
	recovered, ok := recoverTruncatedItems(trunc.String())
	if !ok || len(recovered) != maxVisionItems {
		t.Fatalf("expected truncated recovery capped at %d, got ok=%v len=%d", maxVisionItems, ok, len(recovered))
	}

	// 4. Oversized string fields truncated cleanly in both parsers.
	longTitle := strings.Repeat("é", 800)
	longLang := strings.Repeat("f", 100)
	payload := fmt.Sprintf(`{"items":[{"box_2d":[10,10,100,60],"title":"%s","authors":"%s","volume_number":"%s","language":"%s","confidence":"high"}]}`,
		longTitle, longTitle, strings.Repeat("9", 120), longLang)

	strictRes, err := ParseVisionResponseStrict(payload)
	if err != nil {
		t.Fatalf("ParseVisionResponseStrict: %v", err)
	}
	if len(strictRes.Items) != 1 {
		t.Fatalf("expected 1 strict item, got %d", len(strictRes.Items))
	}
	gotStrict := strictRes.Items[0].Book
	if utf8.RuneCountInString(gotStrict.Title) != maxVisionFieldRunes ||
		utf8.RuneCountInString(gotStrict.Authors) != maxVisionFieldRunes ||
		len(gotStrict.VolumeNumber) != 64 ||
		len(gotStrict.Language) != 16 {
		t.Fatalf("strict field bounds not enforced: title=%d authors=%d vol=%d lang=%d",
			utf8.RuneCountInString(gotStrict.Title), utf8.RuneCountInString(gotStrict.Authors),
			len(gotStrict.VolumeNumber), len(gotStrict.Language))
	}

	shelfRes, err := ParseAndSortShelfResponse(payload)
	if err != nil {
		t.Fatalf("ParseAndSortShelfResponse: %v", err)
	}
	if len(shelfRes) != 1 || utf8.RuneCountInString(shelfRes[0].Title) != maxVisionFieldRunes {
		t.Fatalf("shelf field bounds not enforced: %+v", shelfRes)
	}
}

func TestComputeRetryDelayOverflowSafetyAndConcurrentParsers(t *testing.T) {
	// Huge Retry-After must clamp to maxTileRetryDelay without int64 wraparound.
	hugeErr := &apierrors.APIError{
		StatusCode:  http.StatusTooManyRequests,
		RawResponse: &http.Response{Header: http.Header{"Retry-After": []string{"9999999999999999999"}}},
	}
	if d := computeRetryDelay(hugeErr, 0, 100*time.Millisecond); d != maxTileRetryDelay {
		t.Fatalf("expected huge Retry-After clamped to %v, got %v", maxTileRetryDelay, d)
	}

	// Huge attempt count must never shift-overflow negative or zero.
	for _, attempt := range []int{0, 10, 62, 63, 1000} {
		d := computeRetryDelay(nil, attempt, 100*time.Millisecond)
		if d <= 0 || d > maxTileRetryDelay {
			t.Fatalf("attempt=%d produced out-of-range delay %v", attempt, d)
		}
	}

	// Tiny baseDelay (< 4ns) must not divide/mod by zero.
	if d := computeRetryDelay(nil, 2, time.Nanosecond); d <= 0 || d > maxTileRetryDelay {
		t.Fatalf("expected safe positive delay for 1ns baseDelay, got %v", d)
	}

	// BatchOptions.MaxAttempts upper bound cap.
	norm := (BatchOptions{MaxAttempts: 9999}).normalized()
	if norm.MaxAttempts != maxBatchMaxAttempts {
		t.Fatalf("expected MaxAttempts capped at %d, got %d", maxBatchMaxAttempts, norm.MaxAttempts)
	}

	// Concurrent strict/lenient parsing and delay calculation under -race.
	var wg sync.WaitGroup
	sample := "```json\n{\"items\":[{\"box_2d\":[10,10,120,70],\"title\":\"Dune\",\"confidence_score\":0.88}]}\n```"
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if res, err := ParseVisionResponseStrict(sample); err != nil || len(res.Accepted) != 1 {
				t.Errorf("concurrent strict parse failed: res=%+v err=%v", res, err)
			}
			if books, err := ParseAndSortShelfResponse(sample); err != nil || len(books) != 1 {
				t.Errorf("concurrent shelf parse failed: books=%+v err=%v", books, err)
			}
			_ = computeRetryDelay(hugeErr, idx+50, 50*time.Millisecond)
		}(i)
	}
	wg.Wait()
}

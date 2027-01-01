package enrich

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/gif"
	"math"
	"sync"
	"testing"

	"github.com/jpaquay/shelfbox/internal/aiclient"
	"google.golang.org/genai"
	"google.golang.org/genai/interactions/models/interactions"
)

func TestEnrichHardenR37_CountSearchQueriesSaturation(t *testing.T) {
	t.Parallel()

	gtType := interactions.GroundingToolCountTypeGoogleSearch
	huge := math.MaxInt - 5
	ten := 10
	interaction := &interactions.Interaction{
		Usage: &interactions.Usage{
			GroundingToolCount: []interactions.GroundingToolCount{
				{Type: &gtType, Count: &huge},
				{Type: &gtType, Count: &ten},
			},
		},
	}

	got := CountSearchQueries(interaction)
	if got != math.MaxInt {
		t.Fatalf("CountSearchQueries overflowed: got %d, want %d", got, math.MaxInt)
	}
}

func TestEnrichHardenR37_FetchSummaryNilInteractionsClient(t *testing.T) {
	t.Parallel()

	g := &GeminiSummaryFallback{
		ServerTarget: aiclient.ForAPIKey("dummy-key-r37"),
		clientFactory: func(ctx context.Context, target aiclient.Target) (*genai.Client, error) {
			// Simulate a partially initialized client without Interactions wired.
			return &genai.Client{}, nil
		},
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := g.FetchSummaryForTarget(context.Background(), SearchQuery{Title: "Dune"}, g.ServerTarget, "")
			if err == nil {
				t.Errorf("expected error for nil Interactions client")
			}
		}()
	}
	wg.Wait()
}

func TestEnrichHardenR37_CoverGIFBoundsAndValidFrame(t *testing.T) {
	t.Parallel()

	pal := color.Palette{color.Black, color.White}
	frame := image.NewPaletted(image.Rect(0, 0, 8, 8), pal)
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, &gif.GIF{
		Image: []*image.Paletted{frame},
		Delay: []int{0},
	}); err != nil {
		t.Fatalf("gif.EncodeAll: %v", err)
	}

	out, outExt, outMime, err := compressAndSanitizeCover(buf.Bytes(), ".gif", "image/gif")
	if err != nil {
		t.Fatalf("compressAndSanitizeCover valid gif failed: %v", err)
	}
	if outExt != ".gif" || outMime != "image/gif" || len(out) == 0 {
		t.Fatalf("unexpected output: ext=%q mime=%q len=%d", outExt, outMime, len(out))
	}
}

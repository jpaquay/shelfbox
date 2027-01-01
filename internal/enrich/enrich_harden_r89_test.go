package enrich

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestEnrichHardenR89_TitleMatchesVolumeUnicodeDashRangesAndQualifiers(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		title string
		vol   string
		want  bool
	}{
		{"en-dash range rejects first", "chronicle 1–2", "1", false},
		{"en-dash range rejects second", "chronicle 1–2", "2", false},
		{"spaced en-dash range rejects first", "chronicle 1 – 2", "1", false},
		{"spaced en-dash range rejects second", "chronicle 1 – 2", "2", false},
		{"em-dash range rejects first", "chronicle 1—2", "1", false},
		{"em-dash range rejects second", "chronicle 1—2", "2", false},
		{"spaced em-dash range rejects first", "chronicle 1 — 2", "1", false},
		{"spaced em-dash range rejects second", "chronicle 1 — 2", "2", false},
		{"en-dash subtitle allows match", "chronicle 1 – prologue", "1", true},
		{"em-dash subtitle allows match", "chronicle 1 — chapter one", "1", true},
		{"en-dash bis qualifier rejected", "chronicle 1–bis", "1", false},
		{"em-dash ter qualifier rejected", "chronicle 1—ter", "1", false},
		{"en-dash quater qualifier rejected", "chronicle 1 – quater", "1", false},
		{"ascii range still rejected", "chronicle 1-2", "1", false},
		{"slash range still rejected", "chronicle 1/2", "2", false},
		{"exact volume 2 unaffected", "chronicle tome 2 – sequel", "2", true},
		{"compound en-dash volume matches", "chronicle 1–2", "1–2", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := titleMatchesVolume(tc.title, tc.vol); got != tc.want {
				t.Fatalf("titleMatchesVolume(%q, %q) = %v, want %v", tc.title, tc.vol, got, tc.want)
			}
		})
	}
}

func TestEnrichHardenR89_RankAndDedupPenalizesUnicodeDashRangeMismatch(t *testing.T) {
	t.Parallel()

	q := SearchQuery{
		SeriesName:   "Sample Saga",
		VolumeNumber: "1",
		Title:        "Sample Saga",
	}
	exact := MetadataCandidate{Source: "open_library", Title: "Sample Saga 1 – Opening"}
	omnibus := MetadataCandidate{Source: "open_library", Title: "Sample Saga 1–2"}

	ranked := rankAndDedup(q, []MetadataCandidate{omnibus, exact})
	if len(ranked) != 2 {
		t.Fatalf("expected 2 ranked candidates, got %d (%+v)", len(ranked), ranked)
	}
	if ranked[0].Title != exact.Title {
		t.Fatalf("expected exact volume 1 candidate ranked first, got %q (score=%d) ahead of %q (score=%d)",
			ranked[0].Title, ranked[0].Score, ranked[1].Title, ranked[1].Score)
	}
	if ranked[0].Score <= ranked[1].Score {
		t.Fatalf("expected exact volume score (%d) > omnibus range score (%d)", ranked[0].Score, ranked[1].Score)
	}
}

func TestEnrichHardenR89_ConcurrentTitleMatchAndBatchCancelRace(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			if titleMatchesVolume("sample series 1–2", "1") {
				t.Errorf("worker %d: expected en-dash range mismatch", id)
			}
			if !titleMatchesVolume("sample series 2 — epilogue", "2") {
				t.Errorf("worker %d: expected em-dash subtitle match", id)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			sum := RunBatchSearch(ctx, []SearchQuery{
				{Title: "Item A"},
				{Title: "Item B"},
				{Title: "Item C"},
			}, func(callCtx context.Context, _ SearchQuery) ([]MetadataCandidate, error) {
				n := attempts.Add(1)
				if n%2 == 1 {
					cancel()
					return nil, errors.New("HTTP 503 service unavailable")
				}
				return []MetadataCandidate{{Source: "open_library", Title: "Item A"}}, callCtx.Err()
			}, BatchEnrichOptions{
				MaxAttempts: 3,
				MaxWorkers:  3,
				Sleep:       func(_ context.Context, _ time.Duration) error { return nil },
			})
			if sum.TotalItems != 3 {
				t.Errorf("worker %d: expected 3 total items, got %d", id, sum.TotalItems)
			}
		}(i)
	}
	wg.Wait()
}

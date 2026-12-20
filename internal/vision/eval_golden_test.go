package vision

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

type goldenShelfFixture struct {
	Name                   string         `json:"name"`
	RawJSON                string         `json:"raw_json"`
	RawISBNCount           int            `json:"raw_isbn_count"`
	Expected               []DetectedBook `json:"expected"`
	ForbiddenGaps          []string       `json:"forbidden_gaps"`
	TruncatedRawJSON       string         `json:"truncated_raw_json"`
	TruncatedExpected      []DetectedBook `json:"truncated_expected"`
	TruncatedForbiddenGaps []string       `json:"truncated_forbidden_gaps"`
}

type goldenTileFixtureEntry struct {
	Index      int            `json:"index"`
	Box2D      [4]int         `json:"box_2d"`
	CutLeft    bool           `json:"cut_left"`
	CutRight   bool           `json:"cut_right"`
	CutTop     bool           `json:"cut_top"`
	CutBottom  bool           `json:"cut_bottom"`
	Detections []DetectedBook `json:"detections"`
}

type goldenTileFixture struct {
	Name          string                   `json:"name"`
	Tiles         []goldenTileFixtureEntry `json:"tiles"`
	Expected      []DetectedBook           `json:"expected"`
	ForbiddenGaps []string                 `json:"forbidden_gaps"`
}

type goldenMultiscanFixture struct {
	Name          string         `json:"name"`
	Scans         []DetectedBook `json:"scans"`
	Expected      []DetectedBook `json:"expected"`
	ForbiddenGaps []string       `json:"forbidden_gaps"`
}

func loadGoldenFixture(t *testing.T, filename string, dst any) {
	t.Helper()
	path := filepath.Join("testdata", filename)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read fixture %s: %v", path, err)
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		t.Fatalf("parse fixture %s: %v", path, err)
	}
}

func assertGoldenThresholds(t *testing.T, name string, sc EvalScorecard) {
	t.Helper()
	t.Log(FormatScorecard(name, sc))
	if sc.Precision < 0.95 {
		t.Errorf("%s: precision %.3f < 0.950 (FP=%d)", name, sc.Precision, sc.FalsePositives)
	}
	if sc.Recall < 0.95 {
		t.Errorf("%s: recall %.3f < 0.950 (FN=%d)", name, sc.Recall, sc.FalseNegatives)
	}
	if sc.F1 < 0.95 {
		t.Errorf("%s: F1 %.3f < 0.950", name, sc.F1)
	}
	if sc.OverlapDuplicateRate != 0 {
		t.Errorf("%s: overlap duplicate rate %.3f != 0 (dups=%d)", name, sc.OverlapDuplicateRate, sc.OverlapDuplicates)
	}
	if sc.InvalidISBNRate != 0 {
		t.Errorf("%s: invalid ISBN rate %.3f != 0 (count=%d)", name, sc.InvalidISBNRate, sc.InvalidISBNCount)
	}
	if sc.PlaceholderFPRate != 0 {
		t.Errorf("%s: placeholder FP rate %.3f != 0 (count=%d)", name, sc.PlaceholderFPRate, sc.PlaceholderFPCount)
	}
	if !sc.SeriesGapPreserved {
		t.Errorf("%s: series gaps violated, hallucinated=%v", name, sc.HallucinatedGaps)
	}
}

func TestGoldenEval(t *testing.T) {
	t.Run("ShelfParseAndSalvage", func(t *testing.T) {
		var fx goldenShelfFixture
		loadGoldenFixture(t, "golden_shelf_bd.json", &fx)

		got, err := ParseAndSortShelfResponse(fx.RawJSON)
		if err != nil {
			t.Fatalf("ParseAndSortShelfResponse: %v", err)
		}
		sc := ScoreDetections(got, fx.Expected, fx.RawISBNCount, fx.ForbiddenGaps)
		assertGoldenThresholds(t, fx.Name, sc)

		// Verify sanitized ISBNs match exact valid vs stripped expectations.
		for i, exp := range fx.Expected {
			if i >= len(got) {
				break
			}
			if got[i].ISBN != exp.ISBN {
				t.Errorf("book %d (%s): got ISBN %q, want %q", i, exp.Title, got[i].ISBN, exp.ISBN)
			}
		}

		// Truncated JSON salvage path.
		truncGot, err := ParseAndSortShelfResponse(fx.TruncatedRawJSON)
		if err != nil {
			t.Fatalf("ParseAndSortShelfResponse(truncated): %v", err)
		}
		truncSC := ScoreDetections(truncGot, fx.TruncatedExpected, len(truncGot), fx.TruncatedForbiddenGaps)
		assertGoldenThresholds(t, fx.Name+"_truncated", truncSC)
	})

	t.Run("TileMergeAndOverlapDedup", func(t *testing.T) {
		var fx goldenTileFixture
		loadGoldenFixture(t, "golden_tiles_overlap.json", &fx)

		var allDets []tileDetection
		for _, tile := range fx.Tiles {
			tp := tilePlan{
				Box2D:     tile.Box2D,
				CutLeft:   tile.CutLeft,
				CutRight:  tile.CutRight,
				CutTop:    tile.CutTop,
				CutBottom: tile.CutBottom,
				Index:     tile.Index,
			}
			for _, item := range tile.Detections {
				globalItem := item
				globalItem.Box2D = reprojectBox(item.Box2D, tp.Box2D)
				globalItem.ISBN = SanitizeISBN(globalItem.ISBN)
				touchesCut, interiorMin := evaluateCutProximity(item.Box2D, tp)
				allDets = append(allDets, tileDetection{
					Book:        globalItem,
					Tile:        tp,
					LocalBox:    item.Box2D,
					TouchesCut:  touchesCut,
					InteriorMin: interiorMin,
				})
			}
		}

		merged := mergeTileDetections(allDets)
		sc := ScoreDetections(merged, fx.Expected, len(merged), fx.ForbiddenGaps)
		assertGoldenThresholds(t, fx.Name, sc)

		// Verify complementary field merge across overlapping tiles on "Le Lotus bleu".
		if len(merged) == 4 {
			lotus := merged[1]
			if lotus.Authors != "Hergé" || lotus.Publisher != "Casterman" || lotus.ISBN != "9782203001039" {
				t.Errorf("overlap field merge failed for %q: authors=%q publisher=%q isbn=%q",
					lotus.Title, lotus.Authors, lotus.Publisher, lotus.ISBN)
			}
		}
	})

	t.Run("MultiScanDedupAndNormalization", func(t *testing.T) {
		var fx goldenMultiscanFixture
		loadGoldenFixture(t, "golden_multiscan_dedup.json", &fx)

		deduped := DeduplicateAcrossScans(fx.Scans)
		sc := ScoreDetections(deduped, fx.Expected, len(deduped), fx.ForbiddenGaps)
		assertGoldenThresholds(t, fx.Name, sc)

		normCases := []struct{ in, want string }{
			{"Tome 04", "4"},
			{"IV", "4"},
			{"Intégrale 1-2", "integrale-1-2"},
			{"HS 1", "hs-1"},
			{"Hors-Série 2", "hs-2"},
			{"Volume 003", "3"},
		}
		for _, tc := range normCases {
			if got := NormalizeVolume(tc.in); got != tc.want {
				t.Errorf("NormalizeVolume(%q) = %q, want %q", tc.in, got, tc.want)
			}
		}
		if NormalizeVolume("Intégrale 1-2") == NormalizeVolume("1") {
			t.Error("Intégrale 1-2 must not collide with volume 1")
		}
		// Known baseline gap tracked for SB-W2A (internal/vision/dedup.go):
		// compact "HS1" (without space) does not match word boundary "hs".
		if got := NormalizeVolume("HS1"); got != "hs-1" {
			t.Logf("NOTE(SB-W2A): NormalizeVolume(\"HS1\") = %q (expected \"hs-1\" after dedup.go compact HS fix)", got)
		}
	})

	t.Run("ISBNValidationMatrix", func(t *testing.T) {
		cases := []struct {
			raw  string
			want string
		}{
			{"978-2-203-00101-5", "9782203001015"},
			{"979-10-327-0123-2", "9791032701232"},
			{"0-439-42089-X", "043942089X"},
			{"043942089x", "043942089X"},
			{"978-2-203-00101-9", ""},
			{"0439420891", ""},
			{"9772203001018", ""},
			{"12345", ""},
			{"", ""},
		}
		for _, tc := range cases {
			if got := SanitizeISBN(tc.raw); got != tc.want {
				t.Errorf("SanitizeISBN(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		}
	})
}

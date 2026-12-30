package vision

import (
	"math"
	"testing"
)

func FuzzParseAndSortShelfResponse(f *testing.F) {
	seeds := []string{
		"",
		"[]",
		"{}",
		`{"items":[]}`,
		`[{"title":"Tintin au Tibet","series_name":"Les Aventures de Tintin","volume_number":"20","authors":"Hergé","item_type":"comic","box_2d":[100,200,400,260]}]`,
		"```json\n" + `{"items":[{"title":"Dune","authors":"Frank Herbert","isbn":"978-0-441-17271-9","box_2d":[50,10,300,90]}]}` + "\n```",
		`{"items":[{"title":"Blacksad","volume_number":"1","box_2d":[10,20,200,80]},{"title":"Truncated","box_2d":[10,`,
		`[{"title":"Unknown","box_2d":[0,0,100,100]},{"title":"...","box_2d":[-500,2000,9999,-10]}]`,
		`{"items":[{"title":"Dup","series_name":"Asterix","volume_number":"Tome 01","box_2d":[10,10,100,50]},{"title":"Dup","series_name":"Astérix","volume_number":"I","box_2d":[12,12,102,52]}]}`,
		"\x00\xff\xfe{{{[[[",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, raw string) {
		books, err := ParseAndSortShelfResponse(raw)
		if err != nil {
			return
		}
		for i, b := range books {
			for j, coord := range b.Box2D {
				if coord < 0 || coord > 1000 {
					t.Fatalf("book[%d].Box2D[%d]=%d out of [0,1000]", i, j, coord)
				}
			}
			if b.Box2D[0] > b.Box2D[2] {
				t.Fatalf("book[%d] inverted vertical box: %v", i, b.Box2D)
			}
			if b.Box2D[1] > b.Box2D[3] {
				t.Fatalf("book[%d] inverted horizontal box: %v", i, b.Box2D)
			}
		}
	})
}

func FuzzNormalizeAndDedup(f *testing.F) {
	f.Add("Astérix & Obélix", "Tome IV bis", "Le Tour de Gaule", "Goscinny & Uderzo", "978-0-14-044913-6")
	f.Add("Les Aventures de Tintin", "Intégrale 01-03", "L'Étoile Mystérieuse", "Hergé", "0-306-40615-2")
	f.Add("Blacksad", "HS02", "Quelque part entre les ombres", "Canales", "0-8044-2957-X")
	f.Add("", "", "", "", "")
	f.Add("Œdipe / Straße", "vol. 000", "!!!---???", "José Núñez", "9780000000000")

	f.Fuzz(func(t *testing.T, seriesName, volumeNumber, title, authors, isbn string) {
		_ = FoldLatin(title)
		norm := NormalizeText(title)
		if again := NormalizeText(norm); again != norm {
			t.Fatalf("NormalizeText not idempotent: %q -> %q -> %q", title, norm, again)
		}
		_ = NormalizeVolume(volumeNumber)

		cleanISBN := SanitizeISBN(isbn)
		if cleanISBN != "" {
			if len(cleanISBN) != 10 && len(cleanISBN) != 13 {
				t.Fatalf("SanitizeISBN(%q) returned invalid length %d (%q)", isbn, len(cleanISBN), cleanISBN)
			}
			if len(cleanISBN) == 13 && !IsValidISBN13(cleanISBN) {
				t.Fatalf("SanitizeISBN(%q) returned invalid ISBN-13 %q", isbn, cleanISBN)
			}
			if len(cleanISBN) == 10 && !IsValidISBN10(cleanISBN) {
				t.Fatalf("SanitizeISBN(%q) returned invalid ISBN-10 %q", isbn, cleanISBN)
			}
		}

		keys := BookMatchKeys(seriesName, volumeNumber, title, authors, isbn)
		b := DetectedBook{
			SeriesName:   seriesName,
			VolumeNumber: volumeNumber,
			Title:        title,
			Authors:      authors,
			ISBN:         isbn,
		}
		_ = SameBookMetadata(b, b)
		deduped := DeduplicateAcrossScans([]DetectedBook{b, b})
		if len(keys) > 0 && len(deduped) != 1 {
			t.Fatalf("expected identical books with non-empty keys %v to deduplicate to 1, got %d", keys, len(deduped))
		}
	})
}

func FuzzTileGeometry(f *testing.F) {
	f.Add(0, 0, 1000, 1000, 0, 0, 1000, 1000)
	f.Add(100, 200, 400, 600, 50, 50, 500, 500)
	f.Add(-500, -500, 2000, 2000, 900, 900, 100, 100)
	f.Add(0, 0, 0, 0, 0, 0, 0, 0)
	f.Add(100000, -100000, -50, 50, 10, 20, 30, 40)

	f.Fuzz(func(t *testing.T, ly1, lx1, ly2, lx2, ty1, tx1, ty2, tx2 int) {
		local := [4]int{ly1, lx1, ly2, lx2}
		tile := [4]int{ty1, tx1, ty2, tx2}

		clamped := clampBox(local)
		for i, c := range clamped {
			if c < 0 || c > 1000 {
				t.Fatalf("clampBox(%v)[%d]=%d out of [0,1000]", local, i, c)
			}
		}

		reproj := reprojectBox(local, tile)
		for i, c := range reproj {
			if c < 0 || c > 1000 {
				t.Fatalf("reprojectBox(%v, %v)[%d]=%d out of [0,1000]", local, tile, i, c)
			}
		}

		for name, v := range map[string]float64{
			"boxIoU":               boxIoU(clamped, clampBox(tile)),
			"horizOverlapRatio":    horizOverlapRatio(clamped, clampBox(tile)),
			"verticalOverlapRatio": verticalOverlapRatio(clamped[0], clamped[2], clampBox(tile)[0], clampBox(tile)[2]),
		} {
			if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 1.000001 {
				t.Fatalf("%s returned out-of-range value %v", name, v)
			}
		}
	})
}

func FuzzParseVisionResponse(f *testing.F) {
	seeds := []string{
		"",
		"```",
		"```json",
		"```json\n{\"items\":[]}\n```",
		"```JSON\r\n{\"items\":[{\"box_2d\":[10,20,300,90],\"title\":\"Dune\",\"isbn\":\"978-0-441-17271-9\",\"confidence\":\"high\",\"confidence_score\":0.70}]}\r\n```",
		"```json\n{\"items\":[{\"box_2d\":[10,20,300,90],\"title\":\"Blurry\",\"isbn\":\"978-2-203-00101-9\",\"confidence\":\"medium\",\"confidence_score\":0.6999}]}",
		"```json\n{\"items\":[]}\n```\ntrailing",
		`[{"title":"ArrayRoot","box_2d":[0,0,10,10]}]`,
		`{"items":null}`,
		`{"items":[{"box_2d":[1,2,3],"title":"BadBox"}]}`,
		`{"items":[{"box_2d":[10,10,200,100],"title":"BadConf","confidence_score":1.5}]}`,
		`{"items":[{"box_2d":[10,10,200,100],"title":"NegConf","confidence_score":-0.5}]}`,
		"\x00\xff```json\n{\"items\":",
	}
	for _, s := range seeds {
		f.Add(s, 0.70)
	}

	f.Fuzz(func(t *testing.T, raw string, conf float64) {
		_ = cleanJSONFence(raw)

		clamped, ok := ClampConfidence(conf)
		if math.IsNaN(clamped) || math.IsInf(clamped, 0) || clamped < 0 || clamped > 1 {
			t.Fatalf("ClampConfidence(%v) out of range: %v", conf, clamped)
		}
		status := RouteByConfidence(conf)
		if (!ok || clamped < ConfidenceAcceptThreshold) && status != ReviewStatusNeedsReview {
			t.Fatalf("RouteByConfidence(%v) = %q, want %q", conf, status, ReviewStatusNeedsReview)
		}
		if ok && clamped >= ConfidenceAcceptThreshold && status != ReviewStatusAccepted {
			t.Fatalf("RouteByConfidence(%v) = %q, want %q", conf, status, ReviewStatusAccepted)
		}

		res, err := ParseVisionResponseStrict(raw)
		if err != nil {
			return
		}
		for i, rd := range res.Items {
			b := rd.Book
			for j, c := range b.Box2D {
				if c < 0 || c > 1000 {
					t.Fatalf("item[%d].Box2D[%d]=%d out of [0,1000]", i, j, c)
				}
			}
			if b.Box2D[2] <= b.Box2D[0] || b.Box2D[3] <= b.Box2D[1] {
				t.Fatalf("item[%d] degenerate box %v", i, b.Box2D)
			}
			if b.ISBN != "" {
				if len(b.ISBN) == 13 && !IsValidISBN13(b.ISBN) {
					t.Fatalf("item[%d] invalid ISBN-13 %q", i, b.ISBN)
				} else if len(b.ISBN) == 10 && !IsValidISBN10(b.ISBN) {
					t.Fatalf("item[%d] invalid ISBN-10 %q", i, b.ISBN)
				} else if len(b.ISBN) != 10 && len(b.ISBN) != 13 {
					t.Fatalf("item[%d] unexpected ISBN length %q", i, b.ISBN)
				}
			}
			if math.IsNaN(rd.ConfidenceScore) || math.IsInf(rd.ConfidenceScore, 0) || rd.ConfidenceScore < 0 || rd.ConfidenceScore > 1 {
				t.Fatalf("item[%d] invalid confidence score %v", i, rd.ConfidenceScore)
			}
			if rd.ReviewStatus != ReviewStatusAccepted && rd.ReviewStatus != ReviewStatusNeedsReview {
				t.Fatalf("item[%d] invalid review status %q", i, rd.ReviewStatus)
			}
			if rd.ConfidenceScore < ConfidenceAcceptThreshold && rd.ReviewStatus != ReviewStatusNeedsReview {
				t.Fatalf("item[%d] low confidence %.4f auto-accepted", i, rd.ConfidenceScore)
			}
		}
	})
}

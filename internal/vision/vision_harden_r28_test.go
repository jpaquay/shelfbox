package vision

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math"
	"sync"
	"testing"
)

func buildMinimalJPEGWithAPP1(payload []byte) []byte {
	var buf bytes.Buffer
	buf.Write([]byte{0xFF, 0xD8}) // SOI
	buf.Write([]byte{0xFF, 0xFF}) // fill byte
	buf.Write([]byte{0xFF, 0x01}) // standalone TEM marker
	buf.Write([]byte{0xFF, 0xE1}) // APP1
	segLen := uint16(len(payload) + 2)
	var lenBuf [2]byte
	binary.BigEndian.PutUint16(lenBuf[:], segLen)
	buf.Write(lenBuf[:])
	buf.Write(payload)
	buf.Write([]byte{0xFF, 0xD9}) // EOI
	return buf.Bytes()
}

func buildTIFFOrientation(bo binary.ByteOrder, orient uint16) []byte {
	var buf [26]byte
	if bo == binary.LittleEndian {
		buf[0], buf[1] = 'I', 'I'
	} else {
		buf[0], buf[1] = 'M', 'M'
	}
	bo.PutUint16(buf[2:4], 42)
	bo.PutUint32(buf[4:8], 8)
	bo.PutUint16(buf[8:10], 1)
	bo.PutUint16(buf[10:12], 0x0112)
	bo.PutUint16(buf[12:14], 3)
	bo.PutUint32(buf[14:18], 1)
	bo.PutUint16(buf[18:20], orient)
	return buf[:]
}

func injectAPP1BeforeSOS(jpegBytes []byte, app1Payload []byte) []byte {
	if len(jpegBytes) < 2 || jpegBytes[0] != 0xFF || jpegBytes[1] != 0xD8 {
		return jpegBytes
	}
	var out bytes.Buffer
	out.Write(jpegBytes[:2])
	out.Write([]byte{0xFF, 0xE1})
	var lenBuf [2]byte
	binary.BigEndian.PutUint16(lenBuf[:], uint16(len(app1Payload)+2))
	out.Write(lenBuf[:])
	out.Write(app1Payload)
	out.Write(jpegBytes[2:])
	return out.Bytes()
}

func TestVisionHardenR28_EXIFAndTIFFOrientationEdges(t *testing.T) {
	// Malformed JPEG headers return 1 safely.
	cases := [][]byte{
		nil,
		{0xFF, 0xD8},
		{0x00, 0x00, 0x00, 0x00},
		{0xFF, 0xD8, 0x01, 0x02, 0x03, 0x04},
		{0xFF, 0xD8, 0xFF, 0xFF, 0xFF},
		{0xFF, 0xD8, 0xFF, 0xE1},
		{0xFF, 0xD8, 0xFF, 0xE1, 0x00, 0x01},
		{0xFF, 0xD8, 0xFF, 0xE1, 0xFF, 0xFF},
		{0xFF, 0xD8, 0xFF, 0xDA, 0x00, 0x02},
		buildMinimalJPEGWithAPP1([]byte("NotExif\x00\x00\x00\x00\x00\x00\x00")),
	}
	for i, c := range cases {
		if got := readJPEGEXIFOrientation(c); got != 1 {
			t.Errorf("case %d: expected orientation 1, got %d", i, got)
		}
	}

	// parseTIFFOrientation error branches.
	if got := parseTIFFOrientation([]byte("short")); got != 1 {
		t.Fatalf("short tiff: got %d", got)
	}
	if got := parseTIFFOrientation([]byte("XX\x00\x2a\x00\x00\x00\x08")); got != 1 {
		t.Fatalf("bad byte order: got %d", got)
	}
	if got := parseTIFFOrientation([]byte("MM\x00\x2b\x00\x00\x00\x08")); got != 1 {
		t.Fatalf("bad magic: got %d", got)
	}
	if got := parseTIFFOrientation([]byte("MM\x00\x2a\x00\x00\x00\x04")); got != 1 {
		t.Fatalf("ifd offset < 8: got %d", got)
	}
	if got := parseTIFFOrientation([]byte("MM\x00\x2a\x00\x00\x00\x99")); got != 1 {
		t.Fatalf("ifd offset out of bounds: got %d", got)
	}
	truncatedEntry := make([]byte, 14)
	copy(truncatedEntry[:8], []byte("MM\x00\x2a\x00\x00\x00\x08"))
	binary.BigEndian.PutUint16(truncatedEntry[8:10], 1)
	if got := parseTIFFOrientation(truncatedEntry); got != 1 {
		t.Fatalf("truncated IFD entry: got %d", got)
	}
	if got := parseTIFFOrientation(buildTIFFOrientation(binary.LittleEndian, 9)); got != 1 {
		t.Fatalf("out-of-range orientation 9: got %d", got)
	}
	if got := parseTIFFOrientation(buildTIFFOrientation(binary.BigEndian, 6)); got != 6 {
		t.Fatalf("valid BE orientation 6: got %d", got)
	}
	if got := parseTIFFOrientation(buildTIFFOrientation(binary.LittleEndian, 8)); got != 8 {
		t.Fatalf("valid LE orientation 8: got %d", got)
	}

	// decodeAndOrientImage with invalid bytes, PNG, and oriented JPEGs.
	if _, _, _, err := decodeAndOrientImage([]byte("not an image")); err == nil {
		t.Fatal("expected error decoding invalid bytes")
	}

	src := image.NewRGBA(image.Rect(0, 0, 12, 8))
	src.Set(0, 0, color.RGBA{R: 255, A: 255})
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, src); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	if img, format, oriented, err := decodeAndOrientImage(pngBuf.Bytes()); err != nil || format != "png" || oriented || img.Bounds().Dx() != 12 {
		t.Fatalf("unexpected PNG decode: format=%q oriented=%v bounds=%v err=%v", format, oriented, img.Bounds(), err)
	}

	var jpgBuf bytes.Buffer
	if err := jpeg.Encode(&jpgBuf, src, &jpeg.Options{Quality: 80}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	exif6 := append([]byte("Exif\x00\x00"), buildTIFFOrientation(binary.BigEndian, 6)...)
	rotJPEG := injectAPP1BeforeSOS(jpgBuf.Bytes(), exif6)
	rotImg, format, oriented, err := decodeAndOrientImage(rotJPEG)
	if err != nil || format != "jpeg" || !oriented {
		t.Fatalf("unexpected oriented JPEG decode: format=%q oriented=%v err=%v", format, oriented, err)
	}
	if rotImg.Bounds().Dx() != 8 || rotImg.Bounds().Dy() != 12 {
		t.Fatalf("expected orientation 6 to swap dims to 8x12, got %dx%d", rotImg.Bounds().Dx(), rotImg.Bounds().Dy())
	}
}

func TestVisionHardenR28_EncodeCropOverflowAndBounds(t *testing.T) {
	empty := image.NewRGBA(image.Rect(0, 0, 0, 0))
	if _, err := encodeJPEGNormalizedCrop(empty, [4]int{0, 0, 1000, 1000}, 100); err == nil {
		t.Fatal("expected error for empty source image")
	}

	src := image.NewRGBA(image.Rect(0, 0, 40, 30))
	if _, err := encodeJPEGNormalizedCrop(src, [4]int{100, 100, 101, 101}, 0); err == nil {
		t.Fatal("expected error for degenerate crop")
	}

	// Extreme out-of-range coordinates must clamp cleanly without integer overflow.
	if raw, err := encodeJPEGNormalizedCrop(src, [4]int{math.MinInt, math.MinInt, math.MaxInt, math.MaxInt}, 80); err != nil || len(raw) == 0 {
		t.Fatalf("expected clamped overflow-safe crop, got len=%d err=%v", len(raw), err)
	}
}

func TestVisionHardenR28_DedupStrictParseAndBatchOptionsRace(t *testing.T) {
	volCases := map[string]string{
		"":                "",
		"Intégrale":       "integrale",
		"Intégrale 01-03": "integrale-1-3",
		"HS":              "hs",
		"Hors Série 02":   "hs-2",
		"Tome IV":         "4",
		"01 bis":          "1-bis",
		"00":              "0",
		"special":         "special",
	}
	for in, want := range volCases {
		if got := NormalizeVolume(in); got != want {
			t.Errorf("NormalizeVolume(%q) = %q, want %q", in, got, want)
		}
	}

	// SameBookMetadata edge cases.
	if !SameBookMetadata(DetectedBook{ISBN: "978-0-13-235088-4"}, DetectedBook{ISBN: "9780132350884"}) {
		t.Fatal("expected ISBN match")
	}
	if SameBookMetadata(
		DetectedBook{SeriesName: "Tintin", VolumeNumber: "1", Title: "A"},
		DetectedBook{SeriesName: "Tintin", VolumeNumber: "2", Title: "A"},
	) {
		t.Fatal("expected conflicting volumes not to match")
	}
	if SameBookMetadata(
		DetectedBook{SeriesName: "Tintin", Title: "A"},
		DetectedBook{SeriesName: "Asterix", Title: "A"},
	) {
		t.Fatal("expected different series not to match")
	}
	if !SameBookMetadata(
		DetectedBook{SeriesName: "Asterix", VolumeNumber: "1", Title: "Asterix le Gaulois"},
		DetectedBook{SeriesName: "Asterix", Title: "le Gaulois"},
	) {
		t.Fatal("expected missing-volume series match when distinctive title matches")
	}
	if got := tokenOverlapRatio("!!!", "???"); got != 0 {
		t.Fatalf("expected 0 overlap for punctuation-only strings, got %f", got)
	}

	// parseVisionResponseStrict edge cases: blank fallback, placeholder recovery/filter, invalid ISBN/confidence.
	raw := `{
		"items": [
			{"box_2d": [10, 10, 100, 50], "title": "", "series_name": "Saga", "volume_number": "3", "confidence_score": 0.9},
			{"box_2d": [10, 60, 100, 100], "title": "", "raw_spine_text": "Mystery Spine", "confidence_score": 0.8},
			{"box_2d": [10, 110, 100, 150], "title": "", "series_name": "", "raw_spine_text": ""},
			{"box_2d": [10, 160, 100, 200], "title": "unknown", "series_name": "Dune", "volume_number": "1", "confidence_score": 0.85},
			{"box_2d": [10, 210, 100, 250], "title": "unknown", "isbn": "12345", "confidence_score": 1.5}
		]
	}`
	res, err := parseVisionResponseStrict(raw, false)
	if err != nil {
		t.Fatalf("parseVisionResponseStrict: %v", err)
	}
	if len(res.Items) != 3 {
		t.Fatalf("expected 3 kept items, got %d (%+v)", len(res.Items), res.Items)
	}
	if res.Items[0].Book.Title != "Saga #3" {
		t.Fatalf("expected series fallback title, got %q", res.Items[0].Book.Title)
	}
	if res.Items[1].Book.Title != "Mystery Spine" {
		t.Fatalf("expected raw_spine_text fallback title, got %q", res.Items[1].Book.Title)
	}
	if res.Items[2].Book.Title != "Dune #1" {
		t.Fatalf("expected placeholder recovery title, got %q", res.Items[2].Book.Title)
	}
	if len(res.Warnings) == 0 {
		t.Fatal("expected placeholder_filtered warning")
	}

	// Invalid ISBN and out-of-range numeric confidence warnings on a kept book.
	rawWarn := `{"items": [{"box_2d": [10, 10, 100, 50], "title": "Clean Book", "isbn": "9780000000000", "confidence_score": 1.8}]}`
	resWarn, err := parseVisionResponseStrict(rawWarn, true)
	if err != nil {
		t.Fatalf("parseVisionResponseStrict warn: %v", err)
	}
	if len(resWarn.Warnings) < 2 {
		t.Fatalf("expected invalid_isbn and invalid_confidence warnings, got %+v", resWarn.Warnings)
	}

	// BatchOptions.normalized edge bounds.
	norm := (BatchOptions{
		MaxAttempts: 999,
		BaseDelay:   10,
		MaxDelay:    2,
		MaxWorkers:  999,
	}).normalized()
	if norm.MaxAttempts != maxBatchMaxAttempts || norm.MaxDelay != norm.BaseDelay || norm.MaxWorkers != maxBatchVisionWorkers {
		t.Fatalf("unexpected normalized BatchOptions: %+v", norm)
	}

	// Concurrent execution under -race.
	tiffBE := buildTIFFOrientation(binary.BigEndian, 6)
	exifJPEG := buildMinimalJPEGWithAPP1(append([]byte("Exif\x00\x00"), tiffBE...))
	var wg sync.WaitGroup
	for w := 0; w < 6; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				if o := readJPEGEXIFOrientation(exifJPEG); o != 6 {
					t.Errorf("expected EXIF 6, got %d", o)
				}
				if o := parseTIFFOrientation(tiffBE); o != 6 {
					t.Errorf("expected TIFF 6, got %d", o)
				}
				_ = NormalizeVolume("Intégrale 01-02")
				_ = SameBookMetadata(
					DetectedBook{SeriesName: "Tintin", VolumeNumber: "1", Title: "Lotus"},
					DetectedBook{SeriesName: "Tintin", VolumeNumber: "1", Title: "Lotus"},
				)
				_, _ = parseVisionResponseStrict(rawWarn, true)
			}
		}()
	}
	wg.Wait()
}

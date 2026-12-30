package enrich

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDownloadAndCacheCoverLocalFallbackPathHardening(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 80, 120))
	for y := 0; y < 120; y++ {
		for x := 0; x < 80; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x * 2), G: uint8(y), B: 180, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	pngBytes := buf.Bytes()

	coversDir := filepath.Join(t.TempDir(), "covers")
	svc := &Service{
		CoversDir: coversDir,
		CoverClient: &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"image/png"}},
					Body:       io.NopCloser(bytes.NewReader(pngBytes)),
				}, nil
			}),
		},
	}

	ctx := context.Background()
	for _, badID := range []string{
		"",
		"   ",
		".",
		"..",
		"id/",
		`id\`,
		`bad\id`,
		"id\n",
		"id\x00x",
		"bad\xffid",
		strings.Repeat("a", 201),
	} {
		if _, err := svc.DownloadAndCacheCover(ctx, badID, "https://example.com/cover.png"); err == nil {
			t.Errorf("DownloadAndCacheCover(%q) expected error", badID)
		}
	}

	// Symlink destination inside CoversDir is rejected without modifying outside target.
	outsideTarget := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outsideTarget, []byte("keep"), 0o600); err != nil {
		t.Fatalf("WriteFile outsideTarget: %v", err)
	}
	if err := os.MkdirAll(coversDir, 0o755); err != nil {
		t.Fatalf("MkdirAll coversDir: %v", err)
	}
	if err := os.Symlink(outsideTarget, filepath.Join(coversDir, "symitem.jpg")); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	_ = os.Symlink(outsideTarget, filepath.Join(coversDir, "symitem.png"))
	if _, err := svc.DownloadAndCacheCover(ctx, "symitem", "https://example.com/cover.png"); err == nil {
		t.Fatal("expected symlink cover destination to be rejected")
	}
	got, err := os.ReadFile(outsideTarget)
	if err != nil || string(got) != "keep" {
		t.Fatalf("outside target modified: %q err=%v", string(got), err)
	}
}

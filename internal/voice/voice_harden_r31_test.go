package voice

import (
	"testing"
)

func TestVoiceHardenR31_NormalizeAndSanitize(t *testing.T) {
	norm := NormalizeVoice("  fenrir  ")
	if norm == "" {
		t.Fatalf("unexpected empty normalized voice")
	}

	sanitized := sanitizeToolText("hello\x00world\n\t with   spaces \x7f", 10)
	if sanitized == "" {
		t.Fatal("expected non-empty sanitized string")
	}
}

package config

import "testing"

func TestConfigEffectiveFallbacksAndHelpers(t *testing.T) {
	// IsValidScanMode
	if !IsValidScanMode("single_shelf") || !IsValidScanMode(" FULL_SHELF ") {
		t.Fatal("expected valid scan modes to return true")
	}
	if IsValidScanMode("") || IsValidScanMode("panorama") {
		t.Fatal("expected invalid scan modes to return false")
	}

	// NormalizeMediaResolution fallback branches
	if got := NormalizeMediaResolution("bogus", "LOW"); got != MediaResolutionLow {
		t.Fatalf("expected fallback low, got %q", got)
	}
	if got := NormalizeMediaResolution("bogus", "still-bogus"); got != MediaResolutionHigh {
		t.Fatalf("expected final fallback high, got %q", got)
	}

	// Zero-value Config exercises all default branches of Effective* helpers and MaxUploadBytes.
	var zero Config
	if zero.MaxUploadBytes() != int64(DefaultMaxUploadMB)*1024*1024 {
		t.Fatalf("unexpected zero MaxUploadBytes: %d", zero.MaxUploadBytes())
	}
	if zero.EffectiveScanMaxDim(ScanModeSingleShelf) != DefaultScanMaxDimSingleShelf {
		t.Fatalf("unexpected single shelf max dim: %d", zero.EffectiveScanMaxDim(ScanModeSingleShelf))
	}
	if zero.EffectiveScanMaxDim(ScanModeFullShelf) != DefaultScanMaxDimFullShelf {
		t.Fatalf("unexpected full shelf max dim: %d", zero.EffectiveScanMaxDim(ScanModeFullShelf))
	}
	if zero.EffectiveScanMaxDimQuickIdentify() != DefaultScanMaxDimQuickIdentify {
		t.Fatalf("unexpected quick identify max dim")
	}
	if zero.EffectiveScanMaxDimCover() != DefaultScanMaxDimCover {
		t.Fatalf("unexpected cover max dim")
	}
	if zero.EffectiveScanPollIntervalMs() != DefaultScanPollIntervalMs {
		t.Fatalf("unexpected poll interval")
	}
	if zero.EffectiveScanStreamKeepaliveSec() != DefaultScanStreamKeepaliveSec {
		t.Fatalf("unexpected stream keepalive")
	}
	if zero.EffectiveVisionTileTimeoutSec() != DefaultVisionTileTimeoutSec {
		t.Fatalf("unexpected tile timeout")
	}
	if zero.EffectiveVisionTileRetryBaseMs() != DefaultVisionTileRetryBaseMs {
		t.Fatalf("unexpected tile retry base")
	}
	if zero.EffectiveVisionTileWorkers() != DefaultVisionTileWorkers {
		t.Fatalf("unexpected tile workers")
	}
	if zero.EffectiveVisionBooksPerTile() != DefaultVisionBooksPerTile {
		t.Fatalf("unexpected books per tile")
	}
	if zero.EffectiveVisionMaxTiles() != DefaultVisionMaxTiles {
		t.Fatalf("unexpected max tiles")
	}
	if zero.EffectiveVisionTriageTimeoutSec() != DefaultVisionTriageTimeoutSec {
		t.Fatalf("unexpected triage timeout")
	}
	if zero.EffectiveVisionSingleTriageTimeoutSec() != DefaultVisionSingleTriageTimeoutSec {
		t.Fatalf("unexpected single triage timeout")
	}
	if zero.EffectiveHTTPWriteTimeoutSec() != DefaultHTTPWriteTimeoutSec {
		t.Fatalf("unexpected http write timeout")
	}

	// parseUserQuotaOverrides clamping & invalid-only branches
	if got := parseUserQuotaOverrides("", 25); got != nil {
		t.Fatalf("expected nil for empty input, got %#v", got)
	}
	if got := parseUserQuotaOverrides("only:two, a:1:2:3:4, bad@example.com:1:2:-5", 25); got != nil {
		t.Fatalf("expected nil for invalid-only input, got %#v", got)
	}
	clamped := parseUserQuotaOverrides("cap@example.com:9999:8888:7777", 25)
	ov := clamped["cap@example.com"]
	if ov.Scans != 5000 || ov.Voice != 5000 || ov.QuickScans != 5000 {
		t.Fatalf("expected values clamped to 5000, got %+v", ov)
	}
}

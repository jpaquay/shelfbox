package config

import (
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestConfigR148_SecretAndEnvControlBoundaryEdges(t *testing.T) {
	// getEnvSecretNoControl trims outer SP/TAB/CR/LF while rejecting internal controls,
	// outer non-ASCII whitespace, and invalid UTF-8 bytes.
	for _, tc := range []struct {
		name string
		raw  string
		want string
	}{
		{"trimmed_crlf_tab", " \t\r\n dummy-token-r148 \r\n\t ", "dummy-token-r148"},
		{"internal_tab", "dummy\ttoken", ""},
		{"internal_cr", "dummy\rtoken", ""},
		{"internal_bel", "dummy\x07token", ""},
		{"outer_nbsp", "\r\n\u00a0dummy-token-r148\r\n", ""},
		{"outer_ideographic_space", "\u3000dummy-token-r148", ""},
		{"invalid_utf8", "dummy-\xfftoken", ""},
		{"whitespace_only", " \t\r\n ", ""},
	} {
		t.Setenv("TEST_SECRET_R148", tc.raw)
		if got := getEnvSecretNoControl("TEST_SECRET_R148"); got != tc.want {
			t.Errorf("%s: getEnvSecretNoControl(%q) = %q, want %q", tc.name, tc.raw, got, tc.want)
		}
	}

	// getEnvNoControl preserves interior ASCII spaces while rejecting tabs, edge Unicode spaces, and invalid UTF-8.
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{"  hello world  ", "hello world"},
		{"hello\tworld", "fb-r148"},
		{"\u2003hello", "fb-r148"},
		{"hello\u3000", "fb-r148"},
		{"hello\xff", "fb-r148"},
		{"   ", "fb-r148"},
	} {
		t.Setenv("TEST_ENV_R148", tc.raw)
		if got := getEnvNoControl("TEST_ENV_R148", "fb-r148"); got != tc.want {
			t.Errorf("getEnvNoControl(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	// Storage backend, auth mode, project fallback chain, and secret env wiring via Load().
	t.Setenv("STORAGE_BACKEND", "FIRESTORE")
	t.Setenv("AUTH_MODE", "FIREBASE")
	t.Setenv("FIRESTORE_PROJECT_ID", "bad\x07proj")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "gcp-proj-r148")
	t.Setenv("FIREBASE_PROJECT_ID", "\u00a0poison")
	t.Setenv("FIRESTORE_DATABASE_ID", "   ")
	t.Setenv("SESSION_SECRET", "\r\ndummy-session-r148\r\n")
	t.Setenv("KEY_ENCRYPTION_SECRET", "dummy\x07enc")
	t.Setenv("GEMINI_API_KEY", "\t dummy-api-r148 \n")
	cfg := Load()
	if cfg.StorageBackend != "firestore" || cfg.AuthMode != "firebase" {
		t.Fatalf("backend/auth = (%q, %q), want (firestore, firebase)", cfg.StorageBackend, cfg.AuthMode)
	}
	if cfg.FirestoreProjectID != "gcp-proj-r148" || cfg.FirebaseProjectID != "gcp-proj-r148" {
		t.Fatalf("project fallback = (fs=%q fb=%q), want gcp-proj-r148", cfg.FirestoreProjectID, cfg.FirebaseProjectID)
	}
	if cfg.FirestoreDatabaseID != "(default)" {
		t.Fatalf("FirestoreDatabaseID = %q, want (default)", cfg.FirestoreDatabaseID)
	}
	if cfg.SessionSecret != "dummy-session-r148" || cfg.KeyEncryptionSecret != "" || cfg.GeminiAPIKey != "dummy-api-r148" {
		t.Fatalf("secret loading mismatch: session=%q enc=%q api=%q", cfg.SessionSecret, cfg.KeyEncryptionSecret, cfg.GeminiAPIKey)
	}

	// Invalid backend and auth mode coerce safely to sqlite and none.
	t.Setenv("STORAGE_BACKEND", "postgres")
	t.Setenv("AUTH_MODE", "oauth")
	cfg2 := Load()
	if cfg2.StorageBackend != "sqlite" || cfg2.AuthMode != "none" {
		t.Fatalf("invalid backend/auth = (%q, %q), want (sqlite, none)", cfg2.StorageBackend, cfg2.AuthMode)
	}
}

func TestConfigR148_PublicBaseURLPortAndListPoisonEdges(t *testing.T) {
	// RFC 3849 documentation IPv6 and port canonicalization / rejection boundaries.
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{"http://[2001:db8::1]:00080/shelf///", "http://[2001:db8::1]:80/shelf"},
		{"https://[2001:db8::1]:00001/", "https://[2001:db8::1]:1"},
		{"https://example.test:65535/base/", "https://example.test:65535/base"},
		{"https://example.test:65536/base", ""},
		{"https://example.test:0/base", ""},
		{"https://example.test:00000/base", ""},
		{"https://example.test/bad%zz", ""},
		{"https:", ""},
		{"http://", ""},
		{"ftp://example.test", ""},
		{"javascript:alert(1)", ""},
		{"https://example.test/path?q=1", ""},
		{"https://example.test/path#frag", ""},
		{"https://example.test\\path", ""},
		{"https://user@example.test", ""},
		{"https://:8080/path", ""},
	} {
		if got := normalizePublicBaseURL(tc.raw); got != tc.want {
			t.Errorf("normalizePublicBaseURL(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	// normalizePort exact boundary matrix.
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{"0", DefaultPort},
		{"00000", DefaultPort},
		{"1", "1"},
		{"00001", "1"},
		{"65535", "65535"},
		{"65536", DefaultPort},
		{"-1", DefaultPort},
		{"+8080", DefaultPort},
		{"8080a", DefaultPort},
		{"\u00a08080", DefaultPort},
		{"80\x0080", DefaultPort},
		{" 9090 ", "9090"},
	} {
		if got := normalizePort(tc.raw); got != tc.want {
			t.Errorf("normalizePort(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	// USER_QUOTA_OVERRIDES strict edge cases.
	got := parseUserQuotaOverrides(
		"zero@example.test:5:6:0, plus@example.test:1:2:+3, neg@example.test:1:2:-1, two@example.test:1, five@example.test:1:2:3:4, badutf@example.test:\xff:2, ctl@example.test:1:2\x07, keep@example.test:3:4",
		20,
	)
	if len(got) != 2 {
		t.Fatalf("parseUserQuotaOverrides len = %d, want 2: %+v", len(got), got)
	}
	if z := got["zero@example.test"]; z.Scans != 5 || z.Voice != 6 || z.QuickScans != 0 {
		t.Fatalf("explicit zero quick override mismatch: %+v", z)
	}
	if k := got["keep@example.test"]; k.Scans != 3 || k.Voice != 4 || k.QuickScans != 20 {
		t.Fatalf("default quick override mismatch: %+v", k)
	}
	if parseUserQuotaOverrides("bad,a@b:1,a@b:1:2:3:4,a@b@c:1:2", 25) != nil {
		t.Fatal("malformed-only overrides should return nil")
	}

	// ALLOWED_ORIGINS and UNLIMITED_EMAILS reject poisoned entries without dropping valid siblings.
	t.Setenv("ALLOWED_ORIGINS", "https://ok1.example.test,https://bad\xff.example.test,https://bad\x07.example.test,https://has space.example.test,\u00a0https://nbsp.example.test,https://ok2.example.test")
	t.Setenv("UNLIMITED_EMAILS", "a@b@c.test,@example.test,user@,bad\xff@example.test,bad\n@example.test,First@Example.test;second@example.test")
	cfg := Load()
	if !slices.Equal(cfg.AllowedOrigins, []string{"https://ok1.example.test", "https://ok2.example.test"}) {
		t.Fatalf("AllowedOrigins = %v", cfg.AllowedOrigins)
	}
	if !slices.Equal(cfg.UnlimitedEmails, []string{"first@example.test", "second@example.test"}) {
		t.Fatalf("UnlimitedEmails = %v", cfg.UnlimitedEmails)
	}
}

func TestConfigR148_EnvDefaultsAndConcurrentRace(t *testing.T) {
	// Verify Load() defaults match exported Default* constants when env vars are cleared.
	for _, k := range []string{
		"PORT", "HOST", "DATA_DIR", "MAX_UPLOAD_MB", "STORAGE_BACKEND", "AUTH_MODE",
		"GEMINI_VISION_MODEL", "GEMINI_SUMMARY_MODEL", "GEMINI_LIVE_MODEL", "GEMINI_LIVE_VOICE",
		"GEMINI_SUMMARY_THINKING_LEVEL", "GEMINI_SUMMARY_MAX_OUTPUT_TOKENS",
		"SCAN_DEFAULT_MODE", "VISION_SINGLE_SHELF_RESOLUTION", "VISION_FULL_SHELF_RESOLUTION",
		"STARTER_QUICK_SCAN_LIMIT", "SERVER_DAILY_QUICK_SCAN_CAP", "SERVER_DAILY_ENRICH_CAP",
		"SERVER_DAILY_GROUNDING_CAP", "ENRICH_MISSING_BATCH_LIMIT", "ENABLE_GEMINI_SEARCH_GROUNDING",
		"HTTP_WRITE_TIMEOUT_SEC", "ALLOW_SERVER_GEMINI_KEY",
	} {
		t.Setenv(k, "")
	}
	cfg := Load()
	if cfg.Port != DefaultPort || cfg.Host != DefaultHost || cfg.DataDir != DefaultDataDir ||
		cfg.MaxUploadMB != DefaultMaxUploadMB || cfg.VisionModel != DefaultVisionModel ||
		cfg.SummaryModel != DefaultSummaryModel || cfg.LiveModel != DefaultLiveModel ||
		cfg.LiveVoice != DefaultLiveVoice || cfg.GeminiSummaryThinkingLevel != DefaultGeminiSummaryThinkingLevel ||
		cfg.GeminiSummaryMaxOutputTokens != DefaultGeminiSummaryMaxOutputTokens ||
		cfg.DefaultScanMode != DefaultScanMode || cfg.StarterQuickScanLimit != DefaultStarterQuickScanLimit ||
		cfg.ServerDailyQuickScanCap != DefaultServerDailyQuickScanCap || cfg.ServerDailyEnrichCap != DefaultServerDailyEnrichCap ||
		cfg.ServerDailyGroundingCap != DefaultServerDailyGroundingCap || cfg.EnrichMissingBatchLimit != DefaultEnrichMissingBatchLimit ||
		cfg.EnableGeminiSearchGrounding != DefaultEnableGeminiSearchGrounding ||
		cfg.HTTPWriteTimeoutSec != DefaultHTTPWriteTimeoutSec || !cfg.AllowServerGeminiKey {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}

	// Concurrent race check over pure validators and Config effective helpers.
	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 80 {
				if normalizePublicBaseURL("http://[2001:db8::1]:00080/x/") != "http://[2001:db8::1]:80/x" {
					t.Error("normalizePublicBaseURL mismatch")
					return
				}
				if normalizePort("00001") != "1" {
					t.Error("normalizePort mismatch")
					return
				}
				if !isValidEmailAddr("reader@example.test") || isValidEmailAddr("a@b@c.test") {
					t.Error("isValidEmailAddr mismatch")
					return
				}
				if !hasEdgeUnicodeSpace("\u3000a") || hasEdgeUnicodeSpace("") {
					t.Error("hasEdgeUnicodeSpace mismatch")
					return
				}
				ov := parseUserQuotaOverrides("r@example.test:2:3:0", 15)
				if ov["r@example.test"].QuickScans != 0 {
					t.Error("parseUserQuotaOverrides mismatch")
					return
				}
				if cfg.MaxUploadBytes() != int64(DefaultMaxUploadMB)*1024*1024 {
					t.Error("MaxUploadBytes mismatch")
					return
				}
				if strings.TrimSpace(cfg.EffectiveDefaultScanMode()) != DefaultScanMode {
					t.Error("EffectiveDefaultScanMode mismatch")
					return
				}
			}
		}()
	}
	wg.Wait()
}

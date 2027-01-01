package config

import (
	"slices"
	"sync"
	"testing"
)

func TestConfigR103RejectsInvalidUTF8InEnvAndLists(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("HOST", "127.0.0.1\xff")
	t.Setenv("DATA_DIR", "/tmp/data-r103\xfe")
	t.Setenv("FIREBASE_PROJECT_ID", "dummy-proj\xff")
	t.Setenv("VERTEX_LOCATION", "us-central1\xfe")
	t.Setenv("SESSION_SECRET", "dummy-session-secret-r103-0123456789\xff")
	t.Setenv("KEY_ENCRYPTION_SECRET", "dummy-vault-secret-r103-0123456789\xfe")
	t.Setenv("GEMINI_API_KEY", "dummy-api-key-r103\xff")
	t.Setenv("PUBLIC_BASE_URL", "https://app.example.com/\xff")
	t.Setenv("ALLOWED_ORIGINS", "https://ok1.example.com, https://bad.example.com/\xff, https://ok2.example.com")
	t.Setenv("UNLIMITED_EMAILS", "ok1@example.com, bad\xff@example.com, ok2@example.com")
	t.Setenv("USER_QUOTA_OVERRIDES", "ok@example.com:4:2:10, bad\xff@example.com:9:9:99")

	cfg := Load()
	if cfg.Host != DefaultHost {
		t.Fatalf("Host = %q, want %q", cfg.Host, DefaultHost)
	}
	if cfg.DataDir != DefaultDataDir {
		t.Fatalf("DataDir = %q, want %q", cfg.DataDir, DefaultDataDir)
	}
	if cfg.FirebaseProjectID != "" {
		t.Fatalf("FirebaseProjectID = %q, want empty", cfg.FirebaseProjectID)
	}
	if cfg.VertexLocation != DefaultVertexLocation {
		t.Fatalf("VertexLocation = %q, want %q", cfg.VertexLocation, DefaultVertexLocation)
	}
	if cfg.SessionSecret != "" || cfg.KeyEncryptionSecret != "" || cfg.GeminiAPIKey != "" {
		t.Fatalf("expected invalid UTF-8 secrets cleared: session=%q vault=%q gemini=%q", cfg.SessionSecret, cfg.KeyEncryptionSecret, cfg.GeminiAPIKey)
	}
	if cfg.PublicBaseURL != "" {
		t.Fatalf("PublicBaseURL = %q, want empty", cfg.PublicBaseURL)
	}
	wantOrigins := []string{"https://ok1.example.com", "https://ok2.example.com"}
	if !slices.Equal(cfg.AllowedOrigins, wantOrigins) {
		t.Fatalf("AllowedOrigins = %#v, want %#v", cfg.AllowedOrigins, wantOrigins)
	}
	wantEmails := []string{"ok1@example.com", "ok2@example.com"}
	if !slices.Equal(cfg.UnlimitedEmails, wantEmails) {
		t.Fatalf("UnlimitedEmails = %#v, want %#v", cfg.UnlimitedEmails, wantEmails)
	}
	if len(cfg.UserQuotaOverrides) != 1 {
		t.Fatalf("UserQuotaOverrides = %#v, want only ok@example.com", cfg.UserQuotaOverrides)
	}
	if _, ok := cfg.UserQuotaOverrides["ok@example.com"]; !ok {
		t.Fatalf("missing valid override ok@example.com in %#v", cfg.UserQuotaOverrides)
	}
}

func TestConfigR103ConcurrentRace(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("HOST", "127.0.0.1\xff")
	t.Setenv("PUBLIC_BASE_URL", "https://app.example.com/\xfe")
	t.Setenv("SESSION_SECRET", "dummy-session-secret-r103-0123456789\xff")
	t.Setenv("ALLOWED_ORIGINS", "https://good.example.com, https://bad\xff.example.com")
	t.Setenv("UNLIMITED_EMAILS", "acct@example.com, bad\xfe@example.com")

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				cfg := Load()
				if cfg.Host != DefaultHost {
					t.Errorf("Host = %q, want %q", cfg.Host, DefaultHost)
				}
				if cfg.PublicBaseURL != "" {
					t.Errorf("PublicBaseURL = %q, want empty", cfg.PublicBaseURL)
				}
				if cfg.SessionSecret != "" {
					t.Errorf("SessionSecret = %q, want empty", cfg.SessionSecret)
				}
				if len(cfg.AllowedOrigins) != 1 || cfg.AllowedOrigins[0] != "https://good.example.com" {
					t.Errorf("unexpected AllowedOrigins: %#v", cfg.AllowedOrigins)
				}
				if len(cfg.UnlimitedEmails) != 1 || cfg.UnlimitedEmails[0] != "acct@example.com" {
					t.Errorf("unexpected UnlimitedEmails: %#v", cfg.UnlimitedEmails)
				}
			}
		}()
	}
	wg.Wait()
}

package config

import (
	"sync"
	"testing"
)

func TestConfigRejectsUnicodeSpacePaddedEnvAndSecretsR98(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("HOST", "\u00a0127.0.0.1")
	t.Setenv("DATA_DIR", "/tmp/data-r98\u2003")
	t.Setenv("FIREBASE_PROJECT_ID", "\u00a0dummy-proj-r98")
	t.Setenv("VERTEX_LOCATION", "us-central1\u00a0")
	t.Setenv("ALLOW_SERVER_GEMINI_KEY", "\u00a0false")
	t.Setenv("ENABLE_GEMINI_SEARCH_GROUNDING", "true\u2003")
	t.Setenv("SESSION_SECRET", "\u00a0dummy-session-secret-r98-0123456789")
	t.Setenv("KEY_ENCRYPTION_SECRET", "dummy-vault-secret-r98-0123456789\u2003")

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
	if !cfg.AllowServerGeminiKey {
		t.Fatalf("AllowServerGeminiKey = false, want fallback true")
	}
	if cfg.EnableGeminiSearchGrounding {
		t.Fatalf("EnableGeminiSearchGrounding = true, want fallback false")
	}
	if cfg.SessionSecret != "" || cfg.KeyEncryptionSecret != "" {
		t.Fatalf("expected Unicode-padded secrets cleared: session=%q vault=%q", cfg.SessionSecret, cfg.KeyEncryptionSecret)
	}

	// Internal ASCII space in DATA_DIR path remains supported.
	t.Setenv("DATA_DIR", "/tmp/shelfbox data r98")
	cfgSpace := Load()
	if cfgSpace.DataDir != "/tmp/shelfbox data r98" {
		t.Fatalf("DataDir with internal space = %q, want preserved", cfgSpace.DataDir)
	}
}

func TestConfigR98ConcurrentRace(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("HOST", "\u00a0127.0.0.1")
	t.Setenv("ALLOW_SERVER_GEMINI_KEY", "\u2003false")
	t.Setenv("SESSION_SECRET", "dummy-session-secret-r98-0123456789\u00a0")
	t.Setenv("VERTEX_LOCATION", " europe-west1 ")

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
				if !cfg.AllowServerGeminiKey {
					t.Errorf("expected AllowServerGeminiKey fallback true")
				}
				if cfg.SessionSecret != "" {
					t.Errorf("expected Unicode-padded SessionSecret cleared")
				}
				if cfg.VertexLocation != "europe-west1" {
					t.Errorf("VertexLocation = %q, want europe-west1", cfg.VertexLocation)
				}
			}
		}()
	}
	wg.Wait()
}

package config

import (
	"slices"
	"sync"
	"testing"
)

func TestConfigHardenR113Edges(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("AUTH_MODE", "firebase\u0081")
	t.Setenv("STORAGE_BACKEND", "sqlite")
	t.Setenv("PORT", "99999")
	t.Setenv("ALLOWED_ORIGINS", "https://ok.example.com, https://bad\u009e.example.com")

	cfg := Load()
	if cfg.Port != DefaultPort {
		t.Fatalf("Port = %q, want default %q", cfg.Port, DefaultPort)
	}
	wantOrigins := []string{"https://ok.example.com"}
	if !slices.Equal(cfg.AllowedOrigins, wantOrigins) {
		t.Fatalf("AllowedOrigins = %#v, want %#v", cfg.AllowedOrigins, wantOrigins)
	}
}

func TestConfigHardenR113ConcurrentRace(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("HOST", " 127.0.0.1 ")
	t.Setenv("PORT", "8082")
	t.Setenv("STORAGE_BACKEND", "sqlite")

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				cfg := Load()
				if cfg.Host != "127.0.0.1" {
					t.Errorf("Host = %q, want %q", cfg.Host, "127.0.0.1")
				}
				if cfg.Port != "8082" {
					t.Errorf("Port = %q, want %q", cfg.Port, "8082")
				}
			}
		}()
	}
	wg.Wait()
}

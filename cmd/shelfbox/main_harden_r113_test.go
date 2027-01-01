package main

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/jpaquay/shelfbox/internal/config"
)

func TestValidateStartupConfigEdgesR113(t *testing.T) {
	cases := []struct {
		name    string
		cfg     config.Config
		wantErr string
	}{
		{
			name: "storage backend c1 control character rejected r113",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite\u0081",
			},
			wantErr: "contains control characters",
		},
		{
			name: "auth mode c1 control character rejected r113",
			cfg: config.Config{
				AuthMode:            "firebase\u009e",
				StorageBackend:      "firestore",
				SessionSecret:       "dummy-session-secret-r113-0123456789",
				KeyEncryptionSecret: "dummy-vault-secret-r113-0123456789",
			},
			wantErr: "contains control characters",
		},
		{
			name: "port invalid range string rejected r113",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				Port:           "99999",
			},
			wantErr: "expected 1-65535",
		},
		{
			name: "valid sqlite config accepted r113",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				Host:           "127.0.0.1",
				Port:           "8080",
			},
			wantErr: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateStartupConfig(tc.cfg)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			} else {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("validateStartupConfig() error = %v, want substring %q", err, tc.wantErr)
				}
			}
		})
	}
}

func TestMainR113ConcurrentRace(t *testing.T) {
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for j := 0; j < 30; j++ {
				cfg := config.Config{
					AuthMode:       "none",
					StorageBackend: "sqlite",
					Host:           "127.0.0.1",
					Port:           "8080",
				}
				_ = validateStartupConfig(cfg)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				srv := newHTTPServer(ctx, cfg, nil)
				if srv == nil {
					t.Errorf("newHTTPServer returned nil")
				}
				_, _ = ctx, idx
			}
		}(i)
	}
	wg.Wait()
}

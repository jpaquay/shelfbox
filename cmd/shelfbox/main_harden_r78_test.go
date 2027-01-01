package main

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/config"
)

func TestNewHTTPServerFallsBackOnInternalWhitespaceHostR78(t *testing.T) {
	cases := []struct {
		name string
		host string
		port string
		want string
	}{
		{
			name: "internal ascii space falls back to default host",
			host: "127.0.0.1 extra",
			port: "8080",
			want: config.DefaultHost + ":8080",
		},
		{
			name: "internal nbsp falls back to default host",
			host: "127.0.0.1\u00a0extra",
			port: "8081",
			want: config.DefaultHost + ":8081",
		},
		{
			name: "internal em space falls back to default host",
			host: "host\u2003name",
			port: "08082",
			want: config.DefaultHost + ":8082",
		},
		{
			name: "outer space padding still accepted and trimmed",
			host: " 127.0.0.1 ",
			port: " 08083 ",
			want: "127.0.0.1:8083",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newHTTPServer(context.Background(), config.Config{
				Host: tc.host,
				Port: tc.port,
			}, http.NewServeMux())
			if srv.Addr != tc.want {
				t.Fatalf("Addr = %q, want %q", srv.Addr, tc.want)
			}
		})
	}
}

func TestValidateStartupConfigSecretControlCharsAndPortEdgesR78(t *testing.T) {
	dummySession := "dummy-session-secret-r78-0123456789"
	dummyVault := "dummy-vault-secret-r78-0123456789ab"

	cases := []struct {
		name    string
		cfg     config.Config
		wantErr string
		leaked  string
	}{
		{
			name: "space-only port rejected",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				Port:           "   ",
			},
			wantErr: "invalid PORT",
		},
		{
			name: "overflow port rejected",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				Port:           "99999999999999999999999",
			},
			wantErr: "invalid PORT",
		},
		{
			name: "session secret control char rejected without leak",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				SessionSecret:  dummySession + "\x00",
			},
			wantErr: "SESSION_SECRET contains invalid control characters",
			leaked:  dummySession,
		},
		{
			name: "key encryption secret control char rejected without leak",
			cfg: config.Config{
				AuthMode:            "firebase",
				StorageBackend:      "firestore",
				SessionSecret:       dummySession,
				KeyEncryptionSecret: dummyVault + "\n",
			},
			wantErr: "KEY_ENCRYPTION_SECRET contains invalid control characters",
			leaked:  dummyVault,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateStartupConfig(tc.cfg)
			if err == nil {
				t.Fatalf("expected error containing %q", tc.wantErr)
			}
			msg := err.Error()
			if !strings.Contains(msg, tc.wantErr) {
				t.Fatalf("err = %q, want substring %q", msg, tc.wantErr)
			}
			if tc.leaked != "" && strings.Contains(msg, tc.leaked) {
				t.Fatalf("error leaked secret in %q", msg)
			}
		})
	}
}

func TestMainR78NilGuardsAndConcurrentRace(t *testing.T) {
	if err := serveWithShutdown(context.Background(), &http.Server{}, nil, time.Second); err == nil {
		t.Fatal("expected error when listener is nil")
	}
	var wg sync.WaitGroup
	resumePendingEnrichment(context.Background(), &wg, nil, nil, 10)
	wg.Wait()

	var callers sync.WaitGroup
	for i := 0; i < 8; i++ {
		callers.Add(1)
		go func() {
			defer callers.Done()
			for j := 0; j < 20; j++ {
				srv := newHTTPServer(context.Background(), config.Config{Host: "127.0.0.1\u00a0extra", Port: "08080"}, nil)
				if srv.Addr != config.DefaultHost+":8080" {
					t.Errorf("unexpected Addr = %q", srv.Addr)
				}
				if err := validateStartupConfig(config.Config{Host: "127.0.0.1", Port: "   "}); err == nil {
					t.Errorf("expected error for space-only port")
				}
				resumePendingEnrichment(context.Background(), &wg, nil, nil, 0)
			}
		}()
	}
	callers.Wait()
	wg.Wait()
}

package main

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/jpaquay/shelfbox/internal/config"
)

func TestValidateStartupConfigR103UTF8EdgeSpacesAndLists(t *testing.T) {
	cases := []struct {
		name    string
		cfg     config.Config
		wantErr string
	}{
		{
			name: "auth mode invalid utf8 rejected",
			cfg: config.Config{
				AuthMode:       "none\xff",
				StorageBackend: "sqlite",
			},
			wantErr: "AUTH_MODE contains invalid UTF-8",
		},
		{
			name: "auth mode leading nbsp rejected",
			cfg: config.Config{
				AuthMode:       "\u00a0none",
				StorageBackend: "sqlite",
			},
			wantErr: "AUTH_MODE contains invalid whitespace",
		},
		{
			name: "storage backend invalid utf8 rejected",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite\xfe",
			},
			wantErr: "STORAGE_BACKEND contains invalid UTF-8",
		},
		{
			name: "storage backend trailing em space rejected",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite\u2003",
			},
			wantErr: "STORAGE_BACKEND contains invalid whitespace",
		},
		{
			name: "host leading nbsp rejected",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				Host:           "\u00a0127.0.0.1",
			},
			wantErr: "HOST contains invalid whitespace",
		},
		{
			name: "host invalid utf8 rejected",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				Host:           "127.0.0.1\xff",
			},
			wantErr: "HOST contains invalid UTF-8",
		},
		{
			name: "port invalid utf8 rejected",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				Port:           "8080\xff",
			},
			wantErr: "PORT contains invalid UTF-8",
		},
		{
			name: "allowed origins control char rejected",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				AllowedOrigins: []string{"https://ok.example.com", "https://bad.example.com\n"},
			},
			wantErr: "ALLOWED_ORIGINS contains invalid control characters",
		},
		{
			name: "allowed origins invalid utf8 rejected",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				AllowedOrigins: []string{"https://bad.example.com/\xff"},
			},
			wantErr: "ALLOWED_ORIGINS contains invalid UTF-8",
		},
		{
			name: "allowed origins edge nbsp rejected",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				AllowedOrigins: []string{" \u00a0https://bad.example.com"},
			},
			wantErr: "ALLOWED_ORIGINS contains invalid whitespace",
		},
		{
			name: "unlimited emails control char rejected",
			cfg: config.Config{
				AuthMode:        "none",
				StorageBackend:  "sqlite",
				UnlimitedEmails: []string{"acct@example.com\u0085"},
			},
			wantErr: "UNLIMITED_EMAILS contains invalid control characters",
		},
		{
			name: "unlimited emails invalid utf8 rejected",
			cfg: config.Config{
				AuthMode:        "none",
				StorageBackend:  "sqlite",
				UnlimitedEmails: []string{"acct\xff@example.com"},
			},
			wantErr: "UNLIMITED_EMAILS contains invalid UTF-8",
		},
		{
			name: "unlimited emails internal whitespace rejected",
			cfg: config.Config{
				AuthMode:        "none",
				StorageBackend:  "sqlite",
				UnlimitedEmails: []string{"acct\u00a0user@example.com"},
			},
			wantErr: "UNLIMITED_EMAILS contains invalid whitespace",
		},
		{
			name: "ai backend invalid utf8 rejected",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				AIBackend:      "auto\xff",
			},
			wantErr: "AI_BACKEND contains invalid UTF-8",
		},
		{
			name: "public base url trailing nbsp rejected",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				PublicBaseURL:  "https://app.example.com\u00a0 ",
			},
			wantErr: "PUBLIC_BASE_URL contains invalid whitespace",
		},
		{
			name: "data dir invalid utf8 rejected",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				DataDir:        "/tmp/shelfbox\xff",
			},
			wantErr: "DATA_DIR contains invalid UTF-8",
		},
		{
			name: "valid ascii padded config and lists accepted",
			cfg: config.Config{
				AuthMode:        " none ",
				StorageBackend:  " sqlite ",
				Host:            " 127.0.0.1 ",
				Port:            " 8080 ",
				AllowedOrigins:  []string{" https://app.example.com "},
				UnlimitedEmails: []string{" acct@example.com "},
				PublicBaseURL:   " https://app.example.com ",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateStartupConfig(tc.cfg)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestNewHTTPServerR103RejectsBadUTF8AndUnicodeEdgeSpace(t *testing.T) {
	srv := newHTTPServer(context.Background(), config.Config{
		Host: "\u00a0127.0.0.1",
		Port: "8081\xff",
	}, nil)
	wantAddr := config.DefaultHost + ":" + config.DefaultPort
	if srv.Addr != wantAddr {
		t.Fatalf("srv.Addr = %q, want %q", srv.Addr, wantAddr)
	}

	srv2 := newHTTPServer(context.Background(), config.Config{
		Host: "127.0.0.1\xff",
		Port: "\u00a08081",
	}, nil)
	if srv2.Addr != wantAddr {
		t.Fatalf("srv2.Addr = %q, want %q", srv2.Addr, wantAddr)
	}
}

func TestMainR103ConcurrentRace(t *testing.T) {
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if err := validateStartupConfig(config.Config{
					AuthMode:       "none",
					StorageBackend: "sqlite",
					AllowedOrigins: []string{"https://bad.example.com/\xff"},
				}); err == nil {
					t.Errorf("expected ALLOWED_ORIGINS UTF-8 error")
				}
				if err := validateStartupConfig(config.Config{
					AuthMode:        "none",
					StorageBackend:  "sqlite",
					UnlimitedEmails: []string{"\u2003acct@example.com"},
				}); err == nil {
					t.Errorf("expected UNLIMITED_EMAILS whitespace error")
				}
				if err := validateStartupConfig(config.Config{
					AuthMode:        "none",
					StorageBackend:  "sqlite",
					AllowedOrigins:  []string{"https://ok.example.com"},
					UnlimitedEmails: []string{"acct@example.com"},
				}); err != nil {
					t.Errorf("expected valid config accepted, got %v", err)
				}
			}
		}()
	}
	wg.Wait()
}

package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/config"
)

func TestValidateStartupConfigModeControlCharsR62(t *testing.T) {
	cases := []struct {
		name    string
		cfg     config.Config
		wantErr string
	}{
		{
			name:    "auth mode trailing newline rejected",
			cfg:     config.Config{AuthMode: "none\n", StorageBackend: "sqlite"},
			wantErr: "AUTH_MODE",
		},
		{
			name:    "auth mode leading tab rejected",
			cfg:     config.Config{AuthMode: "\tfirebase", StorageBackend: "firestore"},
			wantErr: "AUTH_MODE",
		},
		{
			name:    "storage backend trailing crlf rejected",
			cfg:     config.Config{AuthMode: "none", StorageBackend: "sqlite\r\n"},
			wantErr: "STORAGE_BACKEND",
		},
		{
			name:    "storage backend embedded nul rejected",
			cfg:     config.Config{AuthMode: "none", StorageBackend: "sql\x00ite"},
			wantErr: "STORAGE_BACKEND",
		},
		{
			name:    "auth mode control char checked before whitespace trim",
			cfg:     config.Config{AuthMode: " firebase\r\n ", StorageBackend: "firestore"},
			wantErr: "contains control characters",
		},
		{
			name: "uppercase space-padded valid modes still accepted",
			cfg: config.Config{
				AuthMode:            " FIREBASE ",
				StorageBackend:      " FIRESTORE ",
				SessionSecret:       "dummy-session-secret-r62-0123456789",
				KeyEncryptionSecret: "dummy-vault-secret-r62-0123456789ab",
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
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestNewHTTPServerNormalizesBracketedIPv6HostR62(t *testing.T) {
	srv := newHTTPServer(context.Background(), config.Config{
		Host: " [::1] ",
		Port: " 08080 ",
	}, http.NewServeMux())

	want := "[::1]:8080"
	if srv.Addr != want {
		t.Fatalf("Addr = %q, want %q", srv.Addr, want)
	}

	// Non-IPv6 bracketed input is preserved verbatim so net.Listen rejects it loudly.
	srvBad := newHTTPServer(context.Background(), config.Config{
		Host: "[127.0.0.1]",
		Port: "8080",
	}, http.NewServeMux())
	if srvBad.Addr != "[127.0.0.1]:8080" {
		t.Fatalf("unexpected addr for bracketed IPv4: %q", srvBad.Addr)
	}
}

func TestRedactStartupErrStripsSecretsR62(t *testing.T) {
	secretBearer := "dummy-bearer-token-r62-0123456789abcdef"
	secretSession := "dummy-session-cookie-r62-abcdef"
	raw := errors.New("upstream failed: Authorization: Bearer " + secretBearer + " shelfbox_session=" + secretSession)

	err := redactStartupErr("open backend", raw)
	msg := err.Error()
	if !strings.HasPrefix(msg, "open backend: ") {
		t.Fatalf("unexpected prefix in %q", msg)
	}
	if strings.Contains(msg, secretBearer) || strings.Contains(msg, secretSession) {
		t.Fatalf("redactStartupErr leaked secret in %q", msg)
	}
	if !strings.Contains(msg, "[REDACTED_TOKEN]") || !strings.Contains(msg, "[REDACTED_SESSION]") {
		t.Fatalf("expected redaction markers in %q", msg)
	}
}

func TestServeWithShutdownPreCanceledContextAndConcurrentValidationR62(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	srv := newHTTPServer(context.Background(), config.Config{Host: "[::1]", Port: "8080"}, nil)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	done := make(chan error, 1)
	go func() {
		done <- serveWithShutdown(ctx, srv, ln, 2*time.Second)
	}()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_ = validateStartupConfig(config.Config{AuthMode: "none\n", StorageBackend: "sqlite"})
				_ = newHTTPServer(context.Background(), config.Config{Host: "[::1]", Port: "08443"}, nil)
				_ = redactStartupErr("init", errors.New("Bearer dummy-r62-concurrent-secret-0123456789"))
			}
		}()
	}
	wg.Wait()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serveWithShutdown(pre-canceled) returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("serveWithShutdown(pre-canceled) timed out")
	}
}

package main

import (
	"context"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/config"
)

func TestValidateStartupConfigSecretControlCharsR57(t *testing.T) {
	validSession := "dummy-session-secret-r57-0123456789"
	validKey := "dummy-vault-secret-r57-0123456789ab"

	cases := []struct {
		name    string
		cfg     config.Config
		wantErr string
	}{
		{
			name: "session secret embedded crlf rejected in firebase mode",
			cfg: config.Config{
				StorageBackend:      "firestore",
				AuthMode:            "firebase",
				SessionSecret:       validSession[:16] + "\r\n" + validSession[16:],
				KeyEncryptionSecret: validKey,
			},
			wantErr: "SESSION_SECRET",
		},
		{
			name: "session secret embedded nul rejected in none mode",
			cfg: config.Config{
				StorageBackend: "sqlite",
				AuthMode:       "none",
				SessionSecret:  "dummy-secret\x00r57-0123456789abcdef",
			},
			wantErr: "SESSION_SECRET contains invalid control characters",
		},
		{
			name: "key encryption secret embedded newline rejected in sqlite mode",
			cfg: config.Config{
				StorageBackend:      "sqlite",
				AuthMode:            "none",
				KeyEncryptionSecret: validKey[:16] + "\n" + validKey[16:],
			},
			wantErr: "KEY_ENCRYPTION_SECRET contains invalid control characters",
		},
		{
			name: "key encryption secret embedded tab rejected in firestore mode",
			cfg: config.Config{
				StorageBackend:      "firestore",
				AuthMode:            "firebase",
				SessionSecret:       validSession,
				KeyEncryptionSecret: validKey[:10] + "\t" + validKey[10:],
			},
			wantErr: "KEY_ENCRYPTION_SECRET contains invalid control characters",
		},
		{
			name: "valid firebase firestore secrets accepted",
			cfg: config.Config{
				StorageBackend:      "firestore",
				AuthMode:            "firebase",
				SessionSecret:       validSession,
				KeyEncryptionSecret: validKey,
				Host:                "127.0.0.1",
				Port:                "08080",
			},
		},
		{
			name: "whitespace-only port rejected",
			cfg: config.Config{
				Host: "127.0.0.1",
				Port: "   ",
			},
			wantErr: "invalid PORT",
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

func TestNewHTTPServerNormalizesLeadingZeroPortR57(t *testing.T) {
	srv := newHTTPServer(context.Background(), config.Config{
		Host: " 127.0.0.1 ",
		Port: " 008443 ",
	}, http.NewServeMux())

	want := net.JoinHostPort("127.0.0.1", "8443")
	if srv.Addr != want {
		t.Fatalf("Addr = %q, want %q", srv.Addr, want)
	}
}

func TestServeWithShutdownNilContextAndConcurrentStartupValidationR57(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	srv := newHTTPServer(nil, config.Config{Host: "127.0.0.1", Port: "08080"}, nil)

	done := make(chan error, 1)
	go func() {
		//nolint:staticcheck // intentionally testing nil context guard in serveWithShutdown
		done <- serveWithShutdown(nil, srv, ln, 0)
	}()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_ = validateStartupConfig(config.Config{
					StorageBackend:      "firestore",
					AuthMode:            "firebase",
					SessionSecret:       "dummy-session-secret-r57-0123456789",
					KeyEncryptionSecret: "dummy-vault-secret-r57-0123456789ab",
					Host:                "127.0.0.1",
					Port:                "08080",
				})
				_ = newHTTPServer(context.Background(), config.Config{Host: "127.0.0.1", Port: "009090"}, nil)
			}
		}()
	}
	wg.Wait()

	// Closing the server cleanly unblocks serveWithShutdown(nil, ...).
	if err := srv.Close(); err != nil {
		t.Fatalf("srv.Close: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serveWithShutdown(nil) returned unexpected error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("serveWithShutdown(nil) timed out after srv.Close")
	}
}

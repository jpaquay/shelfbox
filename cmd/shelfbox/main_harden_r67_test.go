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

func TestValidateStartupConfigRedactsSecretInErrorsR67(t *testing.T) {
	dummyBearer := "dummy-bearer-token-r67-0123456789abcdef"
	dummySession := "dummy-session-val-r67-abcdef012345"

	cases := []struct {
		name   string
		cfg    config.Config
		leaked string
		marker string
	}{
		{
			name:   "AUTH_MODE echoes redacted bearer token",
			cfg:    config.Config{AuthMode: "Bearer " + dummyBearer, StorageBackend: "sqlite"},
			leaked: dummyBearer,
			marker: "[REDACTED_TOKEN]",
		},
		{
			name:   "AUTH_MODE control char echoes redacted bearer token",
			cfg:    config.Config{AuthMode: "Bearer " + dummyBearer + "\n", StorageBackend: "sqlite"},
			leaked: dummyBearer,
			marker: "[REDACTED_TOKEN]",
		},
		{
			name:   "STORAGE_BACKEND echoes redacted session cookie",
			cfg:    config.Config{AuthMode: "none", StorageBackend: "shelfbox_session=" + dummySession},
			leaked: dummySession,
			marker: "[REDACTED_SESSION]",
		},
		{
			name:   "PORT echoes redacted bearer token",
			cfg:    config.Config{AuthMode: "none", StorageBackend: "sqlite", Port: "Bearer " + dummyBearer},
			leaked: dummyBearer,
			marker: "[REDACTED_TOKEN]",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateStartupConfig(tc.cfg)
			if err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
			msg := err.Error()
			if strings.Contains(msg, tc.leaked) {
				t.Fatalf("validateStartupConfig leaked secret in %q", msg)
			}
			if !strings.Contains(msg, tc.marker) {
				t.Fatalf("validateStartupConfig missing %q in %q", tc.marker, msg)
			}
		})
	}
}

func TestNewHTTPServerNormalizesIPv6ZoneHostR67(t *testing.T) {
	srv := newHTTPServer(context.Background(), config.Config{
		Host: " [fe80::1%eth0] ",
		Port: " 08080 ",
	}, http.NewServeMux())
	if want := "[fe80::1%eth0]:8080"; srv.Addr != want {
		t.Fatalf("Addr = %q, want %q", srv.Addr, want)
	}

	srvBad := newHTTPServer(context.Background(), config.Config{
		Host: "[127.0.0.1]",
		Port: "8080",
	}, http.NewServeMux())
	if want := "[127.0.0.1]:8080"; srvBad.Addr != want {
		t.Fatalf("Addr = %q, want %q", srvBad.Addr, want)
	}

	srvV4Mapped := newHTTPServer(context.Background(), config.Config{
		Host: "[::ffff:127.0.0.1]",
		Port: "8080",
	}, http.NewServeMux())
	if want := "[[::ffff:127.0.0.1]]:8080"; srvV4Mapped.Addr != want {
		t.Fatalf("Addr = %q, want %q", srvV4Mapped.Addr, want)
	}
}

func TestRedactStartupErrNilAndPrefixRedactionR67(t *testing.T) {
	secret := "dummy-prefix-token-r67-0123456789abcdef"
	errNil := redactStartupErr("open Bearer "+secret, nil)
	if errNil == nil {
		t.Fatal("expected non-nil error")
	}
	if strings.Contains(errNil.Error(), secret) || !strings.Contains(errNil.Error(), "[REDACTED_TOKEN]") {
		t.Fatalf("unexpected redacted nil-err message: %q", errNil.Error())
	}

	errBoth := redactStartupErr("listen Bearer "+secret, errors.New("shelfbox_session=dummy-cookie-r67"))
	msg := errBoth.Error()
	if strings.Contains(msg, secret) || strings.Contains(msg, "dummy-cookie-r67") {
		t.Fatalf("redactStartupErr leaked secret in %q", msg)
	}
}

func TestServeWithShutdownPreCanceledClosesListenerWithoutAcceptingR67(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	addr := ln.Addr().String()
	srv := newHTTPServer(context.Background(), config.Config{Host: "127.0.0.1", Port: "8080"}, nil)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := serveWithShutdown(ctx, srv, ln, 2*time.Second); err != nil {
		t.Fatalf("serveWithShutdown(pre-canceled) returned error: %v", err)
	}

	// Listener must already be closed immediately after return.
	if conn, dialErr := net.DialTimeout("tcp", addr, 250*time.Millisecond); dialErr == nil {
		_ = conn.Close()
		t.Fatalf("expected listener %s closed after pre-canceled serveWithShutdown", addr)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_ = validateStartupConfig(config.Config{AuthMode: "Bearer dummy-r67-concurrent-0123456789"})
				_ = newHTTPServer(context.Background(), config.Config{Host: "[fe80::1%eth0]", Port: "08443"}, nil)
				_ = redactStartupErr("open Bearer dummy-r67-concurrent-0123456789", nil)
			}
		}()
	}
	wg.Wait()
}

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/config"
)

func TestValidateStartupConfigR118Edges(t *testing.T) {
	validVault := "dummy-vault-secret-r118-0123456789abcdef"
	validSession := "dummy-session-secret-r118-0123456789abcdef"
	badUTF8 := string([]byte{0xff, 0xfe, 'a'})

	cases := []struct {
		name    string
		cfg     config.Config
		wantErr string
	}{
		{
			name: "none auth mode rejects control char in session secret",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				SessionSecret:  "dummy-secret\x07r118",
			},
			wantErr: "SESSION_SECRET contains invalid control characters",
		},
		{
			name: "none auth mode rejects invalid utf8 in session secret",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				SessionSecret:  badUTF8,
			},
			wantErr: "SESSION_SECRET contains invalid UTF-8",
		},
		{
			name: "firestore with none auth still requires vault secret",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "firestore",
			},
			wantErr: "KEY_ENCRYPTION_SECRET is required",
		},
		{
			name: "whitespace-only port rejected",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				Port:           "   ",
			},
			wantErr: "expected 1-65535",
		},
		{
			name: "port zero rejected",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				Port:           "0",
			},
			wantErr: "expected 1-65535",
		},
		{
			name: "port above 65535 rejected",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				Port:           "65536",
			},
			wantErr: "expected 1-65535",
		},
		{
			name: "negative port rejected",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				Port:           "-8080",
			},
			wantErr: "expected 1-65535",
		},
		{
			name: "invalid utf8 in port rejected",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				Port:           badUTF8,
			},
			wantErr: "PORT contains invalid UTF-8",
		},
		{
			name: "unicode space inside host rejected",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				Host:           "example.com\u00a0extra",
			},
			wantErr: "HOST contains invalid whitespace",
		},
		{
			name: "allowed origin with edge unicode space rejected",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				AllowedOrigins: []string{"\u00a0https://app.example.com"},
			},
			wantErr: "ALLOWED_ORIGINS contains invalid whitespace",
		},
		{
			name: "unlimited email with control char rejected",
			cfg: config.Config{
				AuthMode:        "none",
				StorageBackend:  "sqlite",
				UnlimitedEmails: []string{"user@example.com\n"},
			},
			wantErr: "UNLIMITED_EMAILS contains invalid control characters",
		},
		{
			name: "ai backend control char rejected",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				AIBackend:      "vertex\x00",
			},
			wantErr: "contains control characters",
		},
		{
			name: "ai backend invalid utf8 rejected",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				AIBackend:      badUTF8,
			},
			wantErr: "AI_BACKEND contains invalid UTF-8",
		},
		{
			name: "gemini api key field rejects invalid utf8",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				GeminiAPIKey:   badUTF8,
			},
			wantErr: "GEMINI_API_KEY contains invalid UTF-8",
		},
		{
			name: "db path rejects control char",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				DBPath:         "/tmp/shelfbox\x1f.db",
			},
			wantErr: "DB_PATH contains invalid control characters",
		},
		{
			name: "valid firebase firestore config accepted",
			cfg: config.Config{
				AuthMode:            " firebase ",
				StorageBackend:      " firestore ",
				Host:                " 127.0.0.1 ",
				Port:                " 8080 ",
				SessionSecret:       validSession,
				KeyEncryptionSecret: validVault,
				AllowedOrigins:      []string{" https://app.example.com "},
				UnlimitedEmails:     []string{" reader@example.com "},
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
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("validateStartupConfig() error = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestValidateTokenFieldAndRedactR118(t *testing.T) {
	if err := validateTokenField("PUBLIC_BASE_URL", "  https://app.example.com  "); err != nil {
		t.Fatalf("expected outer ASCII spaces to be allowed, got: %v", err)
	}
	if err := validateTokenField("PUBLIC_BASE_URL", "https://app.example.com\t"); err == nil {
		t.Fatal("expected trailing tab to be rejected")
	}
	if err := validateTokenField("PUBLIC_BASE_URL", "https://app.example.com\u2003"); err == nil {
		t.Fatal("expected trailing unicode space to be rejected")
	}

	dummyBearer := "dummy-bearer-token-r118-0123456789abcdef"
	dummyCookie := "dummy-cookie-value-r118-0123456789abcdef"

	errNil := redactStartupErr("init Bearer "+dummyBearer, nil)
	if strings.Contains(errNil.Error(), dummyBearer) {
		t.Fatalf("redactStartupErr(nil) leaked bearer token: %q", errNil.Error())
	}

	errBoth := redactStartupErr(
		"open Bearer "+dummyBearer,
		fmt.Errorf("cookie shelfbox_session=%s failed", dummyCookie),
	)
	msg := errBoth.Error()
	if strings.Contains(msg, dummyBearer) || strings.Contains(msg, dummyCookie) {
		t.Fatalf("redactStartupErr leaked secret in %q", msg)
	}
	if !strings.Contains(msg, "[REDACTED_TOKEN]") || !strings.Contains(msg, "[REDACTED_SESSION]") {
		t.Fatalf("redactStartupErr missing redaction placeholders in %q", msg)
	}
}

func TestServeWithShutdownAndHelpersR118Race(t *testing.T) {
	// Verify nil/edge handling in newHTTPServer.
	srvIPv6 := newHTTPServer(nil, config.Config{Host: "[::1]", Port: "00808"}, nil)
	if srvIPv6.Addr != "[::1]:808" {
		t.Fatalf("newHTTPServer IPv6 Addr = %q, want %q", srvIPv6.Addr, "[::1]:808")
	}
	srvFallback := newHTTPServer(nil, config.Config{Host: "\u00a0bad", Port: "0"}, nil)
	wantFallback := net.JoinHostPort(config.DefaultHost, config.DefaultPort)
	if srvFallback.Addr != wantFallback {
		t.Fatalf("newHTTPServer fallback Addr = %q, want %q", srvFallback.Addr, wantFallback)
	}

	// Verify graceful shutdown drains concurrent in-flight requests cleanly.
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	var hitCount atomic.Int64

	mux := http.NewServeMux()
	mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		if hitCount.Add(1) == 1 {
			close(started)
			<-release
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok-r118")
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	httpSrv := newHTTPServer(context.Background(), config.Config{Host: "127.0.0.1", Port: "8080"}, mux)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}

	serveErrCh := make(chan error, 1)
	go func() {
		serveErrCh <- serveWithShutdown(ctx, httpSrv, ln, 3*time.Second)
	}()

	url := "http://" + ln.Addr().String() + "/slow"
	client := &http.Client{Timeout: 3 * time.Second}
	var reqWG sync.WaitGroup
	reqErrCh := make(chan error, 4)

	reqWG.Add(1)
	go func() {
		defer reqWG.Done()
		resp, gErr := client.Get(url)
		if gErr != nil {
			reqErrCh <- gErr
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			reqErrCh <- fmt.Errorf("unexpected status %d", resp.StatusCode)
		}
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for in-flight request to start")
	}

	cancel()
	time.Sleep(20 * time.Millisecond)
	releaseOnce.Do(func() { close(release) })
	reqWG.Wait()
	close(reqErrCh)
	for rErr := range reqErrCh {
		t.Fatalf("in-flight request failed during graceful shutdown: %v", rErr)
	}

	select {
	case sErr := <-serveErrCh:
		if sErr != nil {
			t.Fatalf("serveWithShutdown returned error: %v", sErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("serveWithShutdown timed out waiting for exit")
	}

	// Verify serveWithShutdown closes listener when server is nil.
	ln2, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen 2: %v", err)
	}
	if err := serveWithShutdown(context.Background(), nil, ln2, time.Second); err == nil {
		t.Fatal("expected error for nil server")
	}
	if _, aErr := ln2.Accept(); aErr == nil || !errors.Is(aErr, net.ErrClosed) {
		t.Fatalf("expected closed listener error, got: %v", aErr)
	}

	// Verify resumePendingEnrichment guards safely under concurrent calls.
	canceledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	var wg sync.WaitGroup
	var resumeWG sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resumePendingEnrichment(canceledCtx, &resumeWG, nil, nil, 10)
			resumePendingEnrichment(context.Background(), &resumeWG, nil, nil, -1)
			resumePendingEnrichment(context.Background(), &resumeWG, nil, nil, 0)
		}()
	}
	wg.Wait()
	resumeWG.Wait()
}

package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/db"
	"github.com/jpaquay/shelfbox/internal/enrich"
)

func TestValidateStartupConfig(t *testing.T) {
	validSecret := strings.Repeat("s", 32)
	validKey := strings.Repeat("k", 32)

	tests := []struct {
		name    string
		cfg     config.Config
		wantErr string
	}{
		{
			name: "zero value defaults allowed",
			cfg:  config.Config{},
		},
		{
			name: "sqlite auth none valid",
			cfg: config.Config{
				StorageBackend: "sqlite",
				AuthMode:       "none",
				Host:           "127.0.0.1",
				Port:           "8080",
			},
		},
		{
			name: "firebase with sqlite rejected",
			cfg: config.Config{
				StorageBackend:      "sqlite",
				AuthMode:            "firebase",
				SessionSecret:       validSecret,
				KeyEncryptionSecret: validKey,
			},
			wantErr: "requires STORAGE_BACKEND=firestore",
		},
		{
			name: "padded uppercase firebase with sqlite cannot bypass check",
			cfg: config.Config{
				StorageBackend:      " SQLITE ",
				AuthMode:            " FIREBASE ",
				SessionSecret:       validSecret,
				KeyEncryptionSecret: validKey,
			},
			wantErr: "requires STORAGE_BACKEND=firestore",
		},
		{
			name: "invalid auth mode rejected",
			cfg: config.Config{
				StorageBackend: "sqlite",
				AuthMode:       "oauth2",
			},
			wantErr: "invalid AUTH_MODE",
		},
		{
			name: "invalid storage backend rejected",
			cfg: config.Config{
				StorageBackend: "postgres",
				AuthMode:       "none",
			},
			wantErr: "invalid STORAGE_BACKEND",
		},
		{
			name: "firebase firestore missing session secret rejected",
			cfg: config.Config{
				StorageBackend:      "firestore",
				AuthMode:            "firebase",
				KeyEncryptionSecret: validKey,
			},
			wantErr: "SESSION_SECRET",
		},
		{
			name: "firebase firestore short session secret rejected",
			cfg: config.Config{
				StorageBackend:      "firestore",
				AuthMode:            "firebase",
				SessionSecret:       strings.Repeat("x", 31),
				KeyEncryptionSecret: validKey,
			},
			wantErr: "SESSION_SECRET",
		},
		{
			name: "firebase firestore missing key encryption secret rejected",
			cfg: config.Config{
				StorageBackend: "firestore",
				AuthMode:       "firebase",
				SessionSecret:  validSecret,
			},
			wantErr: "KEY_ENCRYPTION_SECRET",
		},
		{
			name: "firestore with auth none still requires key encryption secret",
			cfg: config.Config{
				StorageBackend: "FIRESTORE",
				AuthMode:       "none",
			},
			wantErr: "KEY_ENCRYPTION_SECRET",
		},
		{
			name: "sqlite with short non-empty key encryption secret rejected",
			cfg: config.Config{
				StorageBackend:      "sqlite",
				AuthMode:            "none",
				KeyEncryptionSecret: "too-short",
			},
			wantErr: "KEY_ENCRYPTION_SECRET",
		},
		{
			name: "host with control char rejected",
			cfg: config.Config{
				Host: "127.0.0.1\r\n",
			},
			wantErr: "HOST",
		},
		{
			name: "invalid port zero rejected",
			cfg: config.Config{
				Port: "0",
			},
			wantErr: "invalid PORT",
		},
		{
			name: "invalid port above range rejected",
			cfg: config.Config{
				Port: "65536",
			},
			wantErr: "invalid PORT",
		},
		{
			name: "invalid port signed rejected",
			cfg: config.Config{
				Port: "+8080",
			},
			wantErr: "invalid PORT",
		},
		{
			name: "invalid port non-numeric rejected",
			cfg: config.Config{
				Port: "http",
			},
			wantErr: "invalid PORT",
		},
		{
			name: "invalid port control char rejected",
			cfg: config.Config{
				Port: "8080\n",
			},
			wantErr: "invalid PORT",
		},
		{
			name: "firebase firestore valid with normalized casing",
			cfg: config.Config{
				StorageBackend:      " Firestore ",
				AuthMode:            " Firebase ",
				SessionSecret:       validSecret,
				KeyEncryptionSecret: validKey,
				Host:                "::1",
				Port:                "8443",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateStartupConfig(tc.cfg)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("expected nil error, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestNewHTTPServerBoundsAndIPv6(t *testing.T) {
	type ctxKey struct{}
	baseCtx := context.WithValue(context.Background(), ctxKey{}, "shelfbox-ctx")

	srv := newHTTPServer(baseCtx, config.Config{
		Host:                "::1",
		Port:                "9090",
		HTTPWriteTimeoutSec: 120,
	}, http.NewServeMux())

	if srv.Addr != "[::1]:9090" {
		t.Fatalf("expected IPv6 Addr [::1]:9090, got %q", srv.Addr)
	}
	if srv.ReadHeaderTimeout != 10*time.Second || srv.ReadTimeout != 60*time.Second || srv.WriteTimeout != 120*time.Second || srv.IdleTimeout != 60*time.Second {
		t.Fatalf("unexpected timeouts: rh=%v r=%v w=%v i=%v", srv.ReadHeaderTimeout, srv.ReadTimeout, srv.WriteTimeout, srv.IdleTimeout)
	}
	if srv.MaxHeaderBytes != 64<<10 {
		t.Fatalf("expected MaxHeaderBytes=65536, got %d", srv.MaxHeaderBytes)
	}
	if got := srv.BaseContext(nil).Value(ctxKey{}); got != "shelfbox-ctx" {
		t.Fatalf("expected BaseContext propagation, got %v", got)
	}

	// Invalid Host/Port and out-of-bounds WriteTimeout fall back to safe defaults.
	fallback := newHTTPServer(nil, config.Config{
		Host:                "bad\x00host",
		Port:                "99999",
		HTTPWriteTimeoutSec: 5,
	}, http.NewServeMux())
	wantAddr := net.JoinHostPort(config.DefaultHost, config.DefaultPort)
	if fallback.Addr != wantAddr {
		t.Fatalf("expected fallback Addr %q, got %q", wantAddr, fallback.Addr)
	}
	if fallback.WriteTimeout != time.Duration(config.DefaultHTTPWriteTimeoutSec)*time.Second {
		t.Fatalf("expected fallback WriteTimeout, got %v", fallback.WriteTimeout)
	}
}

func TestServeWithShutdownDrainsInFlightAndIsRaceFree(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var reqCount atomic.Int64

	mux := http.NewServeMux()
	mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("drained"))
	})
	mux.HandleFunc("/ping", func(w http.ResponseWriter, r *http.Request) {
		reqCount.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	ctx, cancel := context.WithCancel(context.Background())
	srv := newHTTPServer(ctx, config.Config{Host: "127.0.0.1", Port: "8080"}, mux)

	done := make(chan error, 1)
	go func() {
		done <- serveWithShutdown(ctx, srv, ln, 2*time.Second)
	}()

	baseURL := "http://" + ln.Addr().String()
	client := &http.Client{Timeout: 2 * time.Second}

	// Concurrent fast requests before shutdown.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := client.Get(baseURL + "/ping")
			if err != nil {
				t.Errorf("GET /ping failed: %v", err)
				return
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Errorf("GET /ping status = %d, want 200", resp.StatusCode)
			}
		}()
	}
	wg.Wait()
	if reqCount.Load() != 8 {
		t.Fatalf("expected 8 ping requests, got %d", reqCount.Load())
	}

	// Start in-flight slow request, trigger shutdown, then release it.
	slowStatus := make(chan int, 1)
	slowErr := make(chan error, 1)
	go func() {
		resp, err := client.Get(baseURL + "/slow")
		if err != nil {
			slowErr <- err
			return
		}
		_ = resp.Body.Close()
		slowStatus <- resp.StatusCode
	}()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for /slow handler entry")
	}

	cancel()
	// Give Shutdown a brief moment to stop accepting new connections before releasing /slow.
	time.Sleep(25 * time.Millisecond)
	close(release)

	select {
	case err := <-slowErr:
		t.Fatalf("in-flight /slow request failed during graceful shutdown: %v", err)
	case code := <-slowStatus:
		if code != http.StatusOK {
			t.Fatalf("in-flight /slow status = %d, want 200", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for /slow response")
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serveWithShutdown returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("serveWithShutdown did not return promptly")
	}
}

func TestServeWithShutdownTimeoutForcesClose(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	defer close(release)

	mux := http.NewServeMux()
	mux.HandleFunc("/hang", func(w http.ResponseWriter, r *http.Request) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
	})

	ctx, cancel := context.WithCancel(context.Background())
	srv := newHTTPServer(ctx, config.Config{Host: "127.0.0.1", Port: "8080"}, mux)

	done := make(chan error, 1)
	go func() {
		done <- serveWithShutdown(ctx, srv, ln, 50*time.Millisecond)
	}()

	reqDone := make(chan struct{})
	go func() {
		defer close(reqDone)
		resp, err := (&http.Client{Timeout: 2 * time.Second}).Get("http://" + ln.Addr().String() + "/hang")
		if err == nil {
			_ = resp.Body.Close()
		}
	}()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for /hang handler")
	}

	cancel()

	select {
	case err := <-done:
		if err == nil || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded shutdown error, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("serveWithShutdown did not return after shutdown timeout")
	}
	<-reqDone
}

func TestServeWithShutdownListenAndNilErrors(t *testing.T) {
	if err := serveWithShutdown(context.Background(), nil, nil, 0); err == nil {
		t.Fatal("expected error for nil server/listener")
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	_ = ln.Close()

	srv := newHTTPServer(context.Background(), config.Config{}, http.NewServeMux())
	if err := serveWithShutdown(context.Background(), srv, ln, time.Second); err == nil {
		t.Fatal("expected error when serving on closed listener")
	}
}

func TestResumePendingEnrichmentWaitsAndCancels(t *testing.T) {
	tmp := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	store, err := db.Open(ctx, filepath.Join(tmp, "test.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	enricher := enrich.NewService(store, filepath.Join(tmp, "covers"), "", "", nil)

	// Nil guards and pre-cancelled context must return cleanly without racing store.Close().
	var wg sync.WaitGroup
	resumePendingEnrichment(ctx, &wg, nil, enricher, 10)
	resumePendingEnrichment(ctx, &wg, store, nil, 10)
	resumePendingEnrichment(ctx, &wg, store, enricher, 0)

	cancel()
	resumePendingEnrichment(ctx, &wg, store, enricher, startupResumeEnrichLimit)
	wg.Wait()

	// Active context on empty DB queries and exits cleanly before store.Close().
	resumePendingEnrichment(context.Background(), &wg, store, enricher, startupResumeEnrichLimit)
	wg.Wait()
}

func TestRunStartupValidationFailure(t *testing.T) {
	err := run(context.Background(), config.Config{
		StorageBackend: "sqlite",
		AuthMode:       "firebase",
	})
	if err == nil || !strings.Contains(err.Error(), "startup config error") {
		t.Fatalf("expected startup config error, got %v", err)
	}
}

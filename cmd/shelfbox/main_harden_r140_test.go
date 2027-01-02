package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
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

type r140ResumeStore struct {
	db.Store
	ids   []string
	err   error
	calls atomic.Int64
}

func (s *r140ResumeStore) ListItemsNeedingEnrichment(_ context.Context, _ int) ([]string, error) {
	s.calls.Add(1)
	if s.err != nil {
		return nil, s.err
	}
	return s.ids, nil
}

func TestCmdR140_StartupValidationAndErrorRedaction(t *testing.T) {
	dummyEnc := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	dummySess := "dummy-r140-session-secret-0123456789abcdef"

	// Firebase mode requires firestore backend, >=32-byte session secret, and encryption key.
	if err := validateStartupConfig(config.Config{
		AuthMode:            "firebase",
		StorageBackend:      "sqlite",
		SessionSecret:       dummySess,
		KeyEncryptionSecret: dummyEnc,
	}); err == nil || !strings.Contains(err.Error(), "firestore") {
		t.Fatalf("firebase+sqlite err = %v, want firestore requirement", err)
	}
	if err := validateStartupConfig(config.Config{
		AuthMode:            "firebase",
		StorageBackend:      "firestore",
		SessionSecret:       "too-short",
		KeyEncryptionSecret: dummyEnc,
	}); err == nil {
		t.Fatal("firebase+firestore with short secret succeeded, want error")
	}
	if err := validateStartupConfig(config.Config{
		AuthMode:       "firebase",
		StorageBackend: "firestore",
		SessionSecret:  dummySess,
	}); err == nil {
		t.Fatal("firebase+firestore without KeyEncryptionSecret succeeded, want error")
	}
	if err := validateStartupConfig(config.Config{
		AuthMode:            "firebase",
		StorageBackend:      "firestore",
		SessionSecret:       dummySess,
		KeyEncryptionSecret: dummyEnc,
		Port:                "08080",
	}); err != nil {
		t.Fatalf("valid firebase+firestore config failed: %v", err)
	}

	// Port validation boundaries.
	for _, badPort := range []string{"0", "65536", "+8080", "-1", "8080\u00a0", "80\n80", "abc"} {
		if err := validateStartupConfig(config.Config{Port: badPort}); err == nil {
			t.Fatalf("validateStartupConfig(Port=%q) succeeded, want error", badPort)
		}
	}

	// newHTTPServer IPv6 bracket unwrapping (loopback only), leading-zero port normalization, and nil defaults.
	sLoop := newHTTPServer(nil, config.Config{Host: "[::1]", Port: "08080"}, nil)
	if sLoop.Addr != "[::1]:8080" || sLoop.Handler == nil || sLoop.BaseContext(nil) == nil {
		t.Fatalf("newHTTPServer([::1], 08080) = (addr=%q handlerNil=%v)", sLoop.Addr, sLoop.Handler == nil)
	}
	sInvalid := newHTTPServer(nil, config.Config{Host: "bad\u00a0host", Port: "99999"}, nil)
	if sInvalid.Addr != net.JoinHostPort(config.DefaultHost, config.DefaultPort) {
		t.Fatalf("newHTTPServer(invalid) addr = %q, want default", sInvalid.Addr)
	}
	sV4Mapped := newHTTPServer(nil, config.Config{Host: "[::ffff:127.0.0.1]", Port: "8080"}, nil)
	if !strings.Contains(sV4Mapped.Addr, "[[::ffff:127.0.0.1]]") {
		t.Fatalf("expected IPv4-mapped bracketed host not unwrapped, got %q", sV4Mapped.Addr)
	}

	// redactStartupErr handles nil error and strips dummy Bearer/cookie/split-PEM values from both prefix and error.
	if err := redactStartupErr("startup failed", nil); err == nil || err.Error() != "startup failed" {
		t.Fatalf("redactStartupErr(nil) = %v, want 'startup failed'", err)
	}
	dummyBearer := "dummy-r140-bearer-value-9876543210"
	dummyCookie := "dummy-r140-cookie-value-9876543210"
	splitPEM := "-----" + "BEGIN PRIVATE KEY" + "-----\nDUMMY-BODY\n-----" + "END PRIVATE KEY" + "-----"
	redacted := redactStartupErr(
		"prefix Bearer "+dummyBearer,
		errors.New("cookie shelfbox_session="+dummyCookie+" key "+splitPEM),
	)
	msg := redacted.Error()
	for _, leak := range []string{dummyBearer, dummyCookie, "DUMMY-BODY"} {
		if strings.Contains(msg, leak) {
			t.Fatalf("redactStartupErr leaked %q in %q", leak, msg)
		}
	}
	if !strings.Contains(msg, "[REDACTED_TOKEN]") || !strings.Contains(msg, "[REDACTED_SESSION]") || !strings.Contains(msg, "[REDACTED_PRIVATE_KEY]") {
		t.Fatalf("redactStartupErr missing redaction markers: %q", msg)
	}
}

func TestCmdR140_NewHTTPServerDefaultsAndServeWithShutdown(t *testing.T) {
	// Nil server closes non-nil listener and returns error.
	ln1, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen ln1: %v", err)
	}
	if err := serveWithShutdown(context.Background(), nil, ln1, time.Second); err == nil {
		t.Fatal("serveWithShutdown(nil srv) succeeded, want error")
	}
	if _, err := ln1.Accept(); err == nil {
		t.Fatal("expected ln1 to be closed after serveWithShutdown(nil srv)")
	}

	// Nil listener returns error.
	if err := serveWithShutdown(context.Background(), &http.Server{}, nil, time.Second); err == nil {
		t.Fatal("serveWithShutdown(nil ln) succeeded, want error")
	}

	// Pre-canceled context closes listener and returns nil.
	ln2, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen ln2: %v", err)
	}
	preCtx, preCancel := context.WithCancel(context.Background())
	preCancel()
	if err := serveWithShutdown(preCtx, newHTTPServer(preCtx, config.Config{}, nil), ln2, 0); err != nil {
		t.Fatalf("serveWithShutdown(pre-canceled) = %v, want nil", err)
	}
	if _, err := ln2.Accept(); err == nil {
		t.Fatal("expected ln2 closed on pre-canceled context")
	}

	// Already-closed listener causes Serve error propagation.
	ln3, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen ln3: %v", err)
	}
	_ = ln3.Close()
	if err := serveWithShutdown(context.Background(), newHTTPServer(nil, config.Config{}, nil), ln3, time.Second); err == nil || !strings.Contains(err.Error(), "http server failed:") {
		t.Fatalf("serveWithShutdown(closed ln) = %v, want http server failed", err)
	}

	// Graceful drain completes an in-flight request cleanly when ctx is canceled before shutdownTimeout.
	ln4, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen ln4: %v", err)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/drain", func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		_, _ = w.Write([]byte("drained-r140"))
	})
	drainCtx, drainCancel := context.WithCancel(context.Background())
	srvErrCh := make(chan error, 1)
	go func() {
		srvErrCh <- serveWithShutdown(drainCtx, newHTTPServer(context.Background(), config.Config{}, mux), ln4, 2*time.Second)
	}()

	respCh := make(chan string, 1)
	go func() {
		resp, rErr := http.Get("http://" + ln4.Addr().String() + "/drain")
		if rErr != nil {
			respCh <- "ERR:" + rErr.Error()
			return
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		respCh <- string(b)
	}()
	<-started
	drainCancel()
	time.Sleep(25 * time.Millisecond)
	close(release)

	if got := <-respCh; got != "drained-r140" {
		t.Fatalf("in-flight response = %q, want drained-r140", got)
	}
	if err := <-srvErrCh; err != nil {
		t.Fatalf("graceful serveWithShutdown error = %v, want nil", err)
	}
}

func TestCmdR140_RunOfflineErrorsAndResumeEnrichmentRace(t *testing.T) {
	base := t.TempDir()

	// CoversDir pointing to a regular file fails with redacted "create covers dir" error.
	coversAsFile := filepath.Join(base, "covers-file")
	if err := os.WriteFile(coversAsFile, []byte("x"), 0o644); err != nil {
		t.Fatalf("WriteFile coversAsFile: %v", err)
	}
	if err := run(nil, config.Config{
		StorageBackend: "sqlite",
		AuthMode:       "none",
		DataDir:        base,
		CoversDir:      coversAsFile,
		ScansDir:       filepath.Join(base, "scans"),
		DBPath:         filepath.Join(base, "r140.db"),
	}); err == nil || !strings.Contains(err.Error(), "create covers dir:") {
		t.Fatalf("run(coversAsFile) = %v, want create covers dir error", err)
	}

	// Listen conflict on already-bound loopback port returns redacted listen error.
	busyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen busy: %v", err)
	}
	defer busyLn.Close()
	_, busyPort, err := net.SplitHostPort(busyLn.Addr().String())
	if err != nil {
		t.Fatalf("SplitHostPort: %v", err)
	}
	if err := run(context.Background(), config.Config{
		StorageBackend: "sqlite",
		AuthMode:       "none",
		Host:           "127.0.0.1",
		Port:           busyPort,
		DataDir:        base,
		CoversDir:      filepath.Join(base, "covers-ok"),
		ScansDir:       filepath.Join(base, "scans-ok"),
		DBPath:         filepath.Join(base, "r140-busy.db"),
	}); err == nil || !strings.Contains(err.Error(), "listen 127.0.0.1:"+busyPort) {
		t.Fatalf("run(busy port) = %v, want listen error", err)
	}

	// resumePendingEnrichment guards + error path + concurrent WaitGroup race safety.
	fakeErrStore := &r140ResumeStore{err: errors.New("db-unavailable-r140")}
	fakeIDsStore := &r140ResumeStore{ids: []string{"item-1", "item-2"}}
	enricher := enrich.NewService(fakeIDsStore, filepath.Join(base, "covers-ok"), "", "", nil)

	var wg sync.WaitGroup
	resumePendingEnrichment(context.Background(), &wg, nil, enricher, 10)
	resumePendingEnrichment(context.Background(), &wg, fakeIDsStore, nil, 10)
	resumePendingEnrichment(context.Background(), &wg, fakeIDsStore, enricher, 0)
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	resumePendingEnrichment(canceledCtx, &wg, fakeIDsStore, enricher, 10)
	wg.Wait()
	if fakeIDsStore.calls.Load() != 0 {
		t.Fatalf("guarded resumePendingEnrichment calls = %d, want 0", fakeIDsStore.calls.Load())
	}

	for i := 0; i < 6; i++ {
		resumePendingEnrichment(context.Background(), &wg, fakeErrStore, enricher, 5)
		resumePendingEnrichment(context.Background(), &wg, fakeIDsStore, enricher, 5)
	}
	wg.Wait()
	if fakeErrStore.calls.Load() != 6 || fakeIDsStore.calls.Load() != 6 {
		t.Fatalf("resume calls err=%d ids=%d, want 6 and 6", fakeErrStore.calls.Load(), fakeIDsStore.calls.Load())
	}
}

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
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/db"
	"github.com/jpaquay/shelfbox/internal/enrich"
)

func TestValidateStartupConfigR136BoundariesAndRedaction(t *testing.T) {
	dummyToken := "dummy-r136-bearer-value-0123456789"
	dummySess := "dummy-r136-session-secret-0123456789abcdef"
	dummyEnc := "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"

	// Mixed case with ASCII space padding passes.
	if err := validateStartupConfig(config.Config{
		AuthMode:       "  NoNe  ",
		StorageBackend: "  SqLiTe  ",
		Host:           "  127.0.0.1  ",
		Port:           " 00080 ",
		AllowedOrigins: []string{"https://app.example.invalid", "https://alt.example.invalid"},
		UnlimitedEmails: []string{
			"one@example.invalid",
			"two@example.invalid",
		},
	}); err != nil {
		t.Fatalf("valid mixed-case config failed: %v", err)
	}

	// Non-token fields reject control chars and invalid UTF-8 without leaking values.
	nonTokenSetters := []struct {
		name string
		set  func(*config.Config, string)
	}{
		{"GEMINI_API_KEY", func(c *config.Config, v string) { c.GeminiAPIKey = v }},
		{"DATA_DIR", func(c *config.Config, v string) { c.DataDir = v }},
		{"COVERS_DIR", func(c *config.Config, v string) { c.CoversDir = v }},
		{"SCANS_DIR", func(c *config.Config, v string) { c.ScansDir = v }},
		{"DB_PATH", func(c *config.Config, v string) { c.DBPath = v }},
		{"FIREBASE_API_KEY", func(c *config.Config, v string) { c.FirebaseAPIKey = v }},
		{"GEMINI_LIVE_VOICE", func(c *config.Config, v string) { c.LiveVoice = v }},
	}
	for _, f := range nonTokenSetters {
		for _, tc := range []struct {
			label string
			val   string
			want  string
		}{
			{"ctrl", dummyToken + "\x1b", "invalid control characters"},
			{"bad-utf8", dummyToken + string([]byte{0xfe}), "invalid UTF-8"},
		} {
			cfg := config.Config{AuthMode: "none", StorageBackend: "sqlite"}
			f.set(&cfg, tc.val)
			err := validateStartupConfig(cfg)
			if err == nil || !strings.Contains(err.Error(), f.name) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%s/%s: got %v, want %s + %s", f.name, tc.label, err, f.name, tc.want)
			}
			if err != nil && strings.Contains(err.Error(), dummyToken) {
				t.Errorf("%s/%s leaked value in %q", f.name, tc.label, err.Error())
			}
		}
	}

	// Port and auth/backend edge rejections with secret redaction.
	for _, tc := range []struct {
		name    string
		cfg     config.Config
		wantErr string
	}{
		{
			name:    "port fullwidth digits",
			cfg:     config.Config{AuthMode: "none", StorageBackend: "sqlite", Port: "\uff18\uff10\uff18\uff10"},
			wantErr: "expected 1-65535",
		},
		{
			name:    "port int64 overflow",
			cfg:     config.Config{AuthMode: "none", StorageBackend: "sqlite", Port: "99999999999999999999999999"},
			wantErr: "expected 1-65535",
		},
		{
			name:    "port 65536",
			cfg:     config.Config{AuthMode: "none", StorageBackend: "sqlite", Port: "65536"},
			wantErr: "expected 1-65535",
		},
		{
			name:    "invalid auth mode redacts bearer",
			cfg:     config.Config{AuthMode: "Bearer " + dummyToken, StorageBackend: "sqlite"},
			wantErr: "invalid AUTH_MODE",
		},
		{
			name:    "invalid storage backend redacts bearer",
			cfg:     config.Config{AuthMode: "none", StorageBackend: "Bearer " + dummyToken},
			wantErr: "invalid STORAGE_BACKEND",
		},
		{
			name:    "firebase sqlite mismatch",
			cfg:     config.Config{AuthMode: "firebase", StorageBackend: "sqlite", SessionSecret: dummySess, KeyEncryptionSecret: dummyEnc},
			wantErr: "requires STORAGE_BACKEND=firestore",
		},
		{
			name:    "key encryption secret control char",
			cfg:     config.Config{AuthMode: "none", StorageBackend: "sqlite", KeyEncryptionSecret: dummyEnc + "\n"},
			wantErr: "KEY_ENCRYPTION_SECRET contains invalid control characters",
		},
		{
			name:    "session secret bad utf8 none mode",
			cfg:     config.Config{AuthMode: "none", StorageBackend: "sqlite", SessionSecret: dummySess + string([]byte{0xff})},
			wantErr: "SESSION_SECRET contains invalid UTF-8",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateStartupConfig(tc.cfg)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("validateStartupConfig() = %v, want substring %q", err, tc.wantErr)
			}
			for _, secret := range []string{dummyToken, dummySess, dummyEnc} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("validateStartupConfig() leaked secret in %q", err.Error())
				}
			}
		})
	}

	// redactStartupErr handles nil error and redacts both prefix and message.
	rNil := redactStartupErr("open Bearer "+dummyToken, nil)
	if rNil == nil || strings.Contains(rNil.Error(), dummyToken) {
		t.Fatalf("redactStartupErr(nil) = %v, want redacted error", rNil)
	}
	rBoth := redactStartupErr("prefix Bearer "+dummyToken, errors.New("detail Bearer "+dummyToken))
	if rBoth == nil || strings.Contains(rBoth.Error(), dummyToken) || !strings.Contains(rBoth.Error(), "prefix") || !strings.Contains(rBoth.Error(), "detail") {
		t.Fatalf("redactStartupErr(both) = %v, want redacted prefix+detail", rBoth)
	}
}

func TestNewHTTPServerAndServeWithShutdownR136EdgesAndRace(t *testing.T) {
	// newHTTPServer defaults on nil ctx/handler and invalid host/port inputs.
	srvDef := newHTTPServer(nil, config.Config{Host: "bad\thost", Port: "\uff18\uff10"}, nil)
	if srvDef.Addr != net.JoinHostPort(config.DefaultHost, config.DefaultPort) {
		t.Fatalf("default Addr = %q, want %s", srvDef.Addr, net.JoinHostPort(config.DefaultHost, config.DefaultPort))
	}
	if srvDef.Handler == nil || srvDef.BaseContext == nil || srvDef.BaseContext(nil) == nil {
		t.Fatal("newHTTPServer left Handler or BaseContext nil")
	}

	// IPv6 host with brackets normalizes cleanly.
	srvV6 := newHTTPServer(context.Background(), config.Config{Host: " [::1] ", Port: "08443"}, nil)
	if srvV6.Addr != "[::1]:8443" {
		t.Fatalf("IPv6 Addr = %q, want [::1]:8443", srvV6.Addr)
	}

	// serveWithShutdown nil server closes non-nil listener; nil listener errors cleanly.
	ln1, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	if err := serveWithShutdown(context.Background(), nil, ln1, time.Second); err == nil {
		t.Fatal("serveWithShutdown(nil srv) succeeded, want error")
	}
	if err := serveWithShutdown(context.Background(), &http.Server{}, nil, time.Second); err == nil {
		t.Fatal("serveWithShutdown(nil ln) succeeded, want error")
	}

	// Pre-cancelled context closes listener and returns nil without serving.
	ln2, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	preCtx, preCancel := context.WithCancel(context.Background())
	preCancel()
	if err := serveWithShutdown(preCtx, &http.Server{}, ln2, 0); err != nil {
		t.Fatalf("serveWithShutdown(cancelled) = %v, want nil", err)
	}

	// External listener close with nil ctx returns "http server failed:".
	ln3, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	go func() {
		time.Sleep(25 * time.Millisecond)
		_ = ln3.Close()
	}()
	if err := serveWithShutdown(nil, &http.Server{Handler: http.NewServeMux()}, ln3, 0); err == nil || !strings.Contains(err.Error(), "http server failed:") {
		t.Fatalf("serveWithShutdown(closed ln) = %v, want http server failed error", err)
	}

	// Graceful drain completes an in-flight request before returning nil.
	ln4, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	drainSrv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			close(started)
			<-release
			_, _ = w.Write([]byte("ok"))
		}),
	}
	drainCtx, drainCancel := context.WithCancel(context.Background())
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- serveWithShutdown(drainCtx, drainSrv, ln4, 2*time.Second)
	}()
	clientDone := make(chan error, 1)
	go func() {
		resp, rErr := http.Get("http://" + ln4.Addr().String())
		if rErr != nil {
			clientDone <- rErr
			return
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		clientDone <- nil
	}()
	<-started
	drainCancel()
	time.Sleep(25 * time.Millisecond)
	close(release)
	if err := <-clientDone; err != nil {
		t.Fatalf("in-flight client failed: %v", err)
	}
	if err := <-doneCh; err != nil {
		t.Fatalf("serveWithShutdown(graceful drain) = %v, want nil", err)
	}

	// Stuck handler exceeding timeout force-closes and returns shutdown error.
	ln5, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	stuckStarted := make(chan struct{})
	stuckRelease := make(chan struct{})
	defer close(stuckRelease)
	stuckSrv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			close(stuckStarted)
			<-stuckRelease
			_, _ = w.Write([]byte("late"))
		}),
	}
	stuckCtx, stuckCancel := context.WithCancel(context.Background())
	stuckDone := make(chan error, 1)
	go func() {
		stuckDone <- serveWithShutdown(stuckCtx, stuckSrv, ln5, 40*time.Millisecond)
	}()
	go func() {
		resp, rErr := http.Get("http://" + ln5.Addr().String())
		if rErr == nil {
			_ = resp.Body.Close()
		}
	}()
	<-stuckStarted
	stuckCancel()
	if err := <-stuckDone; err == nil || !strings.Contains(err.Error(), "http server shutdown error:") {
		t.Fatalf("serveWithShutdown(stuck timeout) = %v, want shutdown error", err)
	}

	// Concurrent serveWithShutdown lifecycles under -race.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ln, lErr := net.Listen("tcp", "127.0.0.1:0")
			if lErr != nil {
				t.Errorf("concurrent Listen: %v", lErr)
				return
			}
			c, cCancel := context.WithCancel(context.Background())
			time.AfterFunc(20*time.Millisecond, cCancel)
			if sErr := serveWithShutdown(c, newHTTPServer(c, config.Config{Host: "127.0.0.1", Port: "8080"}, nil), ln, time.Second); sErr != nil {
				t.Errorf("concurrent serveWithShutdown: %v", sErr)
			}
		}()
	}
	wg.Wait()
}

func TestRunAndResumePendingEnrichmentR136OfflinePathsAndRace(t *testing.T) {
	base := t.TempDir()
	coversDir := filepath.Join(base, "covers")
	scansDir := filepath.Join(base, "scans")

	// run(nil, badCfg) fails with startup config error.
	if err := run(nil, config.Config{StorageBackend: "invalid-r136"}); err == nil || !strings.Contains(err.Error(), "startup config error:") {
		t.Fatalf("run(nil, bad backend) = %v, want startup config error", err)
	}

	// DBPath pointing to a directory fails with open sqlite db error.
	dirDB := filepath.Join(base, "dir-db")
	if err := os.MkdirAll(dirDB, 0o750); err != nil {
		t.Fatalf("MkdirAll dirDB: %v", err)
	}
	if err := run(context.Background(), config.Config{
		StorageBackend: "sqlite",
		AuthMode:       "none",
		DataDir:        base,
		CoversDir:      coversDir,
		ScansDir:       scansDir,
		DBPath:         dirDB,
	}); err == nil || !strings.Contains(err.Error(), "open sqlite db:") {
		t.Fatalf("run(dir db) = %v, want open sqlite db error", err)
	}

	// Invalid GCS bucket fails with open gcs blob store error.
	if err := run(context.Background(), config.Config{
		StorageBackend: "sqlite",
		AuthMode:       "none",
		DataDir:        base,
		CoversDir:      coversDir,
		ScansDir:       scansDir,
		DBPath:         filepath.Join(base, "r136-gcs.db"),
		GCSBucket:      "bad..bucket",
	}); err == nil || !strings.Contains(err.Error(), "open gcs blob store:") {
		t.Fatalf("run(bad gcs bucket) = %v, want open gcs blob store error", err)
	}

	// Invalid AI backend fails with AI backend config error.
	if err := run(context.Background(), config.Config{
		StorageBackend: "sqlite",
		AuthMode:       "none",
		DataDir:        base,
		CoversDir:      coversDir,
		ScansDir:       scansDir,
		DBPath:         filepath.Join(base, "r136-ai.db"),
		AIBackend:      "unsupported-r136-backend",
	}); err == nil || !strings.Contains(err.Error(), "AI backend config error:") {
		t.Fatalf("run(bad AI backend) = %v, want AI backend config error", err)
	}

	// Vertex AI backend without project ID fails with AI backend config error.
	if err := run(context.Background(), config.Config{
		StorageBackend: "sqlite",
		AuthMode:       "none",
		DataDir:        base,
		CoversDir:      coversDir,
		ScansDir:       scansDir,
		DBPath:         filepath.Join(base, "r136-vertex.db"),
		AIBackend:      "vertex",
	}); err == nil || !strings.Contains(err.Error(), "AI backend config error:") {
		t.Fatalf("run(vertex no project) = %v, want AI backend config error", err)
	}

	// Pre-cancelled ctx aborts SQLite startup cleanly with context.Canceled.
	preCtx, preCancel := context.WithCancel(context.Background())
	preCancel()
	if err := run(preCtx, config.Config{
		StorageBackend: "sqlite",
		AuthMode:       "none",
		Host:           "127.0.0.1",
		Port:           "18080",
		DataDir:        base,
		CoversDir:      coversDir,
		ScansDir:       scansDir,
		DBPath:         filepath.Join(base, "r136-ok.db"),
	}); err == nil || !strings.Contains(err.Error(), "open sqlite db:") || !strings.Contains(err.Error(), context.Canceled.Error()) {
		t.Fatalf("run(pre-cancelled sqlite) = %v, want open sqlite db: context canceled", err)
	}

	// Concurrent resumePendingEnrichment sharing a WaitGroup under -race.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store, err := db.Open(ctx, filepath.Join(base, "r136-resume.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()
	enricher := enrich.NewService(store, coversDir, "", "", nil)
	enricher.Start(ctx)
	defer enricher.Stop()

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		if i%2 == 0 {
			resumePendingEnrichment(ctx, &wg, store, enricher, 10)
		} else {
			resumePendingEnrichment(nil, &wg, store, enricher, 10)
		}
	}
	wg.Wait()
}

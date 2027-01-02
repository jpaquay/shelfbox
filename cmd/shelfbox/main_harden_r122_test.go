package main

import (
	"context"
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

func TestValidateStartupConfigR122WhitespaceAndBoundaries(t *testing.T) {
	badUTF8 := string([]byte{0xff, 0xfe, 'x'})

	cases := []struct {
		name    string
		cfg     config.Config
		wantErr string
	}{
		{
			name:    "ai backend trailing nbsp rejected",
			cfg:     config.Config{AuthMode: "none", StorageBackend: "sqlite", AIBackend: "vertex\u00a0"},
			wantErr: "AI_BACKEND contains invalid whitespace",
		},
		{
			name:    "ai backend leading em space rejected",
			cfg:     config.Config{AuthMode: "none", StorageBackend: "sqlite", AIBackend: "\u2003auto"},
			wantErr: "AI_BACKEND contains invalid whitespace",
		},
		{
			name:    "ai backend interior unicode space rejected",
			cfg:     config.Config{AuthMode: "none", StorageBackend: "sqlite", AIBackend: "gem\u00a0ini"},
			wantErr: "AI_BACKEND contains invalid whitespace",
		},
		{
			name:    "ai backend outer ascii spaces accepted",
			cfg:     config.Config{AuthMode: "none", StorageBackend: "sqlite", AIBackend: "  auto  "},
			wantErr: "",
		},
		{
			name:    "port min boundary accepted",
			cfg:     config.Config{AuthMode: "none", StorageBackend: "sqlite", Port: "1"},
			wantErr: "",
		},
		{
			name:    "port max boundary accepted",
			cfg:     config.Config{AuthMode: "none", StorageBackend: "sqlite", Port: "65535"},
			wantErr: "",
		},
		{
			name:    "port leading zeros in range accepted",
			cfg:     config.Config{AuthMode: "none", StorageBackend: "sqlite", Port: "00001"},
			wantErr: "",
		},
		{
			name:    "port plus prefix rejected",
			cfg:     config.Config{AuthMode: "none", StorageBackend: "sqlite", Port: "+8080"},
			wantErr: "expected 1-65535",
		},
		{
			name:    "port alpha suffix rejected",
			cfg:     config.Config{AuthMode: "none", StorageBackend: "sqlite", Port: "8080a"},
			wantErr: "expected 1-65535",
		},
		{
			name:    "port non-ascii digits rejected",
			cfg:     config.Config{AuthMode: "none", StorageBackend: "sqlite", Port: "\u0668\u0660"},
			wantErr: "expected 1-65535",
		},
		{
			name:    "port nbsp prefix rejected",
			cfg:     config.Config{AuthMode: "none", StorageBackend: "sqlite", Port: "\u00a08080"},
			wantErr: "expected 1-65535",
		},
		{
			name:    "auth mode interior space rejected",
			cfg:     config.Config{AuthMode: "no ne", StorageBackend: "sqlite"},
			wantErr: "invalid AUTH_MODE",
		},
		{
			name:    "storage backend interior space rejected",
			cfg:     config.Config{AuthMode: "none", StorageBackend: "sql ite"},
			wantErr: "invalid STORAGE_BACKEND",
		},
		{
			name:    "later allowed origin with interior space rejected",
			cfg:     config.Config{AuthMode: "none", StorageBackend: "sqlite", AllowedOrigins: []string{"https://app.example.com", "https://bad.example.com extra"}},
			wantErr: "ALLOWED_ORIGINS contains invalid whitespace",
		},
		{
			name:    "later unlimited email with invalid utf8 rejected",
			cfg:     config.Config{AuthMode: "none", StorageBackend: "sqlite", UnlimitedEmails: []string{"reader@example.com", badUTF8}},
			wantErr: "UNLIMITED_EMAILS contains invalid UTF-8",
		},
		{
			name:    "gcs bucket with interior space rejected",
			cfg:     config.Config{AuthMode: "none", StorageBackend: "sqlite", GCSBucket: "bucket name"},
			wantErr: "GCS_BUCKET contains invalid whitespace",
		},
		{
			name:    "firestore database id invalid utf8 rejected",
			cfg:     config.Config{AuthMode: "none", StorageBackend: "sqlite", FirestoreDatabaseID: badUTF8},
			wantErr: "FIRESTORE_DATABASE_ID contains invalid UTF-8",
		},
		{
			name:    "firebase auth domain control char rejected",
			cfg:     config.Config{AuthMode: "none", StorageBackend: "sqlite", FirebaseAuthDomain: "auth.example.com\x0b"},
			wantErr: "FIREBASE_AUTH_DOMAIN contains invalid control characters",
		},
		{
			name:    "live voice invalid utf8 rejected",
			cfg:     config.Config{AuthMode: "none", StorageBackend: "sqlite", LiveVoice: badUTF8},
			wantErr: "GEMINI_LIVE_VOICE contains invalid UTF-8",
		},
		{
			name:    "covers dir control char rejected",
			cfg:     config.Config{AuthMode: "none", StorageBackend: "sqlite", CoversDir: "/tmp/covers\x07"},
			wantErr: "COVERS_DIR contains invalid control characters",
		},
		{
			name:    "scans dir invalid utf8 rejected",
			cfg:     config.Config{AuthMode: "none", StorageBackend: "sqlite", ScansDir: badUTF8},
			wantErr: "SCANS_DIR contains invalid UTF-8",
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

func TestServeWithShutdownR122Edges(t *testing.T) {
	// Pre-cancelled context closes listener and returns nil immediately.
	preCtx, preCancel := context.WithCancel(context.Background())
	preCancel()
	lnPre, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	if err := serveWithShutdown(preCtx, newHTTPServer(nil, config.Config{}, nil), lnPre, 0); err != nil {
		t.Fatalf("serveWithShutdown(pre-cancelled) = %v, want nil", err)
	}

	// Already-closed listener returns http server failed error.
	lnClosed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	_ = lnClosed.Close()
	if err := serveWithShutdown(context.Background(), newHTTPServer(nil, config.Config{}, nil), lnClosed, -time.Second); err == nil || !strings.Contains(err.Error(), "http server failed") {
		t.Fatalf("serveWithShutdown(closed listener) = %v, want http server failed", err)
	}

	// Handler blocking past shutdownTimeout forces server close and returns shutdown error.
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })

	mux := http.NewServeMux()
	mux.HandleFunc("/block", func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		_, _ = io.WriteString(w, "done")
	})
	lnBlock, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := newHTTPServer(context.Background(), config.Config{Host: "127.0.0.1", Port: "8080"}, mux)

	serveErrCh := make(chan error, 1)
	go func() {
		serveErrCh <- serveWithShutdown(ctx, srv, lnBlock, 40*time.Millisecond)
	}()

	reqDone := make(chan struct{})
	go func() {
		defer close(reqDone)
		client := &http.Client{Timeout: 2 * time.Second}
		resp, gErr := client.Get("http://" + lnBlock.Addr().String() + "/block")
		if gErr == nil {
			_ = resp.Body.Close()
		}
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for blocking request")
	}

	cancel()
	select {
	case sErr := <-serveErrCh:
		if sErr == nil || !strings.Contains(sErr.Error(), "http server shutdown error") {
			t.Fatalf("serveWithShutdown(timeout) = %v, want http server shutdown error", sErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("serveWithShutdown(timeout) hung")
	}
	releaseOnce.Do(func() { close(release) })
	<-reqDone
}

func TestRunR122OfflineSQLiteAndFailurePaths(t *testing.T) {
	baseDir := t.TempDir()

	// Pick an unused loopback port, close it immediately, and verify cancelled ctx unwinds cleanly at db.Open.
	probeLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	_, portStr, err := net.SplitHostPort(probeLn.Addr().String())
	if err != nil {
		_ = probeLn.Close()
		t.Fatalf("SplitHostPort: %v", err)
	}
	_ = probeLn.Close()

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	cfgOK := config.Config{
		Host:      "127.0.0.1",
		Port:      portStr,
		DataDir:   baseDir,
		CoversDir: filepath.Join(baseDir, "covers"),
		ScansDir:  filepath.Join(baseDir, "scans"),
		DBPath:    filepath.Join(baseDir, "r122.db"),
	}
	if err := run(cancelled, cfgOK); err == nil || !strings.Contains(err.Error(), "open sqlite db: context canceled") {
		t.Fatalf("run(cancelled sqlite) = %v, want open sqlite db: context canceled", err)
	}

	// CoversDir pointing to a regular file fails cleanly.
	coversFile := filepath.Join(t.TempDir(), "covers-file")
	if err := os.WriteFile(coversFile, []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := run(context.Background(), config.Config{
		StorageBackend: "sqlite",
		AuthMode:       "none",
		Host:           "127.0.0.1",
		Port:           portStr,
		DataDir:        t.TempDir(),
		CoversDir:      coversFile,
		ScansDir:       filepath.Join(t.TempDir(), "scans"),
		DBPath:         filepath.Join(t.TempDir(), "r122.db"),
	}); err == nil || !strings.Contains(err.Error(), "create covers dir") {
		t.Fatalf("run(covers file) = %v, want create covers dir error", err)
	}

	// ScansDir pointing to a regular file fails cleanly.
	scansFile := filepath.Join(t.TempDir(), "scans-file")
	if err := os.WriteFile(scansFile, []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := run(context.Background(), config.Config{
		StorageBackend: "sqlite",
		AuthMode:       "none",
		Host:           "127.0.0.1",
		Port:           portStr,
		DataDir:        t.TempDir(),
		CoversDir:      filepath.Join(t.TempDir(), "covers"),
		ScansDir:       scansFile,
		DBPath:         filepath.Join(t.TempDir(), "r122.db"),
	}); err == nil || !strings.Contains(err.Error(), "create scans dir") {
		t.Fatalf("run(scans file) = %v, want create scans dir error", err)
	}

	// DBPath pointing to a directory fails cleanly.
	dbDir := filepath.Join(t.TempDir(), "db-as-dir")
	if err := os.MkdirAll(dbDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := run(context.Background(), config.Config{
		StorageBackend: "sqlite",
		AuthMode:       "none",
		Host:           "127.0.0.1",
		Port:           portStr,
		DataDir:        t.TempDir(),
		CoversDir:      filepath.Join(t.TempDir(), "covers"),
		ScansDir:       filepath.Join(t.TempDir(), "scans"),
		DBPath:         dbDir,
	}); err == nil || !strings.Contains(err.Error(), "open sqlite db") {
		t.Fatalf("run(db dir) = %v, want open sqlite db error", err)
	}
}

func TestResumePendingEnrichmentR122RealSQLiteRace(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	store, err := db.Open(ctx, filepath.Join(dir, "resume-r122.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	enricher := enrich.NewService(store, filepath.Join(dir, "covers"), "", "", nil)
	enricher.Start(ctx)
	defer enricher.Stop()

	var resumeWG sync.WaitGroup
	var callers sync.WaitGroup
	for i := 0; i < 6; i++ {
		callers.Add(1)
		go func(idx int) {
			defer callers.Done()
			limit := 10
			if idx%3 == 0 {
				limit = 0
			}
			resumePendingEnrichment(ctx, &resumeWG, store, enricher, limit)
			resumePendingEnrichment(nil, &resumeWG, nil, enricher, 5)
		}(i)
	}
	callers.Wait()
	resumeWG.Wait()
}

package main

import (
	"context"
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

func TestValidateStartupConfigR131TokenFieldsSlicesAndBoundaries(t *testing.T) {
	dummyEnc := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	dummySess := "dummy-r131-session-secret-0123456789abcdef"
	dummyPortSecret := "dummy-r131-port-secret-value-0123456789"
	dummyAISecret := "dummy-r131-ai-backend-secret-0123456789"

	// All 9 token fields reject control char, invalid UTF-8, NBSP, and internal ASCII space.
	tokenSetters := []struct {
		name string
		set  func(*config.Config, string)
	}{
		{"GCS_BUCKET", func(c *config.Config, v string) { c.GCSBucket = v }},
		{"FIRESTORE_PROJECT_ID", func(c *config.Config, v string) { c.FirestoreProjectID = v }},
		{"FIRESTORE_DATABASE_ID", func(c *config.Config, v string) { c.FirestoreDatabaseID = v }},
		{"FIREBASE_PROJECT_ID", func(c *config.Config, v string) { c.FirebaseProjectID = v }},
		{"VERTEX_PROJECT_ID", func(c *config.Config, v string) { c.VertexProjectID = v }},
		{"VERTEX_LOCATION", func(c *config.Config, v string) { c.VertexLocation = v }},
		{"FIREBASE_AUTH_DOMAIN", func(c *config.Config, v string) { c.FirebaseAuthDomain = v }},
		{"FIREBASE_APP_ID", func(c *config.Config, v string) { c.FirebaseAppID = v }},
		{"PUBLIC_BASE_URL", func(c *config.Config, v string) { c.PublicBaseURL = v }},
	}
	for _, field := range tokenSetters {
		for _, tc := range []struct {
			label   string
			val     string
			wantErr string
		}{
			{"ctrl", "val\r\nx", "invalid control characters"},
			{"bad-utf8", "val" + string([]byte{0xff}), "invalid UTF-8"},
			{"nbsp", "\u00a0val", "invalid whitespace"},
			{"inner-space", "val part", "invalid whitespace"},
		} {
			cfg := config.Config{AuthMode: "none", StorageBackend: "sqlite"}
			field.set(&cfg, tc.val)
			err := validateStartupConfig(cfg)
			if err == nil || !strings.Contains(err.Error(), field.name) || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("%s/%s: got %v, want %s + %s", field.name, tc.label, err, field.name, tc.wantErr)
			}
		}
	}

	// Slice fields reject invalid entries even after a valid first entry.
	for _, tc := range []struct {
		name    string
		cfg     config.Config
		wantErr string
	}{
		{
			name:    "allowed origins second entry space",
			cfg:     config.Config{AuthMode: "none", StorageBackend: "sqlite", AllowedOrigins: []string{"https://example.invalid", "bad origin"}},
			wantErr: "ALLOWED_ORIGINS contains invalid whitespace",
		},
		{
			name:    "unlimited emails second entry ctrl",
			cfg:     config.Config{AuthMode: "none", StorageBackend: "sqlite", UnlimitedEmails: []string{"user@example.invalid", "bad\x00@example.invalid"}},
			wantErr: "UNLIMITED_EMAILS contains invalid control characters",
		},
		{
			name:    "ai backend bad utf8",
			cfg:     config.Config{AuthMode: "none", StorageBackend: "sqlite", AIBackend: "gemini" + string([]byte{0xfe})},
			wantErr: "AI_BACKEND contains invalid UTF-8",
		},
		{
			name:    "ai backend nbsp",
			cfg:     config.Config{AuthMode: "none", StorageBackend: "sqlite", AIBackend: "\u00a0vertex"},
			wantErr: "AI_BACKEND contains invalid whitespace",
		},
		{
			name:    "ai backend inner space",
			cfg:     config.Config{AuthMode: "none", StorageBackend: "sqlite", AIBackend: "vertex gemini"},
			wantErr: "AI_BACKEND contains invalid whitespace",
		},
		{
			name:    "ai backend control char redacted",
			cfg:     config.Config{AuthMode: "none", StorageBackend: "sqlite", AIBackend: "Bearer " + dummyAISecret + "\n"},
			wantErr: "contains control characters",
		},
		{
			name:    "port zero rejected",
			cfg:     config.Config{AuthMode: "none", StorageBackend: "sqlite", Port: "0"},
			wantErr: "expected 1-65535",
		},
		{
			name:    "port plus sign rejected",
			cfg:     config.Config{AuthMode: "none", StorageBackend: "sqlite", Port: "+8080"},
			wantErr: "expected 1-65535",
		},
		{
			name:    "port negative rejected",
			cfg:     config.Config{AuthMode: "none", StorageBackend: "sqlite", Port: "-1"},
			wantErr: "expected 1-65535",
		},
		{
			name:    "port bearer secret redacted",
			cfg:     config.Config{AuthMode: "none", StorageBackend: "sqlite", Port: "Bearer " + dummyPortSecret},
			wantErr: "expected 1-65535",
		},
		{
			name: "firebase session secret control char rejected without leak",
			cfg: config.Config{
				AuthMode:            "firebase",
				StorageBackend:      "firestore",
				SessionSecret:       dummySess + "\x00",
				KeyEncryptionSecret: dummyEnc,
			},
			wantErr: "SESSION_SECRET must be at least 32 bytes in firebase auth mode",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateStartupConfig(tc.cfg)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("validateStartupConfig() = %v, want substring %q", err, tc.wantErr)
			}
			for _, secret := range []string{dummyPortSecret, dummyAISecret, dummySess} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("validateStartupConfig() leaked secret %q in %q", secret, err.Error())
				}
			}
		})
	}

	// Valid boundary configs pass.
	for _, port := range []string{"1", "00001", "65535", " 65535 "} {
		if err := validateStartupConfig(config.Config{
			AuthMode:       "none",
			StorageBackend: "sqlite",
			Port:           port,
			AIBackend:      "  vertex  ",
		}); err != nil {
			t.Fatalf("validateStartupConfig(port=%q) = %v, want nil", port, err)
		}
	}
	if err := validateStartupConfig(config.Config{
		AuthMode:            "  firebase  ",
		StorageBackend:      "  firestore  ",
		SessionSecret:       dummySess,
		KeyEncryptionSecret: dummyEnc,
	}); err != nil {
		t.Fatalf("validateStartupConfig(valid firebase+firestore) = %v, want nil", err)
	}
}

func TestRunR131OfflineDirDBBackendAndFirebasePaths(t *testing.T) {
	base := t.TempDir()
	blocker := filepath.Join(base, "file-blocker")
	if err := os.WriteFile(blocker, []byte("not-a-dir"), 0o600); err != nil {
		t.Fatalf("WriteFile blocker: %v", err)
	}
	dirBlocker := filepath.Join(base, "dir-blocker")
	if err := os.MkdirAll(dirBlocker, 0o750); err != nil {
		t.Fatalf("MkdirAll dirBlocker: %v", err)
	}

	// CoversDir is a regular file.
	if err := run(context.Background(), config.Config{
		StorageBackend: "sqlite",
		AuthMode:       "none",
		DataDir:        base,
		CoversDir:      blocker,
		ScansDir:       filepath.Join(base, "scans"),
		DBPath:         filepath.Join(base, "r131-1.db"),
	}); err == nil || !strings.Contains(err.Error(), "create covers dir:") {
		t.Fatalf("run(covers file blocker) = %v, want create covers dir error", err)
	}

	// ScansDir is a regular file.
	if err := run(context.Background(), config.Config{
		StorageBackend: "sqlite",
		AuthMode:       "none",
		DataDir:        base,
		CoversDir:      filepath.Join(base, "covers"),
		ScansDir:       blocker,
		DBPath:         filepath.Join(base, "r131-2.db"),
	}); err == nil || !strings.Contains(err.Error(), "create scans dir:") {
		t.Fatalf("run(scans file blocker) = %v, want create scans dir error", err)
	}

	// DBPath is a directory.
	if err := run(context.Background(), config.Config{
		StorageBackend: "sqlite",
		AuthMode:       "none",
		DataDir:        base,
		CoversDir:      filepath.Join(base, "covers"),
		ScansDir:       filepath.Join(base, "scans"),
		DBPath:         dirBlocker,
	}); err == nil || !strings.Contains(err.Error(), "open sqlite db:") {
		t.Fatalf("run(db dir blocker) = %v, want open sqlite db error", err)
	}

	// Invalid AIBackend fails cleanly at AI backend config error.
	if err := run(context.Background(), config.Config{
		StorageBackend: "sqlite",
		AuthMode:       "none",
		DataDir:        base,
		CoversDir:      filepath.Join(base, "covers"),
		ScansDir:       filepath.Join(base, "scans"),
		DBPath:         filepath.Join(base, "r131-ai.db"),
		AIBackend:      "unsupported-r131",
	}); err == nil || !strings.Contains(err.Error(), "AI backend config error:") {
		t.Fatalf("run(invalid AI backend) = %v, want AI backend config error", err)
	}

	// Valid firebase+firestore config with pre-cancelled ctx exits offline at open firestore.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := run(cancelled, config.Config{
		StorageBackend:      "firestore",
		AuthMode:            "firebase",
		FirestoreProjectID:  "dummy-r131-project",
		FirestoreDatabaseID: "dummy-r131-db",
		SessionSecret:       "dummy-r131-session-secret-0123456789abcdef",
		KeyEncryptionSecret: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	}); err == nil || !strings.Contains(err.Error(), "open firestore:") {
		t.Fatalf("run(firebase+firestore cancelled) = %v, want open firestore error", err)
	}

	// Gemini backend (non-Vertex) with generic dummy key on busy loopback port exercises LIFO teardown cleanly.
	busyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	defer busyLn.Close()
	_, busyPort, err := net.SplitHostPort(busyLn.Addr().String())
	if err != nil {
		t.Fatalf("SplitHostPort: %v", err)
	}
	dummyGeminiKey := "dummy-r131-gemini-key-0123456789abcdef"
	err = run(context.Background(), config.Config{
		StorageBackend: "sqlite",
		AuthMode:       "none",
		Host:           "127.0.0.1",
		Port:           busyPort,
		DataDir:        base,
		CoversDir:      filepath.Join(base, "covers"),
		ScansDir:       filepath.Join(base, "scans"),
		DBPath:         filepath.Join(base, "r131-gemini.db"),
		AIBackend:      "gemini",
		GeminiAPIKey:   dummyGeminiKey,
	})
	if err == nil || !strings.Contains(err.Error(), "listen 127.0.0.1:"+busyPort) {
		t.Fatalf("run(gemini busy port) = %v, want listen error", err)
	}
	if strings.Contains(err.Error(), dummyGeminiKey) {
		t.Fatalf("run(gemini busy port) leaked key in %q", err.Error())
	}
}

func TestServeWithShutdownR131NilCtxAndTimeoutForceClose(t *testing.T) {
	// nil ctx with already-closed listener returns http server failed error.
	lnClosed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	_ = lnClosed.Close()
	if err := serveWithShutdown(nil, newHTTPServer(nil, config.Config{}, nil), lnClosed, time.Second); err == nil || !strings.Contains(err.Error(), "http server failed:") {
		t.Fatalf("serveWithShutdown(nil ctx, closed ln) = %v, want http server failed", err)
	}

	// Active request exceeding shutdownTimeout triggers forced srv.Close() and shutdown error.
	lnSlow, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen slow: %v", err)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	srv := newHTTPServer(context.Background(), config.Config{Host: "127.0.0.1", Port: "8080"}, mux)

	errCh := make(chan error, 1)
	go func() {
		errCh <- serveWithShutdown(ctx, srv, lnSlow, 30*time.Millisecond)
	}()

	reqDone := make(chan struct{})
	go func() {
		defer close(reqDone)
		resp, gErr := http.Get("http://" + lnSlow.Addr().String() + "/slow")
		if gErr == nil {
			_ = resp.Body.Close()
		}
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		close(release)
		cancel()
		t.Fatal("timed out waiting for /slow handler")
	}
	cancel()

	select {
	case sErr := <-errCh:
		if sErr == nil || !strings.Contains(sErr.Error(), "http server shutdown error:") {
			t.Fatalf("serveWithShutdown(timeout) = %v, want http server shutdown error", sErr)
		}
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("serveWithShutdown(timeout) hung")
	}
	close(release)
	select {
	case <-reqDone:
	case <-time.After(2 * time.Second):
		t.Fatal("client request goroutine hung after forced close")
	}
}

func TestResumePendingEnrichmentR131GuardsAndConcurrentRace(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	store, err := db.Open(ctx, filepath.Join(dir, "r131-resume.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	enricher := enrich.NewService(store, filepath.Join(dir, "covers"), "", "", nil)
	enricher.Start(ctx)
	defer enricher.Stop()

	// Guard no-op paths.
	resumePendingEnrichment(nil, nil, nil, enricher, 10)
	resumePendingEnrichment(ctx, nil, store, nil, 10)
	resumePendingEnrichment(ctx, nil, store, enricher, 0)
	resumePendingEnrichment(ctx, nil, store, enricher, -5)

	// Closed store with nil ctx triggers ListItemsNeedingEnrichment error branch safely.
	closedStore, err := db.Open(ctx, filepath.Join(dir, "r131-closed.db"))
	if err != nil {
		t.Fatalf("db.Open closed: %v", err)
	}
	if err := closedStore.Close(); err != nil {
		t.Fatalf("closedStore.Close: %v", err)
	}
	preCancelled, preCancel := context.WithCancel(context.Background())
	preCancel()
	resumePendingEnrichment(preCancelled, nil, store, enricher, 5)
	var wg sync.WaitGroup
	resumePendingEnrichment(nil, &wg, closedStore, enricher, 5)
	wg.Wait()
	_ = store.Close()

	// Concurrent read-only startup helpers under -race.
	var raceWG sync.WaitGroup
	for g := 0; g < 8; g++ {
		raceWG.Add(1)
		go func(id int) {
			defer raceWG.Done()
			for i := 0; i < 40; i++ {
				cfg := config.Config{
					AuthMode:       "none",
					StorageBackend: "sqlite",
					Host:           "127.0.0.1",
					Port:           "65535",
					AIBackend:      "vertex",
				}
				_ = validateStartupConfig(cfg)
				_ = newHTTPServer(ctx, cfg, nil)
				_ = redactStartupErr("open Bearer dummy-r131-race-token-0123456789", nil)
			}
		}(g)
	}
	raceWG.Wait()
}

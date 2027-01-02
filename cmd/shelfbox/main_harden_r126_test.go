package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/db"
	"github.com/jpaquay/shelfbox/internal/enrich"
)

func TestValidateStartupConfigR126SecretRedactionAndEdges(t *testing.T) {
	dummySecret := "dummy-r126-secret-value-0123456789abcdef"

	cases := []struct {
		name      string
		cfg       config.Config
		wantErr   string
		noContain string
	}{
		{
			name:      "gemini key control char does not leak value",
			cfg:       config.Config{AuthMode: "none", StorageBackend: "sqlite", GeminiAPIKey: dummySecret + "\r\n"},
			wantErr:   "GEMINI_API_KEY contains invalid control characters",
			noContain: dummySecret,
		},
		{
			name:      "session secret invalid utf8 does not leak value",
			cfg:       config.Config{AuthMode: "none", StorageBackend: "sqlite", SessionSecret: dummySecret + string([]byte{0xff})},
			wantErr:   "SESSION_SECRET contains invalid UTF-8",
			noContain: dummySecret,
		},
		{
			name:      "key encryption secret control char does not leak value",
			cfg:       config.Config{AuthMode: "none", StorageBackend: "sqlite", KeyEncryptionSecret: dummySecret + "\x00"},
			wantErr:   "KEY_ENCRYPTION_SECRET contains invalid control characters",
			noContain: dummySecret,
		},
		{
			name:      "firebase api key invalid utf8 does not leak value",
			cfg:       config.Config{AuthMode: "none", StorageBackend: "sqlite", FirebaseAPIKey: dummySecret + string([]byte{0xfe})},
			wantErr:   "FIREBASE_API_KEY contains invalid UTF-8",
			noContain: dummySecret,
		},
		{
			name:    "firebase with sqlite rejected even with outer ascii spaces and uppercase",
			cfg:     config.Config{AuthMode: "  FIREBASE  ", StorageBackend: "  SQLITE  "},
			wantErr: "AUTH_MODE=firebase requires STORAGE_BACKEND=firestore",
		},
		{
			name:    "auth mode nbsp only rejected",
			cfg:     config.Config{AuthMode: "\u00a0", StorageBackend: "sqlite"},
			wantErr: "AUTH_MODE contains invalid whitespace",
		},
		{
			name:    "storage backend em space only rejected",
			cfg:     config.Config{AuthMode: "none", StorageBackend: "\u2003"},
			wantErr: "STORAGE_BACKEND contains invalid whitespace",
		},
		{
			name:    "port ascii spaces only rejected",
			cfg:     config.Config{AuthMode: "none", StorageBackend: "sqlite", Port: "   "},
			wantErr: "expected 1-65535",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateStartupConfig(tc.cfg)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("validateStartupConfig() = %v, want substring %q", err, tc.wantErr)
			}
			if tc.noContain != "" && strings.Contains(err.Error(), tc.noContain) {
				t.Fatalf("validateStartupConfig() leaked secret %q in %q", tc.noContain, err.Error())
			}
		})
	}

	// newHTTPServer host/port normalization edges.
	if srv := newHTTPServer(nil, config.Config{Host: "   ", Port: "00080"}, nil); srv.Addr != net.JoinHostPort(config.DefaultHost, "80") {
		t.Fatalf("newHTTPServer(spaces, 00080).Addr = %q, want %q", srv.Addr, net.JoinHostPort(config.DefaultHost, "80"))
	}
	if srv := newHTTPServer(nil, config.Config{Host: "[::1]", Port: " 8080 "}, nil); srv.Addr != "[::1]:8080" {
		t.Fatalf("newHTTPServer([::1], ' 8080 ').Addr = %q, want [::1]:8080", srv.Addr)
	}
	if srv := newHTTPServer(nil, config.Config{Host: " 127.0.0.1 ", Port: "65536"}, nil); srv.Addr != net.JoinHostPort("127.0.0.1", config.DefaultPort) {
		t.Fatalf("newHTTPServer(overflow port).Addr = %q, want %q", srv.Addr, net.JoinHostPort("127.0.0.1", config.DefaultPort))
	}
}

func TestRunR126OfflineGCSFirestoreAndBusyPortPaths(t *testing.T) {
	// Invalid GCS bucket name fails offline immediately before creating a GCS client.
	baseDir := t.TempDir()
	if err := run(context.Background(), config.Config{
		StorageBackend: "sqlite",
		AuthMode:       "none",
		Host:           "127.0.0.1",
		Port:           "8080",
		DataDir:        baseDir,
		CoversDir:      filepath.Join(baseDir, "covers"),
		ScansDir:       filepath.Join(baseDir, "scans"),
		DBPath:         filepath.Join(baseDir, "r126-gcs.db"),
		GCSBucket:      "bad..bucket",
	}); err == nil || !strings.Contains(err.Error(), "open gcs blob store: invalid GCS_BUCKET name") {
		t.Fatalf("run(bad GCS bucket) = %v, want open gcs blob store: invalid GCS_BUCKET name", err)
	}

	// Pre-cancelled context on firestore backend exits offline cleanly at open firestore.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	dummyEnc := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	if err := run(cancelled, config.Config{
		StorageBackend:      "firestore",
		AuthMode:            "none",
		FirestoreProjectID:  "dummy-r126-project",
		FirestoreDatabaseID: "dummy-r126-db",
		KeyEncryptionSecret: dummyEnc,
	}); err == nil || !strings.Contains(err.Error(), "open firestore") {
		t.Fatalf("run(cancelled firestore) = %v, want open firestore error", err)
	}

	// Busy loopback port with vertex backend exercises serverTarget.IsVertex() and clean LIFO defer shutdown.
	busyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen busy: %v", err)
	}
	defer busyLn.Close()
	_, busyPort, err := net.SplitHostPort(busyLn.Addr().String())
	if err != nil {
		t.Fatalf("SplitHostPort: %v", err)
	}
	busyDir := t.TempDir()
	err = run(context.Background(), config.Config{
		StorageBackend:  "sqlite",
		AuthMode:        "none",
		Host:            "127.0.0.1",
		Port:            busyPort,
		DataDir:         busyDir,
		CoversDir:       filepath.Join(busyDir, "covers"),
		ScansDir:        filepath.Join(busyDir, "scans"),
		DBPath:          filepath.Join(busyDir, "r126-busy.db"),
		AIBackend:       "vertex",
		VertexProjectID: "dummy-r126-project",
		VertexLocation:  "us-central1",
	})
	wantPrefix := "listen 127.0.0.1:" + busyPort
	if err == nil || !strings.Contains(err.Error(), wantPrefix) {
		t.Fatalf("run(busy port) = %v, want substring %q", err, wantPrefix)
	}
}

func TestResumePendingEnrichmentR126PopulatedSQLiteRace(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	store, err := db.Open(ctx, filepath.Join(dir, "resume-r126.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	// Seed real pending enrichment rows in SQLite.
	defCtx := db.WithUserID(ctx, db.DefaultUserID)
	for i := 0; i < 4; i++ {
		if _, cErr := store.CreateItem(defCtx, db.ItemInput{
			Title:    "Dummy R126 Item",
			ItemType: "book",
		}); cErr != nil {
			t.Fatalf("CreateItem(%d): %v", i, cErr)
		}
	}

	enricher := enrich.NewService(store, filepath.Join(dir, "covers"), "", "", nil)
	enricher.Start(ctx)
	defer enricher.Stop()

	preCancelled, preCancel := context.WithCancel(context.Background())
	preCancel()

	var resumeWG sync.WaitGroup
	var callers sync.WaitGroup
	for i := 0; i < 4; i++ {
		callers.Add(1)
		go func(idx int) {
			defer callers.Done()
			if idx%2 == 0 {
				resumePendingEnrichment(ctx, &resumeWG, store, enricher, 10)
			} else {
				resumePendingEnrichment(preCancelled, &resumeWG, store, enricher, 10)
			}
		}(i)
	}
	callers.Wait()
	// Cancel shortly after dispatch so enqueue loop cancellation paths are exercised safely under -race.
	cancel()
	resumeWG.Wait()
}

func TestServeWithShutdownR126NilAndGracefulDrain(t *testing.T) {
	// Nil server closes listener and returns error.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	if err := serveWithShutdown(context.Background(), nil, ln, time.Second); err == nil || !strings.Contains(err.Error(), "http server and listener are required") {
		t.Fatalf("serveWithShutdown(nil srv) = %v, want required error", err)
	}
	// Nil listener returns error.
	if err := serveWithShutdown(context.Background(), newHTTPServer(nil, config.Config{}, nil), nil, time.Second); err == nil || !strings.Contains(err.Error(), "http server and listener are required") {
		t.Fatalf("serveWithShutdown(nil ln) = %v, want required error", err)
	}

	// Active request completing within shutdownTimeout drains cleanly and returns nil.
	lnDrain, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen drain: %v", err)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/drain", func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		_, _ = io.WriteString(w, "ok-r126")
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := newHTTPServer(context.Background(), config.Config{Host: "127.0.0.1", Port: "8080"}, mux)

	errCh := make(chan error, 1)
	go func() {
		errCh <- serveWithShutdown(ctx, srv, lnDrain, 2*time.Second)
	}()

	bodyCh := make(chan string, 1)
	go func() {
		resp, gErr := http.Get("http://" + lnDrain.Addr().String() + "/drain")
		if gErr != nil {
			bodyCh <- "ERR:" + gErr.Error()
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		bodyCh <- string(b)
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("timed out waiting for /drain handler")
	}
	cancel()
	time.Sleep(20 * time.Millisecond)
	close(release)

	select {
	case got := <-bodyCh:
		if got != "ok-r126" {
			t.Fatalf("drain response = %q, want ok-r126", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for client response")
	}

	select {
	case sErr := <-errCh:
		if sErr != nil {
			t.Fatalf("serveWithShutdown(drain) = %v, want nil", sErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("serveWithShutdown(drain) hung")
	}
}

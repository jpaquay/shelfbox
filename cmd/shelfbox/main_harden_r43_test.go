package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/db"
	"github.com/jpaquay/shelfbox/internal/enrich"
)

func TestRunR43NilContextAndNormalizedConfigEarlyExit(t *testing.T) {
	// Passing nil context must not panic and still returns startup config error.
	//nolint:staticcheck // intentionally testing nil context guard in run()
	err := run(nil, config.Config{
		StorageBackend: "sqlite",
		AuthMode:       "firebase",
	})
	if err == nil || !strings.Contains(err.Error(), "startup config error") {
		t.Fatalf("expected startup config error for nil ctx, got %v", err)
	}
}

func TestRunR43ListenFailureCancelsBackgroundWorkPromptly(t *testing.T) {
	// Occupy an ephemeral port so run() fails at net.Listen after starting enricher & resumePendingEnrichment.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	defer ln.Close()
	_, portStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("SplitHostPort: %v", err)
	}
	if _, err := strconv.Atoi(portStr); err != nil {
		t.Fatalf("Atoi port %q: %v", portStr, err)
	}

	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "shelfbox.db")
	cfg := config.Config{
		Host:           "127.0.0.1",
		Port:           portStr,
		DataDir:        tmp,
		CoversDir:      filepath.Join(tmp, "covers"),
		ScansDir:       filepath.Join(tmp, "scans"),
		DBPath:         dbPath,
		StorageBackend: " SQLITE ",
		AuthMode:       " NONE ",
		GeminiAPIKey:   "dummy-key-r43",
		VisionModel:    config.DefaultVisionModel,
		SummaryModel:   config.DefaultSummaryModel,
	}

	start := time.Now()
	runErr := run(context.Background(), cfg)
	elapsed := time.Since(start)

	if runErr == nil || !strings.Contains(runErr.Error(), "listen ") {
		t.Fatalf("expected listen error from occupied port, got %v", runErr)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("run() took %v to unwind after listen failure; expected prompt cancellation", elapsed)
	}
}

func TestRunR43InvalidAIBackendFailsCleanly(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Config{
		Host:           "127.0.0.1",
		Port:           "8080",
		DataDir:        tmp,
		CoversDir:      filepath.Join(tmp, "covers"),
		ScansDir:       filepath.Join(tmp, "scans"),
		DBPath:         filepath.Join(tmp, "shelfbox.db"),
		StorageBackend: "sqlite",
		AuthMode:       "none",
		AIBackend:      "vertex", // missing VertexProjectID triggers AI backend config error
	}
	err := run(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "AI backend config error") {
		t.Fatalf("expected AI backend config error, got %v", err)
	}
}

func TestServeWithShutdownR43PreCancelledContext(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	srv := newHTTPServer(ctx, config.Config{Host: "127.0.0.1", Port: "8080"}, http.NewServeMux())
	if err := serveWithShutdown(ctx, srv, ln, time.Second); err != nil {
		t.Fatalf("expected nil error for pre-cancelled context, got %v", err)
	}
}

func TestServeWithShutdownR43ConcurrentCancelRace(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}

	var served atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/ok", func(w http.ResponseWriter, r *http.Request) {
		served.Add(1)
		w.WriteHeader(http.StatusOK)
	})

	ctx, cancel := context.WithCancel(context.Background())
	srv := newHTTPServer(ctx, config.Config{Host: "127.0.0.1", Port: "8080"}, mux)

	done := make(chan error, 1)
	go func() {
		done <- serveWithShutdown(ctx, srv, ln, 10*time.Second)
	}()

	tr := &http.Transport{
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     time.Second,
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{
		Transport: tr,
		Timeout:   2 * time.Second,
	}
	baseURL := "http://" + ln.Addr().String() + "/ok"

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				if ctx.Err() != nil {
					return
				}
				resp, reqErr := client.Get(baseURL)
				if reqErr == nil {
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
				}
				if id == 0 && j == 2 {
					cancel()
				}
			}
		}(i)
	}
	wg.Wait()
	tr.CloseIdleConnections()
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serveWithShutdown returned unexpected error: %v", err)
		}
	case <-time.After(12 * time.Second):
		t.Fatal("serveWithShutdown hung after concurrent requests and cancel")
	}
}

func TestResumePendingEnrichmentR43NilContextAndPendingItem(t *testing.T) {
	tmp := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	store, err := db.Open(ctx, filepath.Join(tmp, "resume.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	item, err := store.CreateItem(db.WithUserID(ctx, db.DefaultUserID), db.ItemInput{
		Title:    "Pending R43 Album",
		ItemType: "comic",
	})
	if err != nil {
		t.Fatalf("CreateItem: %v", err)
	}
	if item.ID == "" {
		t.Fatal("expected created item ID")
	}

	enricher := enrich.NewService(store, filepath.Join(tmp, "covers"), "dummy-key-r43", config.DefaultSummaryModel, nil)
	var wg sync.WaitGroup
	// nil ctx must not panic; enricher is not started so enqueue safely buffers and exits.
	//nolint:staticcheck // intentionally testing nil context guard
	resumePendingEnrichment(nil, &wg, store, enricher, 10)
	wg.Wait()
	cancel()
}

package main

import (
	"context"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/db"
	"github.com/jpaquay/shelfbox/internal/enrich"
)

func TestValidateStartupConfigHostWhitespaceR73(t *testing.T) {
	cases := []struct {
		name    string
		host    string
		wantErr string
	}{
		{name: "internal space rejected", host: "127.0.0.1 extra", wantErr: "HOST contains invalid whitespace"},
		{name: "internal nbsp rejected", host: "127.0.0.1\u00a0extra", wantErr: "HOST contains invalid whitespace"},
		{name: "internal em space rejected", host: "host\u2003name", wantErr: "HOST contains invalid whitespace"},
		{name: "outer space padding allowed", host: " 127.0.0.1 "},
		{name: "space-only host allowed", host: "   "},
		{name: "empty host allowed", host: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateStartupConfig(config.Config{
				Host:           tc.host,
				Port:           "8080",
				StorageBackend: "sqlite",
				AuthMode:       "none",
			})
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error for host %q: %v", tc.host, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestServeWithShutdownNilServerClosesListenerR73(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	addr := ln.Addr().String()

	if err := serveWithShutdown(context.Background(), nil, ln, time.Second); err == nil {
		t.Fatal("expected error when srv is nil")
	}

	if conn, dialErr := net.DialTimeout("tcp", addr, 250*time.Millisecond); dialErr == nil {
		_ = conn.Close()
		t.Fatalf("expected listener %s to be closed when srv is nil", addr)
	}
}

func TestResumePendingEnrichmentCanceledSkipsSpawnAndConcurrentRaceR73(t *testing.T) {
	tmp := t.TempDir()
	store, err := db.Open(context.Background(), tmp+"/r73.db")
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	enricher := enrich.NewService(store, tmp+"/covers", "", "", nil)

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	var wg sync.WaitGroup
	// Pre-canceled context returns synchronously without adding to wg or spawning a goroutine.
	resumePendingEnrichment(canceledCtx, &wg, store, enricher, startupResumeEnrichLimit)
	wg.Wait()

	var callers sync.WaitGroup
	for i := 0; i < 8; i++ {
		callers.Add(1)
		go func() {
			defer callers.Done()
			for j := 0; j < 20; j++ {
				_ = validateStartupConfig(config.Config{Host: "127.0.0.1 extra", Port: "8080"})
				_ = validateStartupConfig(config.Config{Host: " 127.0.0.1 ", Port: "08080"})
				resumePendingEnrichment(canceledCtx, &wg, store, enricher, 10)
			}
		}()
	}
	callers.Wait()
	wg.Wait()
}

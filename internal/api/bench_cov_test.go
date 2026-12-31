package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"

	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/db"
)

func BenchmarkServerAuthMiddlewareNoneMode(b *testing.B) {
	tmp := b.TempDir()
	store, err := db.Open(context.Background(), filepath.Join(tmp, "bench_api.db"))
	if err != nil {
		b.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	srv := NewServer(config.Config{AuthMode: "none", StorageBackend: "sqlite", DataDir: tmp}, store, nil, nil, nil)
	handler := srv.Handler()

	req := httptest.NewRequest(http.MethodGet, "/api/items", nil)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("unexpected status %d", rec.Code)
		}
	}
}

func TestApiErrorPathAndRaceCoverage(t *testing.T) {
	tmp := t.TempDir()
	store, err := db.Open(context.Background(), filepath.Join(tmp, "bench_api_race.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	srv := NewServer(config.Config{AuthMode: "none", StorageBackend: "sqlite", DataDir: tmp}, store, nil, nil, nil)
	handler := srv.Handler()

	var wg sync.WaitGroup
	workers := 8
	iterations := 30
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				paths := []string{"/healthz", "/api/items", "/api/nonexistent", "/api/search?q=test"}
				path := paths[(id+j)%len(paths)]
				req := httptest.NewRequest(http.MethodGet, path, nil)
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
			}
		}(i)
	}
	wg.Wait()
}

package voice

import (
	"context"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/jpaquay/shelfbox/internal/aiclient"
	"github.com/jpaquay/shelfbox/internal/db"
)

func BenchmarkVoiceEndpointForTarget(b *testing.B) {
	aiTarget := aiclient.ForAPIKey("k-123")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = endpointForTarget(Config{}, aiTarget)
	}
}

func TestVoiceErrorPathAndRaceCoverage(t *testing.T) {
	ctx := db.WithUserID(context.Background(), db.DefaultUserID)
	store, err := db.Open(ctx, t.TempDir()+"/voice_bench.db")
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	svc := NewService(Config{
		Model: DefaultModel,
		ResolveKey: func(_ context.Context) (string, bool) {
			return "", false
		},
	}, store)

	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()

	// Test reserveTarget with canceled context / unconfigured key
	_, _, _, _, status, _, _ := svc.reserveTarget(cancelCtx, httptest.NewRequest("GET", "/", nil))
	if status == 0 {
		t.Fatal("expected error status on unconfigured reservation")
	}

	aiTarget := aiclient.ForAPIKey("k-123")
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = endpointForTarget(Config{}, aiTarget)
			_ = NormalizeVoice("  Test Voice  ")
			_ = truncateVoiceText("Hello World", 5)
		}()
	}
	wg.Wait()
}

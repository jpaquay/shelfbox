package aiclient

import (
	"context"
	"errors"
	"sync"
	"testing"

	"google.golang.org/genai"
)

func BenchmarkResolve(b *testing.B) {
	server := ForVertex("proj-123", "us-central1")
	byok := fakeAPIKey("AIzaBenchKey01234567890123456789")
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_, _ = Resolve(byok, server)
			_, _ = Resolve("", server)
		}
	})
}

func BenchmarkResolveServer(b *testing.B) {
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_, _ = ResolveServer("vertex", "", "p1", "us-central1")
			_, _ = ResolveServer("aistudio", fakeAPIKey("AIzaKey012345678901234567890123"), "", "")
			_, _ = ResolveServer("auto", "", "p2", "")
		}
	})
}

func BenchmarkTargetClientConfig(b *testing.B) {
	tVertex := ForVertex("proj-bench", "us-central1")
	tStudio := ForAPIKey(fakeAPIKey("AIzaConfigKey01234567890123456789"))
	att := int32(3)
	opts := genai.HTTPOptions{
		RetryOptions: &genai.HTTPRetryOptions{
			Attempts: &att,
		},
	}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_, _ = tVertex.ClientConfig(opts)
			_, _ = tStudio.ClientConfig()
		}
	})
}

func BenchmarkVertexModelResource(b *testing.B) {
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_ = VertexModelResource("shelfbox-prod", "us-central1", "gemini-2.5-pro")
			_ = VertexLiveEndpoint("europe-west4")
		}
	})
}

func TestAiclientErrorPathsAndRace(t *testing.T) {
	const goroutines = 20
	const iterations = 100

	var wg sync.WaitGroup
	errCh := make(chan error, goroutines*iterations)

	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for n := 0; n < iterations; n++ {
				if _, err := ResolveServer("unknown-mode", "", "", ""); err == nil {
					errCh <- errors.New("expected error for unknown mode")
				}
				if _, err := ResolveServer("vertex", "", "", ""); err == nil {
					errCh <- errors.New("expected error for vertex without project")
				}
				if _, err := ResolveServer("aistudio", "", "", ""); err == nil {
					errCh <- errors.New("expected error for aistudio without key")
				}

				zeroTarget := Target{}
				if _, err := zeroTarget.ClientConfig(); err != ErrInvalidBackend {
					errCh <- errors.New("expected ErrInvalidBackend")
				}

				if got := VertexModelResource("", "", "model"); got != "" {
					errCh <- errors.New("expected empty resource for empty project")
				}
				if got := VertexLiveEndpoint("INVALID_LOCATION_NAME_WITH_CAPS"); got != "" {
					errCh <- errors.New("expected empty endpoint for invalid location")
				}

				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				if _, err := zeroTarget.NewClient(ctx); err == nil {
					errCh <- errors.New("expected error with canceled context")
				}
			}
		}(i)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}

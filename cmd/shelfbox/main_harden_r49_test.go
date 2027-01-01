package main

import (
	"context"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/config"
)

func TestNewHTTPServerNilHandlerUsesIsolatedMuxR49(t *testing.T) {
	srv := newHTTPServer(context.Background(), config.Config{
		Host: "127.0.0.1",
		Port: "8080",
	}, nil)
	if srv.Handler == nil {
		t.Fatal("expected non-nil Handler when nil handler is passed")
	}
	if srv.Handler == http.DefaultServeMux {
		t.Fatal("expected isolated mux instead of http.DefaultServeMux")
	}
}

func TestServeWithShutdownKeepsBaseContextAliveDuringDrainR49(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	ctxErrCh := make(chan error, 1)

	mux := http.NewServeMux()
	mux.HandleFunc("/drain", func(w http.ResponseWriter, r *http.Request) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		ctxErrCh <- r.Context().Err()
		w.WriteHeader(http.StatusOK)
	})

	// Mirror run(): httpBaseCtx stays alive while signalCtx triggers Shutdown drain.
	signalCtx, cancelSignal := context.WithCancel(context.Background())
	httpBaseCtx, cancelHTTPBase := context.WithCancel(context.Background())
	defer cancelHTTPBase()

	srv := newHTTPServer(httpBaseCtx, config.Config{Host: "127.0.0.1", Port: "8080"}, mux)

	done := make(chan error, 1)
	go func() {
		done <- serveWithShutdown(signalCtx, srv, ln, 2*time.Second)
	}()

	var reqWG sync.WaitGroup
	reqWG.Add(1)
	go func() {
		defer reqWG.Done()
		resp, reqErr := (&http.Client{Timeout: 2 * time.Second}).Get("http://" + ln.Addr().String() + "/drain")
		if reqErr == nil {
			_ = resp.Body.Close()
		}
	}()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for /drain handler entry")
	}

	cancelSignal()
	time.Sleep(25 * time.Millisecond)
	close(release)

	select {
	case gotCtxErr := <-ctxErrCh:
		if gotCtxErr != nil {
			t.Fatalf("in-flight request context cancelled during graceful drain: %v", gotCtxErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for /drain context result")
	}

	reqWG.Wait()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serveWithShutdown returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("serveWithShutdown did not return promptly")
	}
}

package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/web"
)

func TestValidateStartupConfigControlCharsAndBoundariesR55(t *testing.T) {
	cases := []struct {
		name    string
		cfg     config.Config
		wantErr string
	}{
		{
			name:    "host newline rejected",
			cfg:     config.Config{Host: "127.0.0.1\n", Port: "8080"},
			wantErr: "HOST contains invalid control characters",
		},
		{
			name:    "host nul rejected",
			cfg:     config.Config{Host: "127.0.0.1\x00", Port: "8080"},
			wantErr: "HOST contains invalid control characters",
		},
		{
			name:    "port cr rejected",
			cfg:     config.Config{Host: "127.0.0.1", Port: "8080\r"},
			wantErr: "control characters",
		},
		{
			name:    "port zero rejected",
			cfg:     config.Config{Host: "127.0.0.1", Port: "0"},
			wantErr: "expected 1-65535",
		},
		{
			name:    "port above max rejected",
			cfg:     config.Config{Host: "127.0.0.1", Port: "65536"},
			wantErr: "expected 1-65535",
		},
		{
			name:    "port non-numeric rejected",
			cfg:     config.Config{Host: "127.0.0.1", Port: "808a"},
			wantErr: "expected 1-65535",
		},
		{
			name:    "firebase with sqlite rejected",
			cfg:     config.Config{Host: "127.0.0.1", Port: "8080", AuthMode: "firebase", StorageBackend: "sqlite"},
			wantErr: "AUTH_MODE=firebase requires STORAGE_BACKEND=firestore",
		},
		{
			name: "whitespace normalized valid none sqlite",
			cfg: config.Config{
				Host:                "127.0.0.1",
				Port:                " 8080 ",
				AuthMode:            " NONE ",
				StorageBackend:      " SQLITE ",
				KeyEncryptionSecret: "dummy-key-r55-00000000000000000000",
			},
		},
		{
			name: "port boundary 1 valid",
			cfg:  config.Config{Host: "127.0.0.1", Port: "1"},
		},
		{
			name: "port boundary 65535 valid",
			cfg:  config.Config{Host: "127.0.0.1", Port: "65535"},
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
				t.Fatalf("err = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestNewHTTPServerSanitizesHostPortAndTimeoutsR55(t *testing.T) {
	srv := newHTTPServer(nil, config.Config{
		Host: "127.0.0.1\r\n",
		Port: "99999",
	}, nil)

	wantAddr := net.JoinHostPort(config.DefaultHost, config.DefaultPort)
	if srv.Addr != wantAddr {
		t.Fatalf("Addr = %q, want %q", srv.Addr, wantAddr)
	}
	srvPortCC := newHTTPServer(nil, config.Config{
		Host: "127.0.0.1",
		Port: "8081\r\n",
	}, nil)
	wantPortCC := net.JoinHostPort("127.0.0.1", config.DefaultPort)
	if srvPortCC.Addr != wantPortCC {
		t.Fatalf("Addr with port CR/LF = %q, want %q", srvPortCC.Addr, wantPortCC)
	}
	if srv.Handler == nil || srv.Handler == http.DefaultServeMux {
		t.Fatalf("expected non-nil isolated mux handler")
	}
	if srv.BaseContext(nil) == nil {
		t.Fatalf("expected non-nil BaseContext when nil ctx passed")
	}
	if srv.ReadHeaderTimeout <= 0 || srv.ReadTimeout <= 0 || srv.WriteTimeout <= 0 || srv.IdleTimeout <= 0 {
		t.Fatalf("expected all server timeouts > 0: hdr=%v read=%v write=%v idle=%v",
			srv.ReadHeaderTimeout, srv.ReadTimeout, srv.WriteTimeout, srv.IdleTimeout)
	}
	if srv.MaxHeaderBytes != 64<<10 {
		t.Fatalf("MaxHeaderBytes = %d, want %d", srv.MaxHeaderBytes, 64<<10)
	}
}

func TestServeEmbeddedAssetsWithShutdownRaceR55(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}

	signalCtx, cancelSignal := context.WithCancel(context.Background())
	defer cancelSignal()
	httpBaseCtx, cancelHTTPBase := context.WithCancel(context.Background())
	defer cancelHTTPBase()

	mux := http.NewServeMux()
	mux.Handle("/", http.FileServerFS(web.Assets))
	srv := newHTTPServer(httpBaseCtx, config.Config{Host: "127.0.0.1", Port: "8080"}, mux)

	done := make(chan error, 1)
	go func() {
		done <- serveWithShutdown(signalCtx, srv, ln, 2*time.Second)
	}()

	client := &http.Client{Timeout: 2 * time.Second}
	baseURL := "http://" + ln.Addr().String()

	paths := []string{"/index.html", "/app.js", "/sw.js", "/views/scan.js", "/embed.go", "/../go.mod"}
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for j := 0; j < 4; j++ {
				p := paths[(worker+j)%len(paths)]
				resp, reqErr := client.Get(baseURL + p)
				if reqErr != nil {
					continue
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				if (p == "/embed.go" || p == "/../go.mod") && resp.StatusCode == http.StatusOK {
					t.Errorf("unexpected 200 OK for disallowed path %s", p)
				}
			}
		}(i)
	}

	time.Sleep(15 * time.Millisecond)
	cancelSignal()
	wg.Wait()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serveWithShutdown returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("serveWithShutdown timed out")
	}
}

package main

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/jpaquay/shelfbox/internal/config"
)

func TestValidateStartupConfigDirsAIFieldsAndC1ControlsR93(t *testing.T) {
	dummySecret := "dummy-backend-token-r93-0123456789abcdef"

	cases := []struct {
		name    string
		cfg     config.Config
		wantErr string
		leaked  string
	}{
		{
			name: "covers dir nul byte rejected",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				CoversDir:      "/tmp/covers\x00r93",
			},
			wantErr: "COVERS_DIR contains invalid control characters",
		},
		{
			name: "scans dir c1 control rejected",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				ScansDir:       "/tmp/scans\u009br93",
			},
			wantErr: "SCANS_DIR contains invalid control characters",
		},
		{
			name: "firebase project id c1 control rejected",
			cfg: config.Config{
				AuthMode:          "none",
				StorageBackend:    "sqlite",
				FirebaseProjectID: "proj\u0085r93",
			},
			wantErr: "FIREBASE_PROJECT_ID contains invalid control characters",
		},
		{
			name: "firebase project id internal whitespace rejected",
			cfg: config.Config{
				AuthMode:          "none",
				StorageBackend:    "sqlite",
				FirebaseProjectID: "proj\u00a0r93",
			},
			wantErr: "FIREBASE_PROJECT_ID contains invalid whitespace",
		},
		{
			name: "vertex project id control char rejected",
			cfg: config.Config{
				AuthMode:        "none",
				StorageBackend:  "sqlite",
				VertexProjectID: "vproj\nr93",
			},
			wantErr: "VERTEX_PROJECT_ID contains invalid control characters",
		},
		{
			name: "vertex project id internal whitespace rejected",
			cfg: config.Config{
				AuthMode:        "none",
				StorageBackend:  "sqlite",
				VertexProjectID: "vproj r93",
			},
			wantErr: "VERTEX_PROJECT_ID contains invalid whitespace",
		},
		{
			name: "vertex location c1 control rejected",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				VertexLocation: "us-central1\u0080",
			},
			wantErr: "VERTEX_LOCATION contains invalid control characters",
		},
		{
			name: "vertex location internal whitespace rejected",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				VertexLocation: "us\u2003central1",
			},
			wantErr: "VERTEX_LOCATION contains invalid whitespace",
		},
		{
			name: "ai backend control char redacted without secret leak",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				AIBackend:      "Bearer " + dummySecret + "\u009b",
			},
			wantErr: "invalid AI_BACKEND",
			leaked:  dummySecret,
		},
		{
			name: "c1 control in auth mode rejected",
			cfg: config.Config{
				AuthMode:       "none\u009b",
				StorageBackend: "sqlite",
			},
			wantErr: "contains control characters",
		},
		{
			name: "c1 control in host rejected",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				Host:           "127.0.0.1\u0085",
			},
			wantErr: "HOST contains invalid control characters",
		},
		{
			name: "valid padded project and dir fields accepted",
			cfg: config.Config{
				AuthMode:          "none",
				StorageBackend:    "sqlite",
				CoversDir:         "/tmp/dummy-covers-r93",
				ScansDir:          "/tmp/dummy-scans-r93",
				FirebaseProjectID: " dummy-fb-r93 ",
				VertexProjectID:   " dummy-vx-r93 ",
				VertexLocation:    " us-central1 ",
				AIBackend:         "auto",
			},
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
			if err == nil {
				t.Fatalf("expected error containing %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %q, want substring %q", err.Error(), tc.wantErr)
			}
			if tc.leaked != "" && strings.Contains(err.Error(), tc.leaked) {
				t.Fatalf("error leaked secret in %q", err.Error())
			}
		})
	}
}

func TestMainR93RunRejectsC1AndConcurrentRace(t *testing.T) {
	if err := run(context.Background(), config.Config{
		AuthMode:       "none",
		StorageBackend: "sqlite",
		ScansDir:       "/tmp/scans\u009br93",
	}); err == nil || !strings.Contains(err.Error(), "SCANS_DIR contains invalid control characters") {
		t.Fatalf("expected SCANS_DIR control-char error, got %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if err := validateStartupConfig(config.Config{
					AuthMode:       "none",
					StorageBackend: "sqlite",
					CoversDir:      "/tmp/covers\u009br93",
				}); err == nil {
					t.Errorf("expected COVERS_DIR C1 control error")
				}
				if err := validateStartupConfig(config.Config{
					AuthMode:          "none",
					StorageBackend:    "sqlite",
					FirebaseProjectID: "proj\u00a0r93",
				}); err == nil {
					t.Errorf("expected FIREBASE_PROJECT_ID whitespace error")
				}
				if err := validateStartupConfig(config.Config{
					AuthMode:       "none",
					StorageBackend: "sqlite",
					VertexLocation: " us-central1 ",
				}); err != nil {
					t.Errorf("expected valid VertexLocation allowed, got %v", err)
				}
			}
		}()
	}
	wg.Wait()
}

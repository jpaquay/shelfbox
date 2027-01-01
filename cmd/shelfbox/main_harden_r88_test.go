package main

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/jpaquay/shelfbox/internal/config"
)

func TestValidateStartupConfigFirestoreGeminiAndPathsR88(t *testing.T) {
	dummyGemini := "dummy-gemini-token-r88-0123456789abcdef"

	cases := []struct {
		name    string
		cfg     config.Config
		wantErr string
		leaked  string
	}{
		{
			name: "firestore project control char rejected",
			cfg: config.Config{
				AuthMode:           "none",
				StorageBackend:     "sqlite",
				FirestoreProjectID: "proj-r88\n",
			},
			wantErr: "FIRESTORE_PROJECT_ID contains invalid control characters",
		},
		{
			name: "firestore project internal nbsp rejected",
			cfg: config.Config{
				AuthMode:           "none",
				StorageBackend:     "sqlite",
				FirestoreProjectID: "proj\u00a0r88",
			},
			wantErr: "FIRESTORE_PROJECT_ID contains invalid whitespace",
		},
		{
			name: "firestore database control char rejected",
			cfg: config.Config{
				AuthMode:            "none",
				StorageBackend:      "sqlite",
				FirestoreDatabaseID: "db-r88\x00",
			},
			wantErr: "FIRESTORE_DATABASE_ID contains invalid control characters",
		},
		{
			name: "firestore database internal em space rejected",
			cfg: config.Config{
				AuthMode:            "none",
				StorageBackend:      "sqlite",
				FirestoreDatabaseID: "db\u2003r88",
			},
			wantErr: "FIRESTORE_DATABASE_ID contains invalid whitespace",
		},
		{
			name: "gemini key control char rejected without leak",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				GeminiAPIKey:   dummyGemini + "\n",
			},
			wantErr: "GEMINI_API_KEY contains invalid control characters",
			leaked:  dummyGemini,
		},
		{
			name: "data dir nul byte rejected",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				DataDir:        "/tmp/data\x00r88",
			},
			wantErr: "DATA_DIR contains invalid control characters",
		},
		{
			name: "db path control char rejected",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				DBPath:         "/tmp/shelfbox\nr88.db",
			},
			wantErr: "DB_PATH contains invalid control characters",
		},
		{
			name: "space-only firestore ids and valid padded values allowed",
			cfg: config.Config{
				AuthMode:            "none",
				StorageBackend:      "sqlite",
				FirestoreProjectID:  " dummy-proj-r88 ",
				FirestoreDatabaseID: "   ",
				GeminiAPIKey:        dummyGemini,
				DataDir:             "/tmp/dummy-data-r88",
				DBPath:              "/tmp/dummy-data-r88/shelfbox.db",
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
			msg := err.Error()
			if !strings.Contains(msg, tc.wantErr) {
				t.Fatalf("err = %q, want substring %q", msg, tc.wantErr)
			}
			if tc.leaked != "" && strings.Contains(msg, tc.leaked) {
				t.Fatalf("error leaked secret in %q", msg)
			}
		})
	}
}

func TestMainR88RunRejectsEdgesAndConcurrentRace(t *testing.T) {
	dummyKey := "dummy-gemini-key-r88-run-0123456789"
	err := run(context.Background(), config.Config{
		AuthMode:       "none",
		StorageBackend: "sqlite",
		GeminiAPIKey:   dummyKey + "\x00",
	})
	if err == nil || !strings.Contains(err.Error(), "GEMINI_API_KEY contains invalid control characters") {
		t.Fatalf("expected GEMINI_API_KEY control-char startup error, got %v", err)
	}
	if strings.Contains(err.Error(), dummyKey) {
		t.Fatalf("run() leaked GEMINI_API_KEY in error %q", err.Error())
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if err := validateStartupConfig(config.Config{
					AuthMode:           "none",
					StorageBackend:     "sqlite",
					FirestoreProjectID: "proj\u00a0r88",
				}); err == nil {
					t.Errorf("expected whitespace FIRESTORE_PROJECT_ID error")
				}
				if err := validateStartupConfig(config.Config{
					AuthMode:       "none",
					StorageBackend: "sqlite",
					DataDir:        "/tmp/data\x00r88",
				}); err == nil {
					t.Errorf("expected control-char DATA_DIR error")
				}
				if err := validateStartupConfig(config.Config{
					AuthMode:       "none",
					StorageBackend: "sqlite",
					GeminiAPIKey:   dummyKey,
				}); err != nil {
					t.Errorf("expected valid GeminiAPIKey allowed, got %v", err)
				}
			}
		}()
	}
	wg.Wait()
}

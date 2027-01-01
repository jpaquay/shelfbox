package main

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/jpaquay/shelfbox/internal/config"
)

func TestValidateStartupConfigGCSBucketEdgesR83(t *testing.T) {
	dummyBucketSecret := "dummy-bucket-token-r83-0123456789abcdef"

	cases := []struct {
		name    string
		bucket  string
		wantErr string
		leaked  string
	}{
		{
			name:    "control char in bucket rejected without leak",
			bucket:  "bucket-" + dummyBucketSecret + "\n",
			wantErr: "GCS_BUCKET contains invalid control characters",
			leaked:  dummyBucketSecret,
		},
		{
			name:    "nul byte in bucket rejected",
			bucket:  "bucket\x00r83",
			wantErr: "GCS_BUCKET contains invalid control characters",
		},
		{
			name:    "internal ascii space in bucket rejected",
			bucket:  "bucket r83",
			wantErr: "GCS_BUCKET contains invalid whitespace",
		},
		{
			name:    "internal nbsp in bucket rejected",
			bucket:  "bucket\u00a0r83",
			wantErr: "GCS_BUCKET contains invalid whitespace",
		},
		{
			name:    "internal em space in bucket rejected",
			bucket:  "bucket\u2003r83",
			wantErr: "GCS_BUCKET contains invalid whitespace",
		},
		{
			name:   "space-only bucket allowed as unset",
			bucket: "   ",
		},
		{
			name:   "valid bucket with outer spaces allowed",
			bucket: " dummy-bucket-r83 ",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateStartupConfig(config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				GCSBucket:      tc.bucket,
			})
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error for %q: %v", tc.bucket, err)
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

func TestMainR83RunRejectsBadGCSBucketAndConcurrentRace(t *testing.T) {
	if err := run(context.Background(), config.Config{
		AuthMode:       "none",
		StorageBackend: "sqlite",
		GCSBucket:      "dummy-bucket-r83\x00bad",
	}); err == nil || !strings.Contains(err.Error(), "GCS_BUCKET contains invalid control characters") {
		t.Fatalf("expected GCS_BUCKET control-char startup error, got %v", err)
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
					GCSBucket:      "bucket\u00a0r83",
				}); err == nil {
					t.Errorf("expected whitespace GCS_BUCKET error")
				}
				if err := validateStartupConfig(config.Config{
					AuthMode:       "none",
					StorageBackend: "sqlite",
					GCSBucket:      "dummy-bucket-r83\n",
				}); err == nil {
					t.Errorf("expected control-char GCS_BUCKET error")
				}
				if err := validateStartupConfig(config.Config{
					AuthMode:       "none",
					StorageBackend: "sqlite",
					GCSBucket:      "   ",
				}); err != nil {
					t.Errorf("expected space-only GCS_BUCKET allowed, got %v", err)
				}
			}
		}()
	}
	wg.Wait()
}

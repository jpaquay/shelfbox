package main

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/jpaquay/shelfbox/internal/config"
)

func TestValidateStartupConfigPublicURLFirebaseAndVoiceR98(t *testing.T) {
	cases := []struct {
		name    string
		cfg     config.Config
		wantErr string
	}{
		{
			name: "firebase api key control char rejected",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				FirebaseAPIKey: "dummy-fb-key\u0085r98",
			},
			wantErr: "FIREBASE_API_KEY contains invalid control characters",
		},
		{
			name: "firebase auth domain control char rejected",
			cfg: config.Config{
				AuthMode:           "none",
				StorageBackend:     "sqlite",
				FirebaseAuthDomain: "auth.example.com\nr98",
			},
			wantErr: "FIREBASE_AUTH_DOMAIN contains invalid control characters",
		},
		{
			name: "firebase auth domain internal whitespace rejected",
			cfg: config.Config{
				AuthMode:           "none",
				StorageBackend:     "sqlite",
				FirebaseAuthDomain: "auth\u00a0example.com",
			},
			wantErr: "FIREBASE_AUTH_DOMAIN contains invalid whitespace",
		},
		{
			name: "firebase app id control char rejected",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				FirebaseAppID:  "1:123:web:abc\u009b",
			},
			wantErr: "FIREBASE_APP_ID contains invalid control characters",
		},
		{
			name: "firebase app id internal whitespace rejected",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				FirebaseAppID:  "1:123 web:abc",
			},
			wantErr: "FIREBASE_APP_ID contains invalid whitespace",
		},
		{
			name: "public base url control char rejected",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				PublicBaseURL:  "https://app.example.com\u0080",
			},
			wantErr: "PUBLIC_BASE_URL contains invalid control characters",
		},
		{
			name: "public base url internal whitespace rejected",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				PublicBaseURL:  "https://app.example.com\u2003/cb",
			},
			wantErr: "PUBLIC_BASE_URL contains invalid whitespace",
		},
		{
			name: "live voice control char rejected",
			cfg: config.Config{
				AuthMode:       "none",
				StorageBackend: "sqlite",
				LiveVoice:      "Puck\x7f",
			},
			wantErr: "GEMINI_LIVE_VOICE contains invalid control characters",
		},
		{
			name: "valid firebase client fields public url and live voice accepted",
			cfg: config.Config{
				AuthMode:           "none",
				StorageBackend:     "sqlite",
				FirebaseAPIKey:     "dummy-client-cfg-r98",
				FirebaseAuthDomain: " dummy.firebaseapp.com ",
				FirebaseAppID:      " 1:100000:web:dummy98 ",
				PublicBaseURL:      " https://app.example.com ",
				LiveVoice:          "Puck",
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
		})
	}
}

func TestMainR98RunRejectsAndConcurrentRace(t *testing.T) {
	if err := run(context.Background(), config.Config{
		AuthMode:       "none",
		StorageBackend: "sqlite",
		PublicBaseURL:  "https://app.example.com\u009b",
	}); err == nil || !strings.Contains(err.Error(), "PUBLIC_BASE_URL contains invalid control characters") {
		t.Fatalf("expected PUBLIC_BASE_URL error, got %v", err)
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
					FirebaseAuthDomain: "auth\u00a0example.com",
				}); err == nil {
					t.Errorf("expected FIREBASE_AUTH_DOMAIN whitespace error")
				}
				if err := validateStartupConfig(config.Config{
					AuthMode:       "none",
					StorageBackend: "sqlite",
					LiveVoice:      "Puck\u0085",
				}); err == nil {
					t.Errorf("expected GEMINI_LIVE_VOICE control-char error")
				}
				if err := validateStartupConfig(config.Config{
					AuthMode:       "none",
					StorageBackend: "sqlite",
					PublicBaseURL:  "https://app.example.com",
					LiveVoice:      "Puck",
				}); err != nil {
					t.Errorf("expected valid config accepted, got %v", err)
				}
			}
		}()
	}
	wg.Wait()
}

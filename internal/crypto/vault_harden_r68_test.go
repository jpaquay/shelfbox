package crypto

import (
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestVaultHardenR68_RedactFormAndPercentEncodedBearer(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		leaked   []string
		expected []string
	}{
		{
			name:     "form-encoded plus separator bearer token",
			input:    "https://example.com/ws?auth=Bearer+dummy_tok_r68_0123456789&mode=live",
			leaked:   []string{"dummy_tok_r68_0123456789"},
			expected: []string{"auth=Bearer [REDACTED_TOKEN]&mode=live"},
		},
		{
			name:     "percent-encoded base64 suffix uppercase",
			input:    "url=https://example.com/api?auth=Bearer%20dummy_tok_r68_1234%2Bpart2%2Fpart3%3D%3D&ok=1",
			leaked:   []string{"dummy_tok_r68_1234", "part2", "part3", "%2B", "%2F", "%3D"},
			expected: []string{"auth=Bearer [REDACTED_TOKEN]&ok=1"},
		},
		{
			name:     "percent-encoded base64 suffix lowercase",
			input:    "url=https://example.com/api?auth=bearer%20dummy_tok_r68_5678%2bmid%2fend%3d&ok=1",
			leaked:   []string{"dummy_tok_r68_5678", "mid", "end", "%2b", "%2f", "%3d"},
			expected: []string{"auth=Bearer [REDACTED_TOKEN]&ok=1"},
		},
		{
			name:     "form-encoded short bearer untouched",
			input:    "note=Bearer+short&ok=1",
			expected: []string{"note=Bearer+short&ok=1"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactSecrets(tc.input)
			for _, l := range tc.leaked {
				if strings.Contains(got, l) {
					t.Errorf("RedactSecrets leaked %q in %q", l, got)
				}
			}
			for _, want := range tc.expected {
				if !strings.Contains(got, want) {
					t.Errorf("RedactSecrets missing %q in %q", want, got)
				}
			}
		})
	}
}

func TestVaultHardenR68_ConcurrentVaultAndEncodedBearerRedactRace(t *testing.T) {
	v, err := NewKeyVault("dummy-vault-secret-r68-at-least-32-bytes!", true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			uid := fmt.Sprintf("tenant-r68:%d", id)
			plain := fmt.Sprintf("dummy-secret-r68-item-%02d", id)
			for j := 0; j < 20; j++ {
				enc, encErr := v.Encrypt(uid, "vault-r68", plain)
				if encErr != nil {
					errCh <- encErr
					return
				}
				got, decErr := v.Decrypt(uid, "vault-r68", enc)
				if decErr != nil || got != plain {
					errCh <- fmt.Errorf("Decrypt = (%q, %v)", got, decErr)
					return
				}
				red := RedactSecrets("auth=Bearer+dummy_tok_r68_012345%2Btail%2Fend%3D&ok=1")
				if strings.Contains(red, "dummy_tok_r68") || strings.Contains(red, "tail") || strings.Contains(red, "end") {
					errCh <- fmt.Errorf("RedactSecrets leaked secret: %q", red)
					return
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

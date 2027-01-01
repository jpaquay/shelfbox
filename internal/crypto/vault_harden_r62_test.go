package crypto

import (
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestVaultHardenR62_RedactPercentEncodedTokensAndCookieQueryBoundaries(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		leaked   []string
		expected []string
	}{
		{
			name:     "percent-encoded bearer token in query",
			input:    "url=https://example.com/ws?auth=Bearer%20dummy-token-r62-0123456789abcdef&mode=live",
			leaked:   []string{"dummy-token-r62-0123456789abcdef"},
			expected: []string{"auth=Bearer [REDACTED_TOKEN]", "&mode=live"},
		},
		{
			name:     "case-insensitive percent-encoded bearer token",
			input:    "err=bearer%20dummy-token-r62-UPPERCASE-1234567890",
			leaked:   []string{"dummy-token-r62-UPPERCASE-1234567890"},
			expected: []string{"err=Bearer [REDACTED_TOKEN]"},
		},
		{
			name:     "percent-encoded session cookie",
			input:    "cb=shelfbox_session%3Ddummy-sess-r62-encoded.sig&ok=1",
			leaked:   []string{"dummy-sess-r62-encoded", ".sig"},
			expected: []string{"cb=shelfbox_session=[REDACTED_SESSION]&ok=1"},
		},
		{
			name:     "raw session cookie preserves sibling query parameter",
			input:    "https://example.com/path?shelfbox_session=dummy-sess-r62-raw.sig&next=/home",
			leaked:   []string{"dummy-sess-r62-raw"},
			expected: []string{"shelfbox_session=[REDACTED_SESSION]&next=/home"},
		},
		{
			name:     "uppercase percent-encoded cookie name and equals",
			input:    "hdr=SHELFBOX_SESSION%3dDummySessionR62Value; Path=/",
			leaked:   []string{"DummySessionR62Value"},
			expected: []string{"shelfbox_session=[REDACTED_SESSION]; Path=/"},
		},
		{
			name:     "plain bearer prefix without token length preserved",
			input:    "note=Bearer short",
			expected: []string{"note=Bearer short"},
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

func TestVaultHardenR62_ConcurrentRedactAndVaultRoundTrip(t *testing.T) {
	v, err := NewKeyVault("dummy-vault-secret-r62-at-least-32-bytes!", true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 12)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			uid := fmt.Sprintf("tenant-r62:%d", id)
			purpose := "vault-r62"
			plain := fmt.Sprintf("dummy-secret-r62-item-%02d", id)
			for j := 0; j < 20; j++ {
				enc, encErr := v.Encrypt(uid, purpose, plain)
				if encErr != nil {
					errCh <- encErr
					return
				}
				if !strings.HasPrefix(enc, EncPrefixV3) {
					errCh <- fmt.Errorf("expected enc:v3: prefix, got %q", enc)
					return
				}
				got, decErr := v.Decrypt(uid, purpose, enc)
				if decErr != nil || got != plain {
					errCh <- fmt.Errorf("Decrypt = (%q, %v)", got, decErr)
					return
				}
				red := RedactSecrets("auth=Bearer%20dummy-tok-r62-0123456789&shelfbox_session%3Ddummy-s-r62&next=/")
				if strings.Contains(red, "dummy-tok-r62") || strings.Contains(red, "dummy-s-r62") {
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

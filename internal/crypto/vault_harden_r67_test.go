package crypto

import (
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestVaultHardenR67_RedactFormAndPercentEncodedBearerAndCookieDelimiters(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		leaked   []string
		expected []string
	}{
		{
			name:     "form-urlencoded plus bearer separator",
			input:    "body=auth=Bearer+dummy-token-r67-0123456789abcdef&mode=live",
			leaked:   []string{"dummy-token-r67-0123456789abcdef"},
			expected: []string{"auth=Bearer [REDACTED_TOKEN]", "&mode=live"},
		},
		{
			name:     "percent-encoded base64 bearer token preserves sibling query param",
			input:    "url=https://example.com/ws?auth=Bearer%20dummyTokenR67_01234%2Babc%2Fdef%3D%3D&mode=live",
			leaked:   []string{"dummyTokenR67_01234", "%2Babc", "%2Fdef", "%3D%3D"},
			expected: []string{"auth=Bearer [REDACTED_TOKEN]&mode=live"},
		},
		{
			name:     "lowercase percent-encoded base64 bearer token",
			input:    "q=bearer%20dummyTokenR67_56789%2bxyz%2fqrs%3d&ok=1",
			leaked:   []string{"dummyTokenR67_56789", "%2bxyz", "%2fqrs", "%3d"},
			expected: []string{"q=Bearer [REDACTED_TOKEN]&ok=1"},
		},
		{
			name:     "session cookie preserves closing paren and fragment delimiters",
			input:    "ctx=(shelfbox_session=dummy-sess-r67-paren) url=https://example.com/?shelfbox_session=dummy-sess-r67-frag#done",
			leaked:   []string{"dummy-sess-r67-paren", "dummy-sess-r67-frag"},
			expected: []string{"(shelfbox_session=[REDACTED_SESSION])", "shelfbox_session=[REDACTED_SESSION]#done"},
		},
		{
			name:     "session cookie preserves closing bracket and brace delimiters",
			input:    "map[c:shelfbox_session=dummy-sess-r67-br] obj={shelfbox_session=dummy-sess-r67-cb}",
			leaked:   []string{"dummy-sess-r67-br", "dummy-sess-r67-cb"},
			expected: []string{"[c:shelfbox_session=[REDACTED_SESSION]]", "{shelfbox_session=[REDACTED_SESSION]}"},
		},
		{
			name:     "short bearer token remains unredacted",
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

func TestVaultHardenR67_ConcurrentEncodedRedactAndVaultRace(t *testing.T) {
	v, err := NewKeyVault("dummy-vault-secret-r67-at-least-32-bytes!", true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 12)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			uid := fmt.Sprintf("tenant-r67:%d", id)
			plain := fmt.Sprintf("dummy-secret-r67-item-%02d", id)
			for j := 0; j < 20; j++ {
				enc, encErr := v.Encrypt(uid, "vault-r67", plain)
				if encErr != nil {
					errCh <- encErr
					return
				}
				got, decErr := v.Decrypt(uid, "vault-r67", enc)
				if decErr != nil || got != plain {
					errCh <- fmt.Errorf("Decrypt = (%q, %v)", got, decErr)
					return
				}
				red := RedactSecrets("auth=Bearer+dummyTokR67_0123456%2Babc%3D&c={shelfbox_session=dummy-s-r67}")
				if strings.Contains(red, "dummyTokR67") || strings.Contains(red, "%2Babc") || strings.Contains(red, "dummy-s-r67") {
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

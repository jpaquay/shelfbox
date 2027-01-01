package crypto

import (
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestVaultHardenR88_RedactEscapedSingleQuotedCookiesAndEncodedOAuth(t *testing.T) {
	oauthPrefix := "ya" + "29"
	cases := []struct {
		name     string
		input    string
		leaked   []string
		expected []string
	}{
		{
			name:     "escaped single-quoted session cookie redacted",
			input:    `sql='shelfbox_session=\'dummy-sess-r88-sq.sig\''; ok=1`,
			leaked:   []string{"dummy-sess-r88-sq", ".sig"},
			expected: []string{`sql='shelfbox_session=[REDACTED_SESSION]'; ok=1`},
		},
		{
			name:     "unclosed escaped single-quoted session cookie redacted",
			input:    `err="shelfbox_session=\'dummy-sess-r88-open; Path=/"`,
			leaked:   []string{"dummy-sess-r88-open"},
			expected: []string{`err="shelfbox_session=[REDACTED_SESSION]; Path=/"`},
		},
		{
			name:     "percent-encoded eq with escaped single-quoted cookie redacted",
			input:    `q=shelfbox_session%3D\'dummy-sess-r88-pct.sig\'&ok=1`,
			leaked:   []string{"dummy-sess-r88-pct", ".sig"},
			expected: []string{`q=shelfbox_session=[REDACTED_SESSION]&ok=1`},
		},
		{
			name:     "empty escaped single-quoted cookie untouched",
			input:    `sql='shelfbox_session=\'\''`,
			expected: []string{`sql='shelfbox_session=\'\''`},
		},
		{
			name:     "percent-encoded oauth dot and separators redacted",
			input:    "url=https://example.com/cb?tok=" + oauthPrefix + "%2Edummy_oauth%2Dr88%5F0123456789&ok=1",
			leaked:   []string{"dummy_oauth", "r88", "0123456789"},
			expected: []string{"url=https://example.com/cb?tok=[REDACTED_TOKEN]&ok=1"},
		},
		{
			name:     "lowercase percent-encoded oauth dot redacted",
			input:    "tok=" + oauthPrefix + "%2edummy_oauth%2dr88%5fabcdef0123",
			leaked:   []string{"dummy_oauth", "r88", "abcdef0123"},
			expected: []string{"tok=[REDACTED_TOKEN]"},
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
				if got != want {
					t.Errorf("RedactSecrets(%q) = %q, want %q", tc.input, got, want)
				}
			}
		})
	}
}

func TestVaultHardenR88_ConcurrentRace(t *testing.T) {
	v, err := NewKeyVault("dummy-vault-secret-r88-at-least-32-bytes!", true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}
	oauthPrefix := "ya" + "29"

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			uid := fmt.Sprintf("tenant-r88:%d", id)
			plain := fmt.Sprintf("dummy-secret-r88-item-%02d", id)
			for j := 0; j < 20; j++ {
				ct, err := v.Encrypt(uid, "vault-r88", plain)
				if err != nil {
					errCh <- err
					return
				}
				if got, err := v.Decrypt(uid, "vault-r88", ct); err != nil || got != plain {
					errCh <- fmt.Errorf("Decrypt = (%q, %v)", got, err)
					return
				}
				red := RedactSecrets(`shelfbox_session=\'dummy-tok-r88.sig\'&t=` + oauthPrefix + `%2EdummyOAuthR88%5F012345`)
				if strings.Contains(red, "dummy-tok-r88") || strings.Contains(red, ".sig") || strings.Contains(red, "dummyOAuthR88") {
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

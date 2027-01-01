package crypto

import (
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestVaultHardenR83_RedactEscapedQuotedSessionCookies(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		leaked   []string
		expected []string
	}{
		{
			name:     "json escaped double-quoted session cookie redacted",
			input:    `{"cookie":"shelfbox_session=\"dummy-sess-r83-json.sig\"","next":"ok"}`,
			leaked:   []string{"dummy-sess-r83-json", ".sig"},
			expected: []string{`{"cookie":"shelfbox_session=[REDACTED_SESSION]","next":"ok"}`},
		},
		{
			name:     "unclosed json escaped session cookie redacted",
			input:    `err="bad cookie shelfbox_session=\"dummy-sess-r83-open; Path=/"`,
			leaked:   []string{"dummy-sess-r83-open"},
			expected: []string{`err="bad cookie shelfbox_session=[REDACTED_SESSION]; Path=/"`},
		},
		{
			name:     "double-quoted session cookie with escaped inner quote redacted",
			input:    `Set-Cookie: shelfbox_session="dummy-sess-r83\"tail"; Path=/`,
			leaked:   []string{"dummy-sess-r83", "tail"},
			expected: []string{`Set-Cookie: shelfbox_session=[REDACTED_SESSION]; Path=/`},
		},
		{
			name:     "percent-encoded eq with json escaped cookie redacted",
			input:    `{"q":"shelfbox_session%3D\"dummy-sess-r83-pct.sig\""}`,
			leaked:   []string{"dummy-sess-r83-pct", ".sig"},
			expected: []string{`{"q":"shelfbox_session=[REDACTED_SESSION]"}`},
		},
		{
			name:     "empty json escaped session cookie untouched",
			input:    `{"cookie":"shelfbox_session=\"\""}`,
			expected: []string{`{"cookie":"shelfbox_session=\"\""}`},
		},
		{
			name:     "empty double-quoted session cookie remains untouched",
			input:    `Set-Cookie: shelfbox_session=""; Path=/`,
			expected: []string{`Set-Cookie: shelfbox_session=""; Path=/`},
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

func TestVaultHardenR83_ConcurrentRace(t *testing.T) {
	v, err := NewKeyVault("dummy-vault-secret-r83-at-least-32-bytes!", true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			uid := fmt.Sprintf("tenant-r83:%d", id)
			plain := fmt.Sprintf("dummy-secret-r83-item-%02d", id)
			for j := 0; j < 20; j++ {
				ct, err := v.Encrypt(uid, "vault-r83", plain)
				if err != nil {
					errCh <- err
					return
				}
				if got, err := v.Decrypt(uid, "vault-r83", ct); err != nil || got != plain {
					errCh <- fmt.Errorf("Decrypt = (%q, %v)", got, err)
					return
				}
				red := RedactSecrets(`{"cookie":"shelfbox_session=\"dummy-tok-r83.sig\""}`)
				if strings.Contains(red, "dummy-tok-r83") || strings.Contains(red, ".sig") {
					errCh <- fmt.Errorf("RedactSecrets leaked cookie: %q", red)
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

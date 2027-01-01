package crypto

import (
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestVaultHardenR73_RedactQuotedCookiesEncodedBearerAndRefreshToken(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		leaked   []string
		expected []string
	}{
		{
			name:     "double-quoted session cookie redacted",
			input:    `Set-Cookie: shelfbox_session="dummy-sess-r73-dq.sig"; Path=/; HttpOnly`,
			leaked:   []string{"dummy-sess-r73-dq", ".sig"},
			expected: []string{"Set-Cookie: shelfbox_session=[REDACTED_SESSION]; Path=/; HttpOnly"},
		},
		{
			name:     "single-quoted session cookie redacted",
			input:    "Cookie: shelfbox_session='dummy-sess-r73-sq.sig'; other=1",
			leaked:   []string{"dummy-sess-r73-sq", ".sig"},
			expected: []string{"Cookie: shelfbox_session=[REDACTED_SESSION]; other=1"},
		},
		{
			name:     "unclosed double-quoted session cookie redacted",
			input:    `err=shelfbox_session="dummy-sess-r73-open; next=ok`,
			leaked:   []string{"dummy-sess-r73-open"},
			expected: []string{"err=shelfbox_session=[REDACTED_SESSION]; next=ok"},
		},
		{
			name:     "angle-bracket delimiter preserved for session cookie",
			input:    "ctx=<shelfbox_session=dummy-sess-r73-angle> done",
			leaked:   []string{"dummy-sess-r73-angle"},
			expected: []string{"ctx=<shelfbox_session=[REDACTED_SESSION]> done"},
		},
		{
			name:     "empty quoted session cookie untouched",
			input:    `Set-Cookie: shelfbox_session=""; Path=/`,
			expected: []string{`Set-Cookie: shelfbox_session=""; Path=/`},
		},
		{
			name:     "percent-encoded urlsafe bearer token redacted completely",
			input:    "url=https://example.com/ws?auth=Bearer%20dummyTokR73_12%2Dmid%5Fsub%2Eend%7Efin%3D&mode=live",
			leaked:   []string{"dummyTokR73_12", "%2Dmid", "%5Fsub", "%2Eend", "%7Efin", "%3D"},
			expected: []string{"auth=Bearer [REDACTED_TOKEN]&mode=live"},
		},
		{
			name:     "percent-encoded refresh token redacted",
			input:    "q=refresh=1%2F%2F04dummyRefreshR73%5F1234567890%2Dxyz&ok=1",
			leaked:   []string{"04dummyRefreshR73", "1234567890", "%2Dxyz"},
			expected: []string{"q=refresh=[REDACTED_TOKEN]&ok=1"},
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

func TestVaultHardenR73_ConcurrentRace(t *testing.T) {
	v, err := NewKeyVault("dummy-vault-secret-r73-at-least-32-bytes!", true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			uid := fmt.Sprintf("tenant-r73:%d", id)
			plain := fmt.Sprintf("dummy-secret-r73-item-%02d", id)
			for j := 0; j < 20; j++ {
				ct, err := v.Encrypt(uid, "vault-r73", plain)
				if err != nil {
					errCh <- err
					return
				}
				if got, err := v.Decrypt(uid, "vault-r73", ct); err != nil || got != plain {
					errCh <- fmt.Errorf("Decrypt = (%q, %v)", got, err)
					return
				}
				red := RedactSecrets(`Set-Cookie: shelfbox_session="dummy-s-r73"; auth=Bearer%20dummyTokR73_12%2Dtail%5Fend&r=1%2F%2F04dummyRefR73_1234567890`)
				if strings.Contains(red, "dummy-s-r73") || strings.Contains(red, "dummyTokR73") || strings.Contains(red, "%2Dtail") || strings.Contains(red, "04dummyRefR73") {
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

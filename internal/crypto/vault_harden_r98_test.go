package crypto

import (
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestVaultHardenR98_RedactPercentEncodedDelimiters(t *testing.T) {
	dummyBearer := "dummyBearerTokR98_0123456789abcdef"
	dummySess := "dummySessValR98.0123456789abcdef"

	cases := []struct {
		name   string
		input  string
		leaked []string
		want   string
	}{
		{
			name:   "bearer after percent-encoded header space",
			input:  "Authorization%3A%20Bearer%20" + dummyBearer + "&ok=1",
			leaked: []string{dummyBearer},
			want:   "Authorization%3A%20Bearer [REDACTED_TOKEN]&ok=1",
		},
		{
			name:   "bearer with percent-encoded tab separator",
			input:  "Authorization%3a%09Bearer%09" + dummyBearer,
			leaked: []string{dummyBearer},
			want:   "Authorization%3a%09Bearer [REDACTED_TOKEN]",
		},
		{
			name:   "session cookie after percent-encoded space",
			input:  "Cookie%3A%20shelfbox_session%3D" + dummySess + "&ok=1",
			leaked: []string{dummySess},
			want:   "Cookie%3A%20shelfbox_session=[REDACTED_SESSION]&ok=1",
		},
		{
			name:   "session cookie after percent-encoded semicolon",
			input:  "a=1%3Bshelfbox_session%3d" + dummySess + ";ok=1",
			leaked: []string{dummySess},
			want:   "a=1%3Bshelfbox_session=[REDACTED_SESSION];ok=1",
		},
		{
			name:   "session cookie after percent-encoded ampersand",
			input:  "x=1%26shelfbox_session=" + dummySess + "&ok=1",
			leaked: []string{dummySess},
			want:   "x=1%26shelfbox_session=[REDACTED_SESSION]&ok=1",
		},
		{
			name:  "non-delimiter identifier prefix not falsely matched",
			input: "myBearer " + dummyBearer + " fake_shelfbox_session=keep",
			want:  "myBearer " + dummyBearer + " fake_shelfbox_session=keep",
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
			if got != tc.want {
				t.Errorf("RedactSecrets(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestVaultHardenR98_ConcurrentRace(t *testing.T) {
	v, err := NewKeyVault("dummy-vault-secret-r98-at-least-32-bytes!", true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}
	dummyBearer := "dummyBearerRaceR98_0123456789abcdef"
	dummySess := "dummySessRaceR98.0123456789abcdef"

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			uid := fmt.Sprintf("tenant-r98:%d", id)
			plain := fmt.Sprintf("dummy-secret-r98-item-%02d", id)
			for j := 0; j < 20; j++ {
				ct, err := v.Encrypt(uid, "vault-r98", plain)
				if err != nil {
					errCh <- err
					return
				}
				if got, err := v.Decrypt(uid, "vault-r98", ct); err != nil || got != plain {
					errCh <- fmt.Errorf("Decrypt = (%q, %v)", got, err)
					return
				}
				red := RedactSecrets("Authorization%3A%20Bearer%20" + dummyBearer + "%3Bshelfbox_session%3D" + dummySess)
				if strings.Contains(red, dummyBearer) || strings.Contains(red, dummySess) {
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

package crypto

import (
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestVaultHardenR103_NewKeyVaultAndFingerprint(t *testing.T) {
	baseSecret := "dummy-vault-secret-r103-at-least-32-bytes!"
	cases := []struct {
		name    string
		secret  string
		wantErr string
	}{
		{
			name:    "invalid utf8 rejected",
			secret:  baseSecret + "\xff",
			wantErr: "invalid UTF-8",
		},
		{
			name:    "leading nbsp rejected",
			secret:  "\u00a0" + baseSecret,
			wantErr: "invalid whitespace",
		},
		{
			name:    "trailing em space rejected",
			secret:  baseSecret + "\u2003",
			wantErr: "invalid whitespace",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewKeyVault(tc.secret, true); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("NewKeyVault(%q) err = %v, want substring %q", tc.secret, err, tc.wantErr)
			}
			if _, err := NewKeyVault(tc.secret, false); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("NewKeyVault optional(%q) err = %v, want substring %q", tc.secret, err, tc.wantErr)
			}
		})
	}

	if fp := Fingerprint("dummykey\xff1234"); fp != "" {
		t.Fatalf("Fingerprint invalid UTF-8 = %q, want empty", fp)
	}
	if fp := Fingerprint("dummykey\x001234"); fp != "" {
		t.Fatalf("Fingerprint control char = %q, want empty", fp)
	}
	if fp := Fingerprint("  dummykey1234  "); fp != "dumm…1234" {
		t.Fatalf("Fingerprint valid = %q, want %q", fp, "dumm…1234")
	}
}

func TestVaultHardenR103_RedactAdditionalPercentDelimiters(t *testing.T) {
	dummyBearer := "dummyBearerTokR103_0123456789abcdef"
	dummySess := "dummySessValR103.0123456789abcdef"

	cases := []struct {
		name   string
		input  string
		leaked []string
		want   string
	}{
		{
			name:   "bearer after percent-encoded open paren",
			input:  "hdr%28Bearer%20" + dummyBearer + ")",
			leaked: []string{dummyBearer},
			want:   "hdr%28Bearer [REDACTED_TOKEN])",
		},
		{
			name:   "bearer after percent-encoded question mark",
			input:  "q%3FBearer+" + dummyBearer + "&ok=1",
			leaked: []string{dummyBearer},
			want:   "q%3FBearer [REDACTED_TOKEN]&ok=1",
		},
		{
			name:   "session cookie after percent-encoded question mark",
			input:  "url%3Fshelfbox_session%3D" + dummySess + "&ok=1",
			leaked: []string{dummySess},
			want:   "url%3Fshelfbox_session=[REDACTED_SESSION]&ok=1",
		},
		{
			name:   "session cookie after percent-encoded greater-than",
			input:  "tag%3Eshelfbox_session=" + dummySess + ";ok=1",
			leaked: []string{dummySess},
			want:   "tag%3Eshelfbox_session=[REDACTED_SESSION];ok=1",
		},
		{
			name:  "identifier prefix still untouched",
			input: "notBearer " + dummyBearer + " my_shelfbox_session=keep",
			want:  "notBearer " + dummyBearer + " my_shelfbox_session=keep",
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

func TestVaultHardenR103_ConcurrentRace(t *testing.T) {
	v, err := NewKeyVault("dummy-vault-secret-r103-at-least-32-bytes!", true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}
	dummyBearer := "dummyBearerRaceR103_0123456789abcdef"
	dummySess := "dummySessRaceR103.0123456789abcdef"

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			uid := fmt.Sprintf("tenant-r103:%d", id)
			plain := fmt.Sprintf("dummy-secret-r103-item-%02d", id)
			for j := 0; j < 20; j++ {
				ct, err := v.Encrypt(uid, "vault-r103", plain)
				if err != nil {
					errCh <- err
					return
				}
				if got, err := v.Decrypt(uid, "vault-r103", ct); err != nil || got != plain {
					errCh <- fmt.Errorf("Decrypt = (%q, %v)", got, err)
					return
				}
				if fp := Fingerprint(plain + "\xff"); fp != "" {
					errCh <- fmt.Errorf("Fingerprint invalid UTF-8 = %q", fp)
					return
				}
				red := RedactSecrets("q%3FBearer%20" + dummyBearer + "%3Fshelfbox_session%3D" + dummySess)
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

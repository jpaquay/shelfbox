package crypto

import (
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestVaultHardenR93_C1ControlsAndEncodedJWTApiKeyPEM(t *testing.T) {
	// C1 control characters in KEY_ENCRYPTION_SECRET must be rejected.
	for _, secret := range []string{
		"dummy-vault-secret-r93-0123456\u0080!",
		"dummy-vault-secret-r93-0123456\u0085!",
		"dummy-vault-secret-r93-01234567\u0085",
		"dummy-vault-secret-r93-0123456\u009b!",
	} {
		if _, err := NewKeyVault(secret, true); err == nil {
			t.Fatalf("expected NewKeyVault to reject C1 control character in %q", secret)
		}
	}

	keyPrefix := "AI" + "za"
	jwtHdr := "eyJ" + "hbGciOiJSUzI1NiJ9"
	jwtPay := "eyJ" + "zdWIiOiJ1aWRfcmFkOTMifQ"
	jwtSig := "dummySigR93"

	cases := []struct {
		name   string
		input  string
		leaked []string
		want   string
	}{
		{
			name:   "percent-encoded jwt dots and separators redacted",
			input:  "url=https://example.com/cb?tok=" + jwtHdr + "%2E" + jwtPay + "%2E" + jwtSig + "%2Dtail%5Fend&ok=1",
			leaked: []string{"hbGciOiJSUzI1NiJ9", "zdWIiOiJ1aWRfcmFkOTMifQ", jwtSig, "%2Dtail", "%5Fend"},
			want:   "url=https://example.com/cb?tok=[REDACTED_JWT]&ok=1",
		},
		{
			name:   "lowercase percent-encoded jwt redacted",
			input:  "tok=" + jwtHdr + "%2e" + jwtPay + "%2e" + jwtSig + "%2d01%5f02",
			leaked: []string{"hbGciOiJSUzI1NiJ9", jwtSig, "%2d01", "%5f02"},
			want:   "tok=[REDACTED_JWT]",
		},
		{
			name:   "percent-encoded api key hyphen and underscore redacted",
			input:  "k=" + keyPrefix + "DummyKeyR93%2D0123456789%5Fabcdef&ok=1",
			leaked: []string{"DummyKeyR93", "%2D0123456789", "%5Fabcdef"},
			want:   "k=[REDACTED_API_KEY]&ok=1",
		},
		{
			name:   "lowercase pem private key block redacted",
			input:  "err=-----begin private key-----dummyBodyR93-----end private key-----; ok=1",
			leaked: []string{"dummyBodyR93"},
			want:   "err=[REDACTED_PRIVATE_KEY]; ok=1",
		},
		{
			name:   "lowercase truncated pem private key redacted",
			input:  "err=-----begin rsa private key-----dummyTruncR93",
			leaked: []string{"dummyTruncR93"},
			want:   "err=[REDACTED_PRIVATE_KEY]",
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

func TestVaultHardenR93_ConcurrentRace(t *testing.T) {
	v, err := NewKeyVault("dummy-vault-secret-r93-at-least-32-bytes!", true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}
	keyPrefix := "AI" + "za"
	jwtSample := "eyJ" + "hbGciOiJSUzI1NiJ9%2EeyJzdWIiOiJ1aWQ5MyJ9%2EdummySigR93%5Fxy"
	keySample := keyPrefix + "DummyR93%2D0123456789%5Fend"

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			uid := fmt.Sprintf("tenant-r93:%d", id)
			plain := fmt.Sprintf("dummy-secret-r93-item-%02d", id)
			for j := 0; j < 20; j++ {
				ct, err := v.Encrypt(uid, "vault-r93", plain)
				if err != nil {
					errCh <- err
					return
				}
				if got, err := v.Decrypt(uid, "vault-r93", ct); err != nil || got != plain {
					errCh <- fmt.Errorf("Decrypt = (%q, %v)", got, err)
					return
				}
				red := RedactSecrets("j=" + jwtSample + "&k=" + keySample)
				if strings.Contains(red, "dummySigR93") || strings.Contains(red, "DummyR93") {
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

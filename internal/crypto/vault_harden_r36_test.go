package crypto

import (
	"encoding/base64"
	"fmt"
	"strings"
	"sync"
	"testing"
)

const r36Base64Alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"

func TestKeyVaultHardenR36_StrictBase64RejectsNonCanonicalBits(t *testing.T) {
	v, err := NewKeyVault("dummy-vault-secret-r36-at-least-32-bytes", true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}

	cases := []struct {
		name      string
		uid       string
		purpose   string
		plaintext string
		prefix    string
	}{
		{"v2 1-byte plaintext", "user-r36", "purpose-r36", "x", EncPrefixV2},
		{"v2 3-byte plaintext", "user-r36", "purpose-r36", "xyz", EncPrefixV2},
		{"v3 1-byte plaintext", "user:r36", "purpose:r36", "x", EncPrefixV3},
		{"v3 3-byte plaintext", "user:r36", "purpose:r36", "xyz", EncPrefixV3},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			enc, err := v.Encrypt(tc.uid, tc.purpose, tc.plaintext)
			if err != nil {
				t.Fatalf("Encrypt: %v", err)
			}
			if !strings.HasPrefix(enc, tc.prefix) {
				t.Fatalf("got prefix mismatch: %q (want %q)", enc, tc.prefix)
			}
			// Canonical ciphertext decrypts cleanly.
			got, err := v.Decrypt(tc.uid, tc.purpose, enc)
			if err != nil || got != tc.plaintext {
				t.Fatalf("Decrypt canonical: got (%q, %v), want (%q, nil)", got, err, tc.plaintext)
			}

			// Flip the lowest unused bit of the final RawStdEncoding character.
			encoded := strings.TrimPrefix(enc, tc.prefix)
			last := encoded[len(encoded)-1]
			idx := strings.IndexByte(r36Base64Alphabet, last)
			if idx < 0 {
				t.Fatalf("unexpected base64 char %q", last)
			}
			malleated := tc.prefix + encoded[:len(encoded)-1] + string(r36Base64Alphabet[idx^1])
			if _, err := v.Decrypt(tc.uid, tc.purpose, malleated); err == nil {
				t.Fatalf("expected strict base64 rejection for non-canonical ciphertext %q", malleated)
			}
		})
	}
}

func TestKeyVaultHardenR36_NilAndZeroValueVaultBoundaries(t *testing.T) {
	var nilVault *KeyVault
	if got, err := nilVault.Encrypt("u", "p", "dummy-key-r36"); err != nil || got != "dummy-key-r36" {
		t.Fatalf("nil Encrypt: got (%q, %v)", got, err)
	}
	if got, err := nilVault.Decrypt("u", "p", "dummy-key-r36"); err != nil || got != "dummy-key-r36" {
		t.Fatalf("nil Decrypt plaintext: got (%q, %v)", got, err)
	}
	for _, prefix := range []string{EncPrefixV1, EncPrefixV2, EncPrefixV3} {
		tok := prefix + base64.RawStdEncoding.EncodeToString(make([]byte, 32))
		if _, err := nilVault.Decrypt("u", "p", tok); err == nil {
			t.Fatalf("nil Decrypt(%s): expected error", prefix)
		}
	}

	// Zeroed keyV2 with non-zero keyV1: v2/v3 must fail closed, v1 remains distinct.
	partial := &KeyVault{hasKey: true, Required: true}
	partial.keyV1[0] = 0x42
	if _, err := partial.Encrypt("u", "p", "dummy-key-r36"); err == nil {
		t.Fatal("partial vault Encrypt: expected error for zero keyV2")
	}
	for _, prefix := range []string{EncPrefixV2, EncPrefixV3} {
		tok := prefix + base64.RawStdEncoding.EncodeToString(make([]byte, 32))
		if _, err := partial.Decrypt("u", "p", tok); err == nil {
			t.Fatalf("partial vault Decrypt(%s): expected error for zero keyV2", prefix)
		}
	}
}

func TestKeyVaultHardenR36_ConcurrentV2V3AndStrictDecryptRace(t *testing.T) {
	v, err := NewKeyVault("dummy-vault-secret-r36-concurrent-test-key", true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 16)
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			uid := fmt.Sprintf("user-r36-%d", id)
			purpose := "api-key"
			if id%2 == 0 {
				uid = fmt.Sprintf("ns:%d:user", id)
				purpose = "scope:key"
			}
			plain := fmt.Sprintf("dummy-key-r36-%02d", id)

			for i := 0; i < 15; i++ {
				enc, encErr := v.Encrypt(uid, purpose, plain)
				if encErr != nil {
					errCh <- fmt.Errorf("Encrypt(%d,%d): %w", id, i, encErr)
					return
				}
				got, decErr := v.Decrypt(uid, purpose, enc)
				if decErr != nil || got != plain {
					errCh <- fmt.Errorf("Decrypt(%d,%d): got=%q want=%q err=%v", id, i, got, plain, decErr)
					return
				}
				// Cross-tenant decrypt must fail.
				if _, xErr := v.Decrypt(uid+"-other", purpose, enc); xErr == nil {
					errCh <- fmt.Errorf("cross-tenant Decrypt(%d,%d) succeeded unexpectedly", id, i)
					return
				}
				_ = NeedsReencrypt(enc)
				_ = Fingerprint(plain)
				_ = RedactSecrets("Bearer dummy-token-value-r36-0123456789")
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}

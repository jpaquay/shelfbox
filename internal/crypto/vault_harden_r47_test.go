package crypto

import (
	"encoding/base64"
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestVaultHardenR47_NilAndZeroKeyFailClosed(t *testing.T) {
	var nilVault *KeyVault
	if got, err := nilVault.Encrypt("user-r47", "purpose-r47", "   "); err != nil || got != "" {
		t.Fatalf("nil Encrypt whitespace: got (%q, %v), want (\"\", nil)", got, err)
	}
	if got, err := nilVault.Encrypt("user-r47", "purpose-r47", "dummy-key-r47"); err != nil || got != "dummy-key-r47" {
		t.Fatalf("nil Encrypt plain: got (%q, %v), want (\"dummy-key-r47\", nil)", got, err)
	}
	if got, err := nilVault.Decrypt("user-r47", "purpose-r47", "   "); err != nil || got != "" {
		t.Fatalf("nil Decrypt whitespace: got (%q, %v), want (\"\", nil)", got, err)
	}

	// Required vault with zeroed keyV1 must fail closed for EncPrefixV1 ciphertexts.
	v2Only := &KeyVault{hasKey: true, Required: true}
	v2Only.keyV2[0] = 0x55
	fakeV1 := EncPrefixV1 + base64.RawStdEncoding.EncodeToString(make([]byte, 32))
	if _, err := v2Only.Decrypt("user-r47", "purpose-r47", fakeV1); err == nil {
		t.Fatal("expected error decrypting enc:v1: with zeroed keyV1")
	}

	// Required vault must reject unencrypted stored values.
	if _, err := v2Only.Decrypt("user-r47", "purpose-r47", "dummy-key-r47"); err == nil {
		t.Fatal("expected error decrypting plaintext when Required=true")
	}

	// ValidateGeminiKeyFormat rejects dummy placeholder without hitting network.
	if err := ValidateGeminiKeyFormat("dummy-key-r47"); err == nil {
		t.Fatal("expected ValidateGeminiKeyFormat to reject dummy-key-r47")
	}
}

func TestVaultHardenR47_ConcurrentV1V2V3AndHelpersRace(t *testing.T) {
	secret := "dummy-vault-secret-r47-at-least-32-bytes"
	v, err := NewKeyVault(secret, true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}

	// Pre-build a legacy v1 ciphertext to verify concurrent mixed-version decryption.
	legacyV1 := encryptLegacyV1(t, secret, "legacy-user-r47", "purpose-r47", "dummy-key-r47-legacy")
	if !NeedsReencrypt(legacyV1) {
		t.Fatal("expected NeedsReencrypt=true for legacy enc:v1: ciphertext")
	}

	const workers = 16
	const iters = 30
	var wg sync.WaitGroup
	errCh := make(chan error, workers*2)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			uid := fmt.Sprintf("user-r47-%02d", id)
			purpose := "api-key"
			wantPrefix := EncPrefixV2
			if id%2 == 0 {
				uid = fmt.Sprintf("ns:%d:user", id)
				purpose = "scope:key"
				wantPrefix = EncPrefixV3
			}
			plain := fmt.Sprintf("dummy-key-r47-%02d", id)

			for i := 0; i < iters; i++ {
				enc, encErr := v.Encrypt(uid, purpose, plain)
				if encErr != nil {
					errCh <- fmt.Errorf("Encrypt(%d,%d): %w", id, i, encErr)
					return
				}
				if !strings.HasPrefix(enc, wantPrefix) {
					errCh <- fmt.Errorf("Encrypt(%d,%d): got unexpected prefix in %q (want %s)", id, i, enc, wantPrefix)
					return
				}
				if NeedsReencrypt(enc) {
					errCh <- fmt.Errorf("NeedsReencrypt(%s) returned true unexpectedly", wantPrefix)
					return
				}

				got, decErr := v.Decrypt(uid, purpose, enc)
				if decErr != nil || got != plain {
					errCh <- fmt.Errorf("Decrypt(%d,%d): got=(%q,%v), want=%q", id, i, got, decErr, plain)
					return
				}
				// Cross-purpose isolation must fail closed.
				if _, xErr := v.Decrypt(uid, purpose+"-other", enc); xErr == nil {
					errCh <- fmt.Errorf("cross-purpose Decrypt(%d,%d) succeeded", id, i)
					return
				}
				// Legacy v1 remains decryptable concurrently.
				legGot, legErr := v.Decrypt("legacy-user-r47", "purpose-r47", legacyV1)
				if legErr != nil || legGot != "dummy-key-r47-legacy" {
					errCh <- fmt.Errorf("legacy Decrypt(%d,%d): got=(%q,%v)", id, i, legGot, legErr)
					return
				}

				if fp := Fingerprint(plain); fp == "" {
					errCh <- fmt.Errorf("Fingerprint(%q) returned empty string", plain)
					return
				}
				redacted := RedactSecrets("Bearer dummy-key-r47-token-0123456789 shelfbox_session=dummy-sess-r47")
				if strings.Contains(redacted, "dummy-key-r47-token") || strings.Contains(redacted, "dummy-sess-r47") {
					errCh <- fmt.Errorf("RedactSecrets leaked token/cookie: %q", redacted)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}

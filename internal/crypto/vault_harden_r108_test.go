package crypto

import (
	"strings"
	"sync"
	"testing"
)

func TestVaultHardenR108Edges(t *testing.T) {
	vaultSecret := "dummy-vault-secret-r108-at-least-32-bytes!"
	vault, err := NewKeyVault(vaultSecret, true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}

	uid := "uid-r108"
	purpose := "vault-r108"
	plaintext := "sensitive-r108-data"
	ciphertext, err := vault.Encrypt(uid, purpose, plaintext)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}

	decrypted, err := vault.Decrypt(uid, purpose, ciphertext)
	if err != nil {
		t.Fatalf("Decrypt: %v", err)
	}
	if decrypted != plaintext {
		t.Fatalf("Decrypt = %q, want %q", decrypted, plaintext)
	}

	fp := Fingerprint("dummy-key-r108-1234")
	if fp == "" {
		t.Fatal("expected non-empty fingerprint")
	}

	redacted := RedactSecrets("token Bearer dummy-bearer-r108_0123456789abcdef leaked")
	if !strings.Contains(redacted, "[REDACTED_TOKEN]") {
		t.Fatalf("RedactSecrets failed to redact: %q", redacted)
	}
}

func TestVaultHardenR108ConcurrentRace(t *testing.T) {
	vaultSecret := "dummy-vault-secret-r108-at-least-32-bytes!"
	vault, err := NewKeyVault(vaultSecret, true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				uid := "user-r108-race"
				purpose := "vault-race"
				pt := "data-r108-race"
				ct, err := vault.Encrypt(uid, purpose, pt)
				if err != nil {
					continue
				}
				dec, err := vault.Decrypt(uid, purpose, ct)
				if err != nil || dec != pt {
					t.Errorf("vault encrypt/decrypt race error: %v (dec=%q)", err, dec)
				}
				_ = Fingerprint("key-r108-race")
				_ = RedactSecrets("Bearer dummy-token-r108")
			}
		}(i)
	}
	wg.Wait()
}

package crypto

import (
	"strings"
	"sync"
	"testing"
)

func r8SyntheticKey(n int) string {
	prefix := strings.Repeat("A", 1) + strings.Repeat("I", 1) + strings.Repeat("z", 1) + strings.Repeat("a", 1)
	return prefix + strings.Repeat("K", n)
}

func TestCryptoEdgesR8_ValidationAndFingerprint(t *testing.T) {
	validKey := r8SyntheticKey(35)
	if err := ValidateGeminiKeyFormat(validKey); err != nil {
		t.Errorf("expected valid key format: %v", err)
	}

	fp := Fingerprint(validKey)
	if fp == "" {
		t.Errorf("expected non-empty fingerprint")
	}

	// Test concurrent validation and fingerprinting under -race
	var wg sync.WaitGroup
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func(length int) {
			defer wg.Done()
			k := r8SyntheticKey(length)
			_ = ValidateGeminiKeyFormat(k)
			_ = Fingerprint(k)
			_ = RedactSecrets(strings.Repeat("T", 10) + " " + k)
		}(25 + i%20)
	}
	wg.Wait()
}

func TestCryptoEdgesR8_KeyVaultConcurrencyAndAAD(t *testing.T) {
	secret := strings.Repeat("s", MinVaultSecretBytes)
	vault, err := NewKeyVault(secret, true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}

	uid := strings.Repeat("u", 10)
	purpose := strings.Repeat("p", 10)
	plaintext := r8SyntheticKey(30)

	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			u := uid + string(rune('0'+idx%10))
			p := purpose + string(rune('0'+idx%10))
			ct, err := vault.Encrypt(u, p, plaintext)
			if err != nil {
				t.Errorf("encrypt err: %v", err)
				return
			}
			pt, err := vault.Decrypt(u, p, ct)
			if err != nil || pt != plaintext {
				t.Errorf("decrypt err/mismatch: pt=%q err=%v", pt, err)
			}
		}(i)
	}
	wg.Wait()
}

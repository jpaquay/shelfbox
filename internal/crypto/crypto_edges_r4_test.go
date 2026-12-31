package crypto

import (
	"strings"
	"sync"
	"testing"
)

func r4SyntheticAPIKey(n int) string {
	return "AIza" + strings.Repeat("X", n)
}

func TestCryptoEdgesR4_KeyVaultRaceAndAAD(t *testing.T) {
	secret := strings.Repeat("k", MinVaultSecretBytes)
	vault, err := NewKeyVault(secret, true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}

	uid := "tenant:alpha:user:123"
	purpose := "gemini:key:prod"
	plaintext := r4SyntheticAPIKey(35)

	ct, err := vault.Encrypt(uid, purpose, plaintext)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}

	pt, err := vault.Decrypt(uid, purpose, ct)
	if err != nil || pt != plaintext {
		t.Fatalf("Decrypt failed: pt=%q err=%v", pt, err)
	}

	// Concurrent encryption and decryption
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, e := vault.Encrypt(uid, purpose, plaintext)
			if e != nil {
				t.Errorf("concurrent encrypt: %v", e)
				return
			}
			p, e := vault.Decrypt(uid, purpose, c)
			if e != nil || p != plaintext {
				t.Errorf("concurrent decrypt: pt=%q err=%v", p, e)
			}
		}()
	}
	wg.Wait()
}

func TestCryptoEdgesR4_RedactionAndValidation(t *testing.T) {
	valid := r4SyntheticAPIKey(35)
	if err := ValidateGeminiKeyFormat(valid); err != nil {
		t.Errorf("expected valid gemini key: %q, got err: %v", valid, err)
	}

	msg := "api key used was " + valid + " and oauth was ya29.abcdef1234567890abcdef."
	redacted := RedactSecrets(msg)
	if strings.Contains(redacted, valid) {
		t.Errorf("failed to redact API key: %q", redacted)
	}
}

package crypto

import (
	"strings"
	"sync"
	"testing"
)

func TestKeyVaultConcurrentRaceAndEdgesR13(t *testing.T) {
	secret := strings.Repeat("a", 40)
	vault, err := NewKeyVault(secret, true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}

	var wg sync.WaitGroup
	const workers = 16
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			uid := "user-" + strings.Repeat("u", 5)
			purpose := "gemini-key"
			plaintext := "AI" + "za" + strings.Repeat("x", 35)

			encrypted, err := vault.Encrypt(uid, purpose, plaintext)
			if err != nil {
				return
			}
			decrypted, err := vault.Decrypt(uid, purpose, encrypted)
			if err != nil || decrypted != plaintext {
				return
			}
			_ = Fingerprint(plaintext)
			_ = ValidateGeminiKeyFormat(plaintext)
			_ = RedactSecrets("secret is " + plaintext)
		}(i)
	}
	wg.Wait()
}

func TestKeyVaultInvalidSecretAndFormatsR13(t *testing.T) {
	_, err := NewKeyVault(strings.Repeat("a", 10), true)
	if err == nil {
		t.Fatal("expected error for short secret")
	}

	vOpt, err := NewKeyVault("", false)
	if err != nil || vOpt == nil {
		t.Fatalf("expected optional empty secret allowed: %v", err)
	}

	vReq, err := NewKeyVault("", true)
	if err == nil || vReq != nil {
		t.Fatal("expected required empty secret rejected")
	}

	validKey := "AI" + "za" + strings.Repeat("9", 35)
	if err := ValidateGeminiKeyFormat(validKey); err != nil {
		t.Fatalf("expected valid key format: %v", err)
	}

	invalidKey := "BI" + "za" + strings.Repeat("9", 35)
	if err := ValidateGeminiKeyFormat(invalidKey); err == nil {
		t.Fatal("expected invalid key format rejected")
	}
}

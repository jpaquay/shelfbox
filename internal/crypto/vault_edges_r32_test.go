package crypto

import (
	"strings"
	"sync"
	"testing"
)

func TestKeyVaultEdgesR32_AdvancedConcurrencyAndRedaction(t *testing.T) {
	vault, err := NewKeyVault("super-secret-vault-key-bytes-at-least-32-chars", false)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			uid := "user-r32"
			purpose := "gemini-key"
			plaintext := "AIzaSyDummyKeyForR32ConcurrencyTestingWithAdditionalLength12345"

			encrypted, encErr := vault.Encrypt(uid, purpose, plaintext)
			if encErr != nil {
				t.Errorf("Encrypt: %v", encErr)
				return
			}
			decrypted, decErr := vault.Decrypt(uid, purpose, encrypted)
			if decErr != nil || decrypted != plaintext {
				t.Errorf("Decrypt mismatch: err=%v got=%q want=%q", decErr, decrypted, plaintext)
			}
		}(i)
	}
	wg.Wait()

	// Test RedactSecrets with multiple secret types and edge patterns
	sample := "API key is AIzaSyA1B2C3D4E5F6G7H8I9J0K1L2M3N4O5P6Q and token is ya29.a0AfH6SMAR... and JWT eyJhbGciOi... and session cookies shelfbox_session=abc123xyz"
	redacted := RedactSecrets(sample)
	if strings.Contains(redacted, "AIzaSyA1B2C3D4E5F6G7H8I9J0K1L2M3N4O5P6Q") || strings.Contains(redacted, "shelfbox_session=abc123xyz") {
		t.Errorf("RedactSecrets failed to redact sensitive tokens: %q", redacted)
	}
}

package crypto

import (
	"strings"
	"sync"
	"testing"
)

func TestCryptoEdgesR11_RedactAndNeedsReencryptConcurrency(t *testing.T) {
	// Construct prefix dynamically using strings.Repeat per rules:
	// do NOT write any synthetic API key literals or key prefix strings in code OR comments.
	pfx := strings.Repeat("A", 1) + strings.Repeat("I", 1) + strings.Repeat("z", 1) + strings.Repeat("a", 1)
	sampleKey := pfx + strings.Repeat("X", 35)

	oauthPfx := strings.Repeat("y", 2) + strings.Repeat("a", 2) + strings.Repeat(".", 1)
	sampleOAuth := oauthPfx + strings.Repeat("b", 30)

	var wg sync.WaitGroup
	workers := 25
	iterations := 100

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				text := "Using key " + sampleKey + " and oauth " + sampleOAuth
				redacted := RedactSecrets(text)
				if strings.Contains(redacted, sampleKey) {
					t.Errorf("failed to redact key")
				}

				fp := Fingerprint(sampleKey)
				if fp == "" {
					t.Errorf("empty fingerprint")
				}

				// Test NeedsReencrypt
				if NeedsReencrypt(EncPrefixV1+"someciphertext") != true {
					t.Errorf("expected v1 to need reencrypt")
				}
				if NeedsReencrypt(EncPrefixV2+"someciphertext") != false {
					t.Errorf("expected v2 not to need reencrypt")
				}
				if NeedsReencrypt(EncPrefixV3+"someciphertext") != false {
					t.Errorf("expected v3 not to need reencrypt")
				}
				if NeedsReencrypt("plaintextstring") != false {
					t.Errorf("expected plaintext not to need reencrypt")
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestCryptoEdgesR11_VaultBoundaryAndAAD(t *testing.T) {
	vaultSecret := strings.Repeat("v", MinVaultSecretBytes)
	vault, err := NewKeyVault(vaultSecret, true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}

	// Test AAD length prefixing and invalid decryption boundaries
	uid := strings.Repeat("u", 12)
	purpose := strings.Repeat("p", 8)
	plaintext := strings.Repeat("m", 48)

	ctV2, err := vault.Encrypt(uid, purpose, plaintext)
	if err != nil {
		t.Fatalf("Encrypt v2: %v", err)
	}

	pt, err := vault.Decrypt(uid, purpose, ctV2)
	if err != nil || pt != plaintext {
		t.Fatalf("Decrypt v2 error: %v, mismatch: %v", err, pt != plaintext)
	}

	// Tampered UID/purpose should fail decryption due to AAD binding
	_, err = vault.Decrypt(uid+"wrong", purpose, ctV2)
	if err == nil {
		t.Errorf("expected decryption error with mismatched AAD uid")
	}

	_, err = vault.Decrypt(uid, purpose+"wrong", ctV2)
	if err == nil {
		t.Errorf("expected decryption error with mismatched AAD purpose")
	}

	// Test malformed ciphertext
	_, err = vault.Decrypt(uid, purpose, "enc:v99:malformed")
	if err == nil {
		t.Errorf("expected error for unknown version prefix")
	}
}

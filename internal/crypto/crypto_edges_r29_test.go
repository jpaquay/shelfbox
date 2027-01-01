package crypto

import (
	"strings"
	"testing"
)

func TestKeyVaultInvalidKeyAndDecryptEdgeCases(t *testing.T) {
	v, err := NewKeyVault(strings.Repeat("x", MinVaultSecretBytes), true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}

	// Decrypt with invalid version prefix or unencrypted when required
	if _, err := v.Decrypt("uid", "purpose", "enc:v9:invalid"); err == nil {
		t.Fatal("expected error for unknown prefix")
	}

	// Decrypt valid format with corrupted base64
	if _, err := v.Decrypt("uid", "purpose", EncPrefixV2+"not-valid-base64!!!"); err == nil {
		t.Fatal("expected error for corrupt base64")
	}

	// Decrypt with short ciphertext length than nonce
	if _, err := v.Decrypt("uid", "purpose", EncPrefixV2+"Zm9v"); err == nil {
		t.Fatal("expected error for short ciphertext length")
	}
}

package crypto

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestKeyVaultRemainingBranches(t *testing.T) {
	// Required empty secret fails
	if _, err := NewKeyVault("", true); err == nil {
		t.Fatal("expected error for empty required KEY_ENCRYPTION_SECRET")
	}
	// Short secret fails
	if _, err := NewKeyVault("too-short", false); err == nil {
		t.Fatal("expected error for short KEY_ENCRYPTION_SECRET")
	}

	// Required unconfigured vault refuses Encrypt and plaintext Decrypt
	unconfiguredReq := &KeyVault{Required: true}
	if _, err := unconfiguredReq.Encrypt("u", "p", "secret"); err == nil {
		t.Fatal("expected error encrypting with unconfigured required vault")
	}
	if _, err := unconfiguredReq.Decrypt("u", "p", "plaintext"); err == nil {
		t.Fatal("expected error decrypting plaintext with required vault")
	}
	if _, err := unconfiguredReq.Decrypt("u", "p", EncPrefixV1+"AAAA"); err == nil {
		t.Fatal("expected error decrypting v1 ciphertext with unconfigured vault")
	}
	if _, err := unconfiguredReq.Decrypt("u", "p", EncPrefixV3+"AAAA"); err == nil {
		t.Fatal("expected error decrypting v3 ciphertext with unconfigured vault")
	}

	// Corrupt base64 in v3
	v, err := NewKeyVault(strings.Repeat("v", MinVaultSecretBytes), true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}
	if _, err := v.Decrypt("a:b", "c", EncPrefixV3+"???"); err == nil {
		t.Fatal("expected corrupt v3 base64 error")
	}
	// Short v1 payload
	if _, err := v.Decrypt("u", "p", EncPrefixV1+base64.RawStdEncoding.EncodeToString([]byte("123"))); err == nil {
		t.Fatal("expected short v1 length error")
	}
}

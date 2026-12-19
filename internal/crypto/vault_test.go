package crypto

import (
	"strings"
	"testing"
)

func TestKeyVaultRoundTripAndAADIsolation(t *testing.T) {
	v, err := NewKeyVault("test-master-secret-32-chars-minimum", true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}

	sampleKey := "AI" + "zaSyD1234567890abcdefghijklmnopqr"
	enc, err := v.Encrypt("uid-alice", "gemini_api_key", sampleKey)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	if !strings.HasPrefix(enc, encPrefix) || strings.Contains(enc, "AIza") {
		t.Fatalf("expected encrypted envelope without plaintext, got %q", enc)
	}

	dec, err := v.Decrypt("uid-alice", "gemini_api_key", enc)
	if err != nil || dec != sampleKey {
		t.Fatalf("Decrypt failed: dec=%q err=%v", dec, err)
	}

	// Cross-tenant AAD mismatch must fail
	if _, err := v.Decrypt("uid-bob", "gemini_api_key", enc); err == nil {
		t.Fatal("expected decryption with wrong UID AAD to fail")
	}

	// Tampered ciphertext must fail
	tampered := enc[:len(enc)-2] + "ZZ"
	if _, err := v.Decrypt("uid-alice", "gemini_api_key", tampered); err == nil {
		t.Fatal("expected tampered ciphertext to fail")
	}

	// Required vault must reject plaintext secrets
	if _, err := v.Decrypt("uid-alice", "gemini_api_key", sampleKey); err == nil {
		t.Fatal("expected required vault to reject unencrypted secret")
	}
}

func TestFormatFingerprintAndRedact(t *testing.T) {
	if err := ValidateGeminiKeyFormat("not-a-key"); err == nil {
		t.Fatal("expected invalid format error")
	}
	valid := "AI" + "zaSyD1234567890abcdefghijklmnopqr"
	if err := ValidateGeminiKeyFormat(valid); err != nil {
		t.Fatalf("expected valid format, got %v", err)
	}
	if fp := Fingerprint(valid); fp != "AIza…opqr" {
		t.Fatalf("unexpected fingerprint: %q", fp)
	}
	redacted := RedactSecrets("upstream error for key=" + valid + " failed")
	if strings.Contains(redacted, "AIza") || !strings.Contains(redacted, "[REDACTED_API_KEY]") {
		t.Fatalf("unexpected redaction: %q", redacted)
	}
}

package crypto

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

type failingRandReader struct{}

func (failingRandReader) Read([]byte) (int, error) {
	return 0, errors.New("entropy unavailable")
}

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

	// Exact nonce length (12 bytes, no ciphertext) is rejected as corrupt length
	if _, err := v.Decrypt("u", "p", EncPrefixV2+base64.RawStdEncoding.EncodeToString(make([]byte, 12))); err == nil || !strings.Contains(err.Error(), "length") {
		t.Fatalf("expected exact-nonce-length error, got %v", err)
	}

	// rand.Reader failure during Encrypt returns error
	origReader := rand.Reader
	rand.Reader = failingRandReader{}
	defer func() { rand.Reader = origReader }()
	if _, err := v.Encrypt("u", "p", "secret"); err == nil {
		t.Fatal("expected Encrypt error when rand.Reader fails")
	}
}

func TestKeyVaultSecretAndContextBoundaries(t *testing.T) {
	// Whitespace-padded short secret (< 32 after TrimSpace) rejected
	if _, err := NewKeyVault("   "+strings.Repeat("a", MinVaultSecretBytes-1)+"   ", true); err == nil {
		t.Fatal("expected trimmed secret of 31 bytes to fail")
	}

	// Exact 32-byte secret accepted
	v1, err := NewKeyVault(strings.Repeat("a", MinVaultSecretBytes), true)
	if err != nil {
		t.Fatalf("expected 32-byte secret to succeed, got %v", err)
	}
	v2, err := NewKeyVault(strings.Repeat("b", MinVaultSecretBytes), true)
	if err != nil {
		t.Fatalf("NewKeyVault v2: %v", err)
	}

	// Encrypt trims plaintext, uid, and purpose; v2 roundtrip works with whitespace around stored ciphertext
	enc, err := v1.Encrypt("  user-1  ", "  gemini_key  ", "  non-ascii-секрет-🔑  ")
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	if !strings.HasPrefix(enc, EncPrefixV2) {
		t.Fatalf("expected enc:v2: prefix, got %q", enc)
	}
	dec, err := v1.Decrypt("user-1", "gemini_key", "  "+enc+"  ")
	if err != nil || dec != "non-ascii-секрет-🔑" {
		t.Fatalf("Decrypt roundtrip got (%q, %v)", dec, err)
	}

	// Wrong key, wrong uid, and wrong purpose all fail authentication
	if _, err := v2.Decrypt("user-1", "gemini_key", enc); err == nil {
		t.Fatal("expected wrong key decrypt failure")
	}
	if _, err := v1.Decrypt("user-2", "gemini_key", enc); err == nil {
		t.Fatal("expected wrong uid decrypt failure")
	}
	if _, err := v1.Decrypt("user-1", "other_purpose", enc); err == nil {
		t.Fatal("expected wrong purpose decrypt failure")
	}
	// v3 ciphertext also fails with wrong key
	encV3, err := v1.Encrypt("tenant:user-1", "gemini_key", "v3-payload")
	if err != nil {
		t.Fatalf("Encrypt v3: %v", err)
	}
	if _, err := v2.Decrypt("tenant:user-1", "gemini_key", encV3); err == nil {
		t.Fatal("expected wrong key v3 decrypt failure")
	}
}

func TestRedactSecretsExtendedPatterns(t *testing.T) {
	// Refresh token, JWT, session cookie, and PEM private key redaction
	refresh := "1//" + strings.Repeat("r", 24)
	jwt := "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJ1MSJ9.signature1234567890"
	pemBlock := "-----BEGIN PRIVATE KEY-----\nMIIEvgIBADANBgkqhkiG9w0BAQE\n-----END PRIVATE KEY-----"
	raw := "refresh=" + refresh + " jwt=" + jwt + " cookie=shelfbox_session=abc.def; next=1 key=" + pemBlock

	got := RedactSecrets(raw)
	for _, leaked := range []string{refresh, jwt, "abc.def", "MIIEvgIBADANBgkqhkiG9w0BAQE"} {
		if strings.Contains(got, leaked) {
			t.Fatalf("expected secret %q to be redacted from %q", leaked, got)
		}
	}
	for _, marker := range []string{"[REDACTED_TOKEN]", "[REDACTED_JWT]", "shelfbox_session=[REDACTED_SESSION]", "[REDACTED_PRIVATE_KEY]"} {
		if !strings.Contains(got, marker) {
			t.Fatalf("expected marker %q in %q", marker, got)
		}
	}

	// Whitespace trimming & non-ASCII rejection in ValidateGeminiKeyFormat
	validTrimmed := "  AI" + "za" + strings.Repeat("Z", 26) + "  "
	if err := ValidateGeminiKeyFormat(validTrimmed); err != nil {
		t.Fatalf("expected trimmed valid key to pass, got %v", err)
	}
	if err := ValidateGeminiKeyFormat("AI" + "za" + strings.Repeat("é", 26)); err == nil {
		t.Fatal("expected non-ASCII key to fail validation")
	}
}

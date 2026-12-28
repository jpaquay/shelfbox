package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"strings"
	"testing"
)

func encryptLegacyV1(t *testing.T, secret, uid, purpose, plaintext string) string {
	t.Helper()
	sum := sha256.Sum256([]byte(secret))
	block, err := aes.NewCipher(sum[:])
	if err != nil {
		t.Fatalf("aes.NewCipher: %v", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatalf("cipher.NewGCM: %v", err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		t.Fatalf("rand.Reader: %v", err)
	}
	aad := []byte(strings.TrimSpace(uid) + ":" + strings.TrimSpace(purpose))
	sealed := gcm.Seal(nonce, nonce, []byte(plaintext), aad)
	return EncPrefixV1 + base64.RawStdEncoding.EncodeToString(sealed)
}

func TestKeyVaultRoundTripAndAADIsolation(t *testing.T) {
	const masterSecret = "test-master-secret-32-chars-minimum"
	v, err := NewKeyVault(masterSecret, true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}

	sampleKey := "AI" + "zaSyD1234567890abcdefghijklmnopqr"
	enc, err := v.Encrypt("uid-alice", "gemini_api_key", sampleKey)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	if !strings.HasPrefix(enc, EncPrefixV2) || strings.Contains(enc, "AIza") {
		t.Fatalf("expected enc:v2 ciphertext without plaintext, got %q", enc)
	}
	if NeedsReencrypt(enc) {
		t.Fatal("expected enc:v2 ciphertext not to need re-encryption")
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

func TestKeyVaultMinSecretLengthAndLegacyV1Compatibility(t *testing.T) {
	// Reject empty secret when required
	if _, err := NewKeyVault("", true); err == nil {
		t.Fatal("expected error when secret is empty and required=true")
	}

	// Reject short non-empty secrets (< 32 bytes) regardless of required flag
	shortSecret := strings.Repeat("k", MinVaultSecretBytes-1)
	if _, err := NewKeyVault(shortSecret, true); err == nil {
		t.Fatal("expected error for short secret with required=true")
	}
	if _, err := NewKeyVault(shortSecret, false); err == nil {
		t.Fatal("expected error for short secret with required=false")
	}

	// Optional local vault with empty secret passes plaintext through
	localVault, err := NewKeyVault("", false)
	if err != nil {
		t.Fatalf("NewKeyVault('', false): %v", err)
	}
	if out, err := localVault.Encrypt("u", "p", "plain-val"); err != nil || out != "plain-val" {
		t.Fatalf("expected local plaintext passthrough, got out=%q err=%v", out, err)
	}

	// Backward-compatible decryption of legacy enc:v1: ciphertexts
	masterSecret := strings.Repeat("m", MinVaultSecretBytes)
	v, err := NewKeyVault(masterSecret, true)
	if err != nil {
		t.Fatalf("NewKeyVault(32 bytes): %v", err)
	}
	sampleKey := "AI" + "zaSyLegacyV1Key1234567890abcdefgh"
	legacyEnc := encryptLegacyV1(t, masterSecret, "uid-legacy", "gemini_api_key", sampleKey)
	if !NeedsReencrypt(legacyEnc) {
		t.Fatal("expected enc:v1 ciphertext to report NeedsReencrypt=true")
	}

	dec, err := v.Decrypt("uid-legacy", "gemini_api_key", legacyEnc)
	if err != nil || dec != sampleKey {
		t.Fatalf("expected legacy enc:v1 decrypt to succeed, got dec=%q err=%v", dec, err)
	}
	// Legacy enc:v1 still enforces AAD tenant isolation
	if _, err := v.Decrypt("uid-other", "gemini_api_key", legacyEnc); err == nil {
		t.Fatal("expected legacy enc:v1 decrypt with wrong UID to fail")
	}

	// HKDF key must differ from legacy SHA-256 key (v2 ciphertext cannot be decrypted as v1)
	v2Enc, err := v.Encrypt("uid-legacy", "gemini_api_key", sampleKey)
	if err != nil {
		t.Fatalf("Encrypt v2: %v", err)
	}
	downgraded := EncPrefixV1 + strings.TrimPrefix(v2Enc, EncPrefixV2)
	if _, err := v.Decrypt("uid-legacy", "gemini_api_key", downgraded); err == nil {
		t.Fatal("expected v2 ciphertext with v1 prefix to fail authentication (HKDF key must differ from SHA-256 key)")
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

	oauthRedacted := RedactSecrets("Authorization: Bearer ya" + "29.a0AfH6SMBxYz1234567890abcdef failed")
	if strings.Contains(oauthRedacted, "ya29.") || !strings.Contains(oauthRedacted, "[REDACTED_TOKEN]") {
		t.Fatalf("expected OAuth/Bearer token redaction, got %q", oauthRedacted)
	}

	jwtRedacted := RedactSecrets("id_token=eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJ1aWQifQ.sig1234567890")
	if strings.Contains(jwtRedacted, "eyJhbGci") || !strings.Contains(jwtRedacted, "[REDACTED_JWT]") {
		t.Fatalf("expected JWT redaction, got %q", jwtRedacted)
	}

	refreshRedacted := RedactSecrets("refresh=1//04abcdefGHIJK1234567890")
	if strings.Contains(refreshRedacted, "1//") || !strings.Contains(refreshRedacted, "[REDACTED_TOKEN]") {
		t.Fatalf("expected refresh token redaction, got %q", refreshRedacted)
	}

	cookieRedacted := RedactSecrets("Cookie: shelfbox_session=abc123.def456; other=ok")
	if strings.Contains(cookieRedacted, "abc123.def456") || !strings.Contains(cookieRedacted, "shelfbox_session=[REDACTED_SESSION]") {
		t.Fatalf("expected session cookie redaction, got %q", cookieRedacted)
	}

	pemRedacted := RedactSecrets("key:\n-----BEGIN " + "PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG\n-----END " + "PRIVATE KEY-----")
	if strings.Contains(pemRedacted, "MIIEvQIBADANBgkqhkiG") || !strings.Contains(pemRedacted, "[REDACTED_PRIVATE_KEY]") {
		t.Fatalf("expected PEM key redaction, got %q", pemRedacted)
	}
}

func TestKeyVaultV3LengthPrefixedAADCollisionResistance(t *testing.T) {
	v, err := NewKeyVault(strings.Repeat("z", MinVaultSecretBytes), true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}
	enc, err := v.Encrypt("uid:part", "purpose", "secret-val")
	if err != nil {
		t.Fatalf("Encrypt with colon in uid: %v", err)
	}
	if !strings.HasPrefix(enc, EncPrefixV3) {
		t.Fatalf("expected %s prefix for colon-containing AAD, got %q", EncPrefixV3, enc)
	}
	dec, err := v.Decrypt("uid:part", "purpose", enc)
	if err != nil || dec != "secret-val" {
		t.Fatalf("Decrypt v3 failed: dec=%q err=%v", dec, err)
	}
	if _, err := v.Decrypt("uid", "part:purpose", enc); err == nil {
		t.Fatal("expected length-prefixed AAD to prevent uid/purpose boundary collision")
	}
}

package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"strings"
	"sync"
	"testing"
)

func sealLegacyV1R118(t *testing.T, secret, uid, purpose, plaintext string) string {
	t.Helper()
	key := sha256.Sum256([]byte(secret))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		t.Fatalf("aes.NewCipher: %v", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatalf("cipher.NewGCM: %v", err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		t.Fatalf("rand nonce: %v", err)
	}
	aad := []byte(strings.TrimSpace(uid) + ":" + strings.TrimSpace(purpose))
	sealed := gcm.Seal(nonce, nonce, []byte(plaintext), aad)
	return EncPrefixV1 + base64.RawStdEncoding.EncodeToString(sealed)
}

func TestKeyVaultV3AADAndValidationR118(t *testing.T) {
	secret := "dummy-vault-secret-r118-0123456789abcdef"

	// NewKeyVault validation boundaries.
	if _, err := NewKeyVault("", true); err == nil {
		t.Fatal("expected error for empty secret when required=true")
	}
	if _, err := NewKeyVault("too-short", false); err == nil {
		t.Fatal("expected error for short non-empty secret")
	}
	if _, err := NewKeyVault(secret+"\x00", true); err == nil {
		t.Fatal("expected error for control char in secret")
	}
	if _, err := NewKeyVault(secret+string([]byte{0xff}), true); err == nil {
		t.Fatal("expected error for invalid utf8 in secret")
	}
	if _, err := NewKeyVault("\u00a0"+secret, true); err == nil {
		t.Fatal("expected error for edge unicode space in secret")
	}

	vault, err := NewKeyVault(" \t"+secret+"\r\n ", true)
	if err != nil {
		t.Fatalf("NewKeyVault with trimmed ASCII whitespace: %v", err)
	}
	optVault, err := NewKeyVault("", false)
	if err != nil {
		t.Fatalf("NewKeyVault empty optional: %v", err)
	}

	// Empty plaintext returns empty string without encrypting.
	if ct, eErr := vault.Encrypt("u", "p", "   "); eErr != nil || ct != "" {
		t.Fatalf("Encrypt blank = (%q, %v), want empty nil", ct, eErr)
	}
	if pt, dErr := vault.Decrypt("u", "p", "   "); dErr != nil || pt != "" {
		t.Fatalf("Decrypt blank = (%q, %v), want empty nil", pt, dErr)
	}

	// Optional vault passes plaintext through; required vault rejects plaintext.
	if out, eErr := optVault.Encrypt("u", "p", " plain-r118 "); eErr != nil || out != "plain-r118" {
		t.Fatalf("optional Encrypt = (%q, %v)", out, eErr)
	}
	if out, dErr := optVault.Decrypt("u", "p", " plain-r118 "); dErr != nil || out != "plain-r118" {
		t.Fatalf("optional Decrypt = (%q, %v)", out, dErr)
	}
	if _, dErr := vault.Decrypt("u", "p", "plain-r118"); dErr == nil {
		t.Fatal("required vault must reject unencrypted stored secret")
	}

	// enc:v3 length-prefixed AAD prevents uid/purpose ambiguity collisions.
	ct1, err := vault.Encrypt("a:b", "c", "val-one-r118")
	if err != nil {
		t.Fatalf("Encrypt v3 #1: %v", err)
	}
	ct2, err := vault.Encrypt("a", "b:c", "val-two-r118")
	if err != nil {
		t.Fatalf("Encrypt v3 #2: %v", err)
	}
	if !strings.HasPrefix(ct1, EncPrefixV3) || !strings.HasPrefix(ct2, EncPrefixV3) {
		t.Fatalf("expected enc:v3 prefix for ':' inputs, got %q and %q", ct1, ct2)
	}
	if dec1, dErr := vault.Decrypt("a:b", "c", ct1); dErr != nil || dec1 != "val-one-r118" {
		t.Fatalf("Decrypt v3 #1 = (%q, %v)", dec1, dErr)
	}
	if _, dErr := vault.Decrypt("a", "b:c", ct1); dErr == nil {
		t.Fatal("enc:v3 ciphertext must not cross-decrypt ambiguous (uid, purpose) split")
	}

	// Legacy enc:v1 decryption and NeedsReencrypt transition to enc:v2.
	v1CT := sealLegacyV1R118(t, secret, "uid-r118", "purpose-r118", "legacy-val-r118")
	if !NeedsReencrypt(" " + v1CT + " ") {
		t.Fatal("expected NeedsReencrypt true for enc:v1")
	}
	decV1, err := vault.Decrypt("uid-r118", "purpose-r118", v1CT)
	if err != nil || decV1 != "legacy-val-r118" {
		t.Fatalf("Decrypt v1 = (%q, %v)", decV1, err)
	}
	v2CT, err := vault.Encrypt("uid-r118", "purpose-r118", decV1)
	if err != nil || !strings.HasPrefix(v2CT, EncPrefixV2) {
		t.Fatalf("re-encrypt = (%q, %v), want enc:v2 prefix", v2CT, err)
	}
	if NeedsReencrypt(v2CT) {
		t.Fatal("expected NeedsReencrypt false for enc:v2")
	}

	// Cross-version downgrade and corruption fail closed.
	relabelled := EncPrefixV3 + strings.TrimPrefix(v2CT, EncPrefixV2)
	if _, dErr := vault.Decrypt("uid-r118", "purpose-r118", relabelled); dErr == nil {
		t.Fatal("expected relabelled enc:v2 -> enc:v3 to fail authentication")
	}
	relabelledV1 := EncPrefixV1 + strings.TrimPrefix(v2CT, EncPrefixV2)
	if _, dErr := vault.Decrypt("uid-r118", "purpose-r118", relabelledV1); dErr == nil {
		t.Fatal("expected relabelled enc:v2 -> enc:v1 to fail authentication")
	}
	for _, ct := range []string{v1CT, v2CT, ct1} {
		if _, dErr := optVault.Decrypt("uid-r118", "purpose-r118", ct); dErr == nil {
			t.Fatalf("optional vault without key must reject %q", ct)
		}
	}
	if _, dErr := vault.Decrypt("uid-r118", "purpose-r118", EncPrefixV2+"short"); dErr == nil {
		t.Fatal("expected truncated ciphertext error")
	}
	if _, dErr := vault.Decrypt("uid-r118", "purpose-r118", EncPrefixV2+"!!!!"); dErr == nil {
		t.Fatal("expected invalid base64 ciphertext error")
	}

	// Zero-key struct fails closed.
	zeroVault := &KeyVault{hasKey: true, Required: true}
	if _, eErr := zeroVault.Encrypt("u", "p", "data"); eErr == nil {
		t.Fatal("expected zero key Encrypt error")
	}
	if _, dErr := zeroVault.Decrypt("u", "p", v2CT); dErr == nil {
		t.Fatal("expected zero key Decrypt error")
	}

	// ValidateGeminiKeyFormat using dynamically built dummy prefix (no literal key prefix).
	dummyPrefix := "AI" + "za"
	if err := ValidateGeminiKeyFormat(dummyPrefix + strings.Repeat("A", 35)); err != nil {
		t.Fatalf("expected valid format length 39, got: %v", err)
	}
	if err := ValidateGeminiKeyFormat(dummyPrefix + strings.Repeat("A", 10)); err == nil {
		t.Fatal("expected short key format error")
	}
	if err := ValidateGeminiKeyFormat(dummyPrefix + strings.Repeat("A", 65)); err == nil {
		t.Fatal("expected overlong key format error")
	}
	if err := ValidateGeminiKeyFormat("invalid-dummy-key-r118"); err == nil {
		t.Fatal("expected wrong prefix error")
	}

	// Fingerprint rune safety and invalid inputs.
	if got := Fingerprint("éééé-mid-üüüü"); got != "éééé…üüüü" {
		t.Fatalf("Fingerprint unicode = %q, want %q", got, "éééé…üüüü")
	}
	if got := Fingerprint("short"); got != "" {
		t.Fatalf("Fingerprint short = %q, want empty", got)
	}
	if got := Fingerprint("bad\x00key-r118"); got != "" {
		t.Fatalf("Fingerprint control = %q, want empty", got)
	}
	if got := Fingerprint(string([]byte{0xff}) + "1234567890"); got != "" {
		t.Fatalf("Fingerprint bad utf8 = %q, want empty", got)
	}

	// RedactSecrets covers PEM, encoded Bearer, JWT, session cookies, and preserves benign text.
	if RedactSecrets("") != "" {
		t.Fatal("RedactSecrets empty must return empty")
	}
	benign := "shelfbox item #118 loaded normally"
	if got := RedactSecrets(benign); got != benign {
		t.Fatalf("RedactSecrets altered benign text: %q", got)
	}
	pemSample := "-----BEGIN PRIVATE KEY-----\ndummy-r118-body\n-----END PRIVATE KEY-----"
	if got := RedactSecrets("err " + pemSample); !strings.Contains(got, "[REDACTED_PRIVATE_KEY]") || strings.Contains(got, "dummy-r118-body") {
		t.Fatalf("PEM redaction failed: %q", got)
	}
	truncPEM := "-----BEGIN EC PRIVATE KEY-----\ndummy-r118-trunc"
	if got := RedactSecrets(truncPEM); got != "[REDACTED_PRIVATE_KEY]" {
		t.Fatalf("truncated PEM redaction failed: %q", got)
	}
	if got := RedactSecrets("hdr=Bearer%20dummy_r118_token_0123456789"); !strings.Contains(got, "Bearer [REDACTED_TOKEN]") {
		t.Fatalf("URL-encoded Bearer redaction failed: %q", got)
	}
	dummyJWT := "eyJ" + strings.Repeat("a", 12) + "%2e" + strings.Repeat("b", 12) + "%2e" + strings.Repeat("c", 12)
	if got := RedactSecrets("jwt=" + dummyJWT); got != "jwt=[REDACTED_JWT]" {
		t.Fatalf("encoded JWT redaction failed: %q", got)
	}
	if got := RedactSecrets(`cookie: shelfbox_session="dummy-r118-cookie"`); !strings.Contains(got, "shelfbox_session=[REDACTED_SESSION]") {
		t.Fatalf("quoted session cookie redaction failed: %q", got)
	}
}

func TestKeyVaultR118ConcurrentRace(t *testing.T) {
	secret := "dummy-vault-secret-r118-0123456789abcdef"
	vault, err := NewKeyVault(secret, true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				uid := "user-r118"
				purpose := "api-key"
				if (id+j)%2 == 1 {
					uid = "tenant:r118"
					purpose = "scope:key"
				}
				pt := "dummy-value-r118"
				ct, eErr := vault.Encrypt(uid, purpose, pt)
				if eErr != nil {
					t.Errorf("Encrypt: %v", eErr)
					return
				}
				if NeedsReencrypt(ct) {
					t.Errorf("unexpected NeedsReencrypt=true for %q", ct)
				}
				dec, dErr := vault.Decrypt(uid, purpose, ct)
				if dErr != nil || dec != pt {
					t.Errorf("Decrypt = (%q, %v), want %q", dec, dErr, pt)
				}
				_ = Fingerprint("dummy-key-r118-9999")
				_ = RedactSecrets("Bearer dummy-r118-concurrent-token-012345")
			}
		}(i)
	}
	wg.Wait()
}

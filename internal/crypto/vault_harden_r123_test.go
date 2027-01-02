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

func sealV1ForR123(t *testing.T, secret, uid, purpose, plaintext string) string {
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
	return EncPrefixV1 + base64.RawStdEncoding.EncodeToString(gcm.Seal(nonce, nonce, []byte(plaintext), aad))
}

func TestKeyVaultWhitespaceAndFormatEdgesR123(t *testing.T) {
	// Exact 32-byte minimum accepted; 31 bytes rejected.
	minSecret := strings.Repeat("s", MinVaultSecretBytes)
	if _, err := NewKeyVault(minSecret[:MinVaultSecretBytes-1], true); err == nil {
		t.Fatal("expected 31-byte secret to be rejected")
	}
	vault, err := NewKeyVault(minSecret, true)
	if err != nil {
		t.Fatalf("NewKeyVault exact 32-byte secret: %v", err)
	}

	// Nil receiver behavior.
	var nilVault *KeyVault
	if out, err := nilVault.Encrypt("u", "p", "dummy-r123"); err != nil || out != "dummy-r123" {
		t.Fatalf("nilVault.Encrypt = (%q, %v)", out, err)
	}
	if out, err := nilVault.Decrypt("u", "p", "dummy-r123"); err != nil || out != "dummy-r123" {
		t.Fatalf("nilVault.Decrypt plaintext = (%q, %v)", out, err)
	}
	if _, err := nilVault.Decrypt("u", "p", EncPrefixV2+"abc"); err == nil {
		t.Fatal("nilVault.Decrypt ciphertext must fail closed")
	}

	// Whitespace trimming on uid, purpose, and stored ciphertext (v2 & v3).
	ctV2, err := vault.Encrypt(" uid-r123 ", " purpose-r123 ", "  secret-val-r123  ")
	if err != nil || !strings.HasPrefix(ctV2, EncPrefixV2) {
		t.Fatalf("Encrypt v2 = (%q, %v)", ctV2, err)
	}
	if pt, err := vault.Decrypt("uid-r123", "purpose-r123", " \t"+ctV2+"\r\n "); err != nil || pt != "secret-val-r123" {
		t.Fatalf("Decrypt trimmed v2 = (%q, %v)", pt, err)
	}

	// Empty ciphertext payloads after prefixes fail cleanly.
	for _, emptyCT := range []string{EncPrefixV1, EncPrefixV2, EncPrefixV3} {
		if _, err := vault.Decrypt("uid-r123", "purpose-r123", emptyCT); err == nil {
			t.Fatalf("expected error for empty payload %q", emptyCT)
		}
	}

	// Non-canonical base64 padding rejected by Strict().
	if _, err := vault.Decrypt("uid-r123", "purpose-r123", ctV2+"="); err == nil {
		t.Fatal("expected padded base64 ciphertext to be rejected")
	}

	// Single-bit flip in decoded nonce/ciphertext/tag fails GCM authentication.
	raw, err := base64.RawStdEncoding.DecodeString(strings.TrimPrefix(ctV2, EncPrefixV2))
	if err != nil {
		t.Fatalf("decode ctV2: %v", err)
	}
	for _, idx := range []int{0, 12, len(raw) - 1} {
		mutated := append([]byte(nil), raw...)
		mutated[idx] ^= 0x01
		tampered := EncPrefixV2 + base64.RawStdEncoding.EncodeToString(mutated)
		if _, err := vault.Decrypt("uid-r123", "purpose-r123", tampered); err == nil {
			t.Fatalf("expected flipped byte at index %d to fail authentication", idx)
		}
	}

	// Multi-colon and UTF-8 enc:v3 domain separation.
	ctV3, err := vault.Encrypt("a:b:é", "c:d", "val-v3-r123")
	if err != nil || !strings.HasPrefix(ctV3, EncPrefixV3) {
		t.Fatalf("Encrypt v3 = (%q, %v)", ctV3, err)
	}
	if pt, err := vault.Decrypt(" a:b:é ", " c:d ", ctV3); err != nil || pt != "val-v3-r123" {
		t.Fatalf("Decrypt v3 = (%q, %v)", pt, err)
	}
	for _, pair := range [][2]string{{"a:b", "é:c:d"}, {"a", "b:é:c:d"}, {"a:b:é:c", "d"}} {
		if _, err := vault.Decrypt(pair[0], pair[1], ctV3); err == nil {
			t.Fatalf("v3 cross-decrypted with ambiguous split (%q, %q)", pair[0], pair[1])
		}
	}

	// NeedsReencrypt checks exact lowercase enc:v1: prefix only.
	if !NeedsReencrypt(EncPrefixV1 + "abc") {
		t.Fatal("expected NeedsReencrypt true for enc:v1:")
	}
	for _, s := range []string{"", "plain", "ENC:V1:abc", EncPrefixV2 + "abc", EncPrefixV3 + "abc"} {
		if NeedsReencrypt(s) {
			t.Fatalf("expected NeedsReencrypt false for %q", s)
		}
	}

	// hasEdgeUnicodeSpace direct coverage including empty string.
	if hasEdgeUnicodeSpace("") || hasEdgeUnicodeSpace("abc") {
		t.Fatal("unexpected true from hasEdgeUnicodeSpace for empty/ascii")
	}
	for _, s := range []string{"\u00a0abc", "abc\u2003", "\u3000abc"} {
		if !hasEdgeUnicodeSpace(s) {
			t.Fatalf("expected hasEdgeUnicodeSpace(%q) true", s)
		}
	}

	// ValidateGeminiKeyFormat exact length bounds using dynamically assembled prefix.
	prefix := "AI" + "za"
	if err := ValidateGeminiKeyFormat(prefix + strings.Repeat("0", 26)); err != nil {
		t.Fatalf("min valid length 30 rejected: %v", err)
	}
	if err := ValidateGeminiKeyFormat(prefix + strings.Repeat("9", 60)); err != nil {
		t.Fatalf("max valid length 64 rejected: %v", err)
	}
	for _, bad := range []string{
		prefix + strings.Repeat("0", 25),
		prefix + strings.Repeat("9", 61),
		prefix + strings.Repeat("a", 25) + "$",
		"dummy-not-a-key-r123",
	} {
		if err := ValidateGeminiKeyFormat(bad); err == nil {
			t.Fatalf("expected invalid format error for len=%d", len(bad))
		}
	}

	// Fingerprint exact rune boundaries.
	if got := Fingerprint("1234567"); got != "" {
		t.Fatalf("Fingerprint(7 runes) = %q, want empty", got)
	}
	if got := Fingerprint(" 12345678 "); got != "1234…5678" {
		t.Fatalf("Fingerprint(8 runes) = %q, want 1234…5678", got)
	}
}

func TestRedactSecretsBoundariesR123(t *testing.T) {
	// Split PEM headers so no literal private key header appears in source.
	beginRSA := "-----BE" + "GIN RSA PRIVATE KEY-----"
	endRSA := "-----EN" + "D RSA PRIVATE KEY-----"
	beginSSH := "-----BE" + "GIN OPENSSH PRIVATE KEY-----"
	endSSH := "-----EN" + "D OPENSSH PRIVATE KEY-----"
	beginEnc := "-----BE" + "GIN ENCRYPTED PRIVATE KEY-----"

	// Two consecutive PEM blocks preserve surrounding text.
	twoPEM := "pre " + beginRSA + "\ndummy-one\n" + endRSA + " mid " + beginSSH + "\ndummy-two\n" + endSSH + " post"
	got := RedactSecrets(twoPEM)
	if strings.Contains(got, "dummy-one") || strings.Contains(got, "dummy-two") || got != "pre [REDACTED_PRIVATE_KEY] mid [REDACTED_PRIVATE_KEY] post" {
		t.Fatalf("two PEM redaction = %q", got)
	}

	// Complete block followed by truncated encrypted key header.
	mixedPEM := beginRSA + "\ndummy-one\n" + endRSA + " err " + beginEnc + "\ndummy-trunc"
	if got := RedactSecrets(mixedPEM); got != "[REDACTED_PRIVATE_KEY] err [REDACTED_PRIVATE_KEY]" {
		t.Fatalf("mixed PEM redaction = %q", got)
	}

	// Two adjacent Bearer tokens, mixed case, URL-encoded delimiters, and non-match identifier prefix.
	tokA := "dummy_token_alpha_012345"
	tokB := "dummy_token_beta_678901"
	gotBearer := RedactSecrets("Authorization%3AbEaReR%20" + tokA + "%2b%2f%3d,Bearer " + tokB)
	if strings.Contains(gotBearer, tokA) || strings.Contains(gotBearer, tokB) || strings.Count(gotBearer, "Bearer [REDACTED_TOKEN]") != 2 {
		t.Fatalf("adjacent/encoded bearer redaction = %q", gotBearer)
	}
	nonBearer := "my_Bearer " + tokA
	if got := RedactSecrets(nonBearer); got != nonBearer {
		t.Fatalf("identifier-prefixed Bearer should not be redacted: %q", got)
	}

	// Session cookie preserves neighbors and handles uppercase, URL-encoded, and JSON-escaped forms.
	cookieLine := "Cookie: other=1; SHELFBOX_SESSION=dummy_r123_val; theme=dark"
	if got := RedactSecrets(cookieLine); got != "Cookie: other=1; shelfbox_session=[REDACTED_SESSION]; theme=dark" {
		t.Fatalf("cookie neighbor preservation = %q", got)
	}
	queryLine := "url?shelfbox_session%3ddummy_r123_q&other=2"
	if got := RedactSecrets(queryLine); got != "url?shelfbox_session=[REDACTED_SESSION]&other=2" {
		t.Fatalf("query cookie redaction = %q", got)
	}
	jsonLine := `{"hdr":"\"shelfbox_session=dummy_r123_esc\""}`
	if got := RedactSecrets(jsonLine); strings.Contains(got, "dummy_r123_esc") || !strings.Contains(got, "shelfbox_session=[REDACTED_SESSION]") {
		t.Fatalf("json escaped cookie redaction = %q", got)
	}

	// Dynamically constructed dummy API key, oauth, refresh, and encoded JWT tokens.
	dummyAPI := "AI" + "za" + strings.Repeat("B", 30)
	dummyOAuth := "ya" + "29." + strings.Repeat("c", 20)
	dummyRefresh := "1/" + "/" + strings.Repeat("d", 24)
	dummyJWT := "ey" + "J" + strings.Repeat("e", 10) + "%2e" + strings.Repeat("f", 10) + "%2e" + strings.Repeat("g", 10)
	combined := strings.Join([]string{dummyAPI, dummyOAuth, dummyRefresh, dummyJWT}, " | ")
	redacted := RedactSecrets(combined)
	if redacted != "[REDACTED_API_KEY] | [REDACTED_TOKEN] | [REDACTED_TOKEN] | [REDACTED_JWT]" {
		t.Fatalf("combined redaction = %q", redacted)
	}
}

func TestKeyVaultR123ConcurrentRace(t *testing.T) {
	secret := "dummy-vault-secret-r123-race-0123456789"
	vault, err := NewKeyVault(secret, true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}
	legacyV1 := sealV1ForR123(t, secret, "u-r123", "p-r123", "legacy-r123")
	dummyPrefix := "AI" + "za"

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				uid, purpose := "u-r123", "p-r123"
				if (id+j)%2 == 1 {
					uid, purpose = "tenant:r123", "key:scope"
				}
				ct, eErr := vault.Encrypt(uid, purpose, "dummy-payload-r123")
				if eErr != nil {
					t.Errorf("Encrypt: %v", eErr)
					return
				}
				pt, dErr := vault.Decrypt(uid, purpose, ct)
				if dErr != nil || pt != "dummy-payload-r123" {
					t.Errorf("Decrypt = (%q, %v)", pt, dErr)
				}
				if pt1, err1 := vault.Decrypt("u-r123", "p-r123", legacyV1); err1 != nil || pt1 != "legacy-r123" {
					t.Errorf("legacy v1 Decrypt = (%q, %v)", pt1, err1)
				}
				_ = NeedsReencrypt(legacyV1)
				_ = hasEdgeUnicodeSpace("")
				_ = ValidateGeminiKeyFormat(dummyPrefix + strings.Repeat("Z", 30))
				_ = Fingerprint("dummy-fp-r123")
				_ = RedactSecrets("Bearer dummy_r123_concurrent_token_012345")
			}
		}(i)
	}
	wg.Wait()
}

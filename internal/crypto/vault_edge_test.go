package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
)

func TestValidateGeminiKeyFormatEdgeCases(t *testing.T) {
	tests := []struct {
		name    string
		key     string
		wantErr bool
	}{
		{
			name:    "valid standard 39-char key",
			key:     "AI" + "zaSy" + strings.Repeat("A", 35),
			wantErr: false,
		},
		{
			name:    "valid minimal 30-char key",
			key:     "AI" + "za" + strings.Repeat("x", 26),
			wantErr: false,
		},
		{
			name:    "valid maximal 64-char key",
			key:     "AI" + "za" + strings.Repeat("9", 60),
			wantErr: false,
		},
		{
			name:    "valid with underscores and dashes",
			key:     "AI" + "zaSy_Test-Key_1234567890abcdef",
			wantErr: false,
		},
		{
			name:    "invalid empty string",
			key:     "",
			wantErr: true,
		},
		{
			name:    "invalid whitespace only",
			key:     "   \t\n  ",
			wantErr: true,
		},
		{
			name:    "invalid too short 29 chars",
			key:     "AI" + "za" + strings.Repeat("x", 25),
			wantErr: true,
		},
		{
			name:    "invalid too long 65 chars",
			key:     "AI" + "za" + strings.Repeat("x", 61),
			wantErr: true,
		},
		{
			name:    "invalid missing AIza prefix",
			key:     "BI" + "za" + strings.Repeat("x", 30),
			wantErr: true,
		},
		{
			name:    "invalid lowercase aiza prefix",
			key:     "ai" + "za" + strings.Repeat("x", 30),
			wantErr: true,
		},
		{
			name:    "invalid containing spaces",
			key:     "AI" + "zaSy 1234567890abcdefghijklmno",
			wantErr: true,
		},
		{
			name:    "invalid containing special punctuation",
			key:     "AI" + "zaSy@1234567890!bcdefghijklmno",
			wantErr: true,
		},
		{
			name:    "invalid containing slashes or plus",
			key:     "AI" + "zaSy/1234567890+bcdefghijklmno",
			wantErr: true,
		},
		{
			name:    "invalid containing null byte",
			key:     "AI" + "zaSy\x001234567890abcdefghijklmn",
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateGeminiKeyFormat(tc.key)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ValidateGeminiKeyFormat(%q) error = %v, wantErr = %v", tc.key, err, tc.wantErr)
			}
		})
	}
}

func TestFingerprintEdgeCases(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "empty string",
			input:    "",
			expected: "",
		},
		{
			name:     "single char",
			input:    "A",
			expected: "",
		},
		{
			name:     "seven chars",
			input:    "1234567",
			expected: "",
		},
		{
			name:     "exactly eight chars",
			input:    "12345678",
			expected: "1234…5678",
		},
		{
			name:     "standard API key",
			input:    "AI" + "zaSyD1234567890abcdefghijklmnopqr",
			expected: "AIza…opqr",
		},
		{
			name:     "with whitespace trimmed",
			input:    "   AI" + "zaSyD1234567890abcdefghijklmnopqr   ",
			expected: "AIza…opqr",
		},
		{
			name:     "multibyte utf8 shorter than 8 runes",
			input:    "🔑🔑🔑🔑",
			expected: "",
		},
		{
			name:     "multibyte utf8 exactly 8 runes",
			input:    "αβγδεζηθ",
			expected: "αβγδ…εζηθ",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := Fingerprint(tc.input)
			if got != tc.expected {
				t.Fatalf("Fingerprint(%q) = %q, want %q", tc.input, got, tc.expected)
			}
		})
	}
}

func TestRedactSecretsEdgeCases(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "empty string",
			input:    "",
			expected: "",
		},
		{
			name:     "no secrets",
			input:    "simple status message: all systems operational",
			expected: "simple status message: all systems operational",
		},
		{
			name:     "single AIza key",
			input:    "upstream error using key AI" + "zaSyD1234567890abcdefghijklmnopqr",
			expected: "upstream error using key [REDACTED_API_KEY]",
		},
		{
			name:     "multiple AIza keys",
			input:    "failed key=AI" + "za111111111111111111111111 and alt=AI" + "za222222222222222222222222",
			expected: "failed key=[REDACTED_API_KEY] and alt=[REDACTED_API_KEY]",
		},
		{
			name:     "OAuth token ya29",
			input:    "token exchange returned ya" + "29.a0AfH6SMBxYz1234567890abcdef12345 for user",
			expected: "token exchange returned [REDACTED_TOKEN] for user",
		},
		{
			name:     "Bearer with oauth token",
			input:    "Authorization: Bearer ya" + "29.a0AfH6SMBxYz1234567890abcdef12345",
			expected: "Authorization: Bearer [REDACTED_TOKEN]",
		},
		{
			name:     "Bearer with generic token case-insensitive",
			input:    "header: bearer some-secret-auth-token-1234567890",
			expected: "header: Bearer [REDACTED_TOKEN]",
		},
		{
			name:     "Bearer with uppercase prefix",
			input:    "auth: BEARER custom-high-entropy-token-secret-12345",
			expected: "auth: Bearer [REDACTED_TOKEN]",
		},
		{
			name: "mixed secrets multiline",
			input: "API Error:\n" +
				"Key: AI" + "zaSyD1234567890abcdefghijklmnopqr\n" +
				"Auth: Bearer ya" + "29.a0AfH6SMBxYz1234567890abcdef12345\n",
			expected: "API Error:\n" +
				"Key: [REDACTED_API_KEY]\n" +
				"Auth: Bearer [REDACTED_TOKEN]\n",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactSecrets(tc.input)
			if got != tc.expected {
				t.Fatalf("RedactSecrets(%q) = %q, want %q", tc.input, got, tc.expected)
			}
		})
	}
}

func TestKeyVaultEdgeCases(t *testing.T) {
	const masterSecret = "shelfbox-deterministic-vault-secret-32-bytes!"
	v, err := NewKeyVault(masterSecret, true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}

	// 1. Empty and whitespace plaintext roundtrip
	if out, err := v.Encrypt("uid", "purpose", ""); err != nil || out != "" {
		t.Fatalf("Encrypt empty string = %q, err = %v; want empty string", out, err)
	}
	if out, err := v.Encrypt("uid", "purpose", "   \t\n  "); err != nil || out != "" {
		t.Fatalf("Encrypt whitespace string = %q, err = %v; want empty string", out, err)
	}
	if dec, err := v.Decrypt("uid", "purpose", ""); err != nil || dec != "" {
		t.Fatalf("Decrypt empty string = %q, err = %v; want empty string", dec, err)
	}
	if dec, err := v.Decrypt("uid", "purpose", "   \t  "); err != nil || dec != "" {
		t.Fatalf("Decrypt whitespace string = %q, err = %v; want empty string", dec, err)
	}

	// 2. Colons in UID, Purpose, or both trigger enc:v3:
	colonTests := []struct {
		name    string
		uid     string
		purpose string
		plain   string
	}{
		{
			name:    "colon in UID",
			uid:     "tenant:user-123",
			purpose: "gemini_key",
			plain:   "secret-payload-1",
		},
		{
			name:    "colon in Purpose",
			uid:     "user-123",
			purpose: "custom:sub-purpose",
			plain:   "secret-payload-2",
		},
		{
			name:    "colon in both UID and Purpose",
			uid:     "tenant:user:456",
			purpose: "scoped:api:key",
			plain:   "secret-payload-3",
		},
	}

	for _, ct := range colonTests {
		t.Run(ct.name, func(t *testing.T) {
			enc, err := v.Encrypt(ct.uid, ct.purpose, ct.plain)
			if err != nil {
				t.Fatalf("Encrypt failed: %v", err)
			}
			if !strings.HasPrefix(enc, EncPrefixV3) {
				t.Fatalf("expected prefix %q, got %q", EncPrefixV3, enc)
			}
			dec, err := v.Decrypt(ct.uid, ct.purpose, enc)
			if err != nil || dec != ct.plain {
				t.Fatalf("Decrypt failed: got %q, err = %v", dec, err)
			}
		})
	}

	// 3. Ambiguous delimiter resistance between UID and Purpose
	// "a:b" + "c" vs "a" + "b:c"
	enc1, err := v.Encrypt("a:b", "c", "delimiter-test")
	if err != nil {
		t.Fatalf("Encrypt 1 failed: %v", err)
	}
	if _, err := v.Decrypt("a", "b:c", enc1); err == nil {
		t.Fatal("expected cross-boundary decryption to fail due to length-prefixed AAD")
	}

	// 4. Corrupt ciphertext error reporting
	corruptTests := []struct {
		name       string
		ciphertext string
		wantErrMsg string
	}{
		{
			name:       "corrupt base64 in v2",
			ciphertext: EncPrefixV2 + "???not-valid-base64???",
			wantErrMsg: "corrupt encrypted secret",
		},
		{
			name:       "truncated payload shorter than nonce in v2",
			ciphertext: EncPrefixV2 + base64.RawStdEncoding.EncodeToString([]byte("short")),
			wantErrMsg: "corrupt encrypted secret length",
		},
		{
			name:       "truncated payload shorter than nonce in v3",
			ciphertext: EncPrefixV3 + base64.RawStdEncoding.EncodeToString([]byte("abc")),
			wantErrMsg: "corrupt encrypted secret length",
		},
		{
			name:       "corrupt base64 in v1",
			ciphertext: EncPrefixV1 + "!@#$%",
			wantErrMsg: "corrupt encrypted secret",
		},
	}

	for _, ct := range corruptTests {
		t.Run(ct.name, func(t *testing.T) {
			_, err := v.Decrypt("uid", "purpose", ct.ciphertext)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", ct.wantErrMsg)
			}
			if !strings.Contains(err.Error(), ct.wantErrMsg) {
				t.Fatalf("expected error containing %q, got %q", ct.wantErrMsg, err.Error())
			}
		})
	}

	// 5. Auth tag tampering
	encSample, err := v.Encrypt("uid-1", "purpose-1", "tamper-proof-value")
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	rawB64 := strings.TrimPrefix(encSample, EncPrefixV2)
	rawBytes, err := base64.RawStdEncoding.DecodeString(rawB64)
	if err != nil {
		t.Fatalf("DecodeString: %v", err)
	}
	// Tamper with the last byte (auth tag)
	rawBytes[len(rawBytes)-1] ^= 0xFF
	tamperedCipher := EncPrefixV2 + base64.RawStdEncoding.EncodeToString(rawBytes)
	if _, err := v.Decrypt("uid-1", "purpose-1", tamperedCipher); err == nil {
		t.Fatal("expected authentication failure for tampered auth tag")
	}

	// 6. Nil receiver safety
	var nilVault *KeyVault
	plainOut, err := nilVault.Encrypt("u", "p", "passthrough")
	if err != nil || plainOut != "passthrough" {
		t.Fatalf("nilVault.Encrypt = (%q, %v), want ('passthrough', nil)", plainOut, err)
	}
	plainIn, err := nilVault.Decrypt("u", "p", "passthrough")
	if err != nil || plainIn != "passthrough" {
		t.Fatalf("nilVault.Decrypt = (%q, %v), want ('passthrough', nil)", plainIn, err)
	}
	if _, err := nilVault.Decrypt("u", "p", EncPrefixV2+"AAAA"); err == nil {
		t.Fatal("expected nilVault to fail when attempting to decrypt encrypted ciphertext")
	}

	// 7. Optional unconfigured vault (local SQLite mode)
	optVault, err := NewKeyVault("", false)
	if err != nil {
		t.Fatalf("NewKeyVault('', false): %v", err)
	}
	if out, err := optVault.Encrypt("u", "p", "my-plaintext"); err != nil || out != "my-plaintext" {
		t.Fatalf("optVault.Encrypt = (%q, %v), want ('my-plaintext', nil)", out, err)
	}
	if dec, err := optVault.Decrypt("u", "p", "my-plaintext"); err != nil || dec != "my-plaintext" {
		t.Fatalf("optVault.Decrypt = (%q, %v), want ('my-plaintext', nil)", dec, err)
	}
	if _, err := optVault.Decrypt("u", "p", EncPrefixV2+"AAAA"); err == nil {
		t.Fatal("expected optVault to fail decrypting encrypted ciphertext without KEY_ENCRYPTION_SECRET")
	}

	// 8. NeedsReencrypt table test
	reencryptCases := []struct {
		input string
		want  bool
	}{
		{"enc:v1:abc12345", true},
		{" enc:v1:abc12345 ", true},
		{"enc:v2:abc12345", false},
		{"enc:v3:abc12345", false},
		{"plain-secret", false},
		{"", false},
	}
	for _, rc := range reencryptCases {
		if got := NeedsReencrypt(rc.input); got != rc.want {
			t.Fatalf("NeedsReencrypt(%q) = %v, want %v", rc.input, got, rc.want)
		}
	}
}

func sealLegacyV1(t *testing.T, v *KeyVault, uid, purpose, plaintext string) string {
	t.Helper()
	block, err := aes.NewCipher(v.keyV1[:])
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

func TestKeyVaultCorruptAndLegacyPayloads(t *testing.T) {
	v, err := NewKeyVault(strings.Repeat("k", MinVaultSecretBytes), true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}
	other, err := NewKeyVault(strings.Repeat("z", MinVaultSecretBytes), true)
	if err != nil {
		t.Fatalf("NewKeyVault other: %v", err)
	}

	// Legacy enc:v1: transparent decrypt -> NeedsReencrypt -> re-encrypt to enc:v2:.
	const legacyPlain = "legacy-test-value-not-a-real-key"
	encV1 := sealLegacyV1(t, v, "tenant-a", "gemini_key", legacyPlain)
	if !NeedsReencrypt(encV1) {
		t.Fatalf("expected NeedsReencrypt=true for %q", encV1)
	}
	dec, err := v.Decrypt("tenant-a", "gemini_key", encV1)
	if err != nil || dec != legacyPlain {
		t.Fatalf("Decrypt v1 = (%q, %v), want (%q, nil)", dec, err, legacyPlain)
	}
	encV2, err := v.Encrypt("tenant-a", "gemini_key", dec)
	if err != nil {
		t.Fatalf("re-Encrypt v2: %v", err)
	}
	if !strings.HasPrefix(encV2, EncPrefixV2) || NeedsReencrypt(encV2) {
		t.Fatalf("expected upgraded enc:v2: ciphertext, got %q", encV2)
	}

	// Legacy v1 rejects wrong key, wrong uid, wrong purpose, and tampered tag.
	if _, err := other.Decrypt("tenant-a", "gemini_key", encV1); err == nil {
		t.Fatal("expected v1 wrong key decrypt to fail")
	}
	if _, err := v.Decrypt("tenant-b", "gemini_key", encV1); err == nil {
		t.Fatal("expected v1 wrong uid decrypt to fail")
	}
	if _, err := v.Decrypt("tenant-a", "other_purpose", encV1); err == nil {
		t.Fatal("expected v1 wrong purpose decrypt to fail")
	}
	rawV1, err := base64.RawStdEncoding.DecodeString(strings.TrimPrefix(encV1, EncPrefixV1))
	if err != nil {
		t.Fatalf("DecodeString v1: %v", err)
	}
	rawV1[len(rawV1)-1] ^= 0x01
	if _, err := v.Decrypt("tenant-a", "gemini_key", EncPrefixV1+base64.RawStdEncoding.EncodeToString(rawV1)); err == nil {
		t.Fatal("expected tampered v1 auth tag to fail")
	}

	// v3 edge cases: exact nonce length, tampered tag, padded base64, and newline in base64.
	if _, err := v.Decrypt("a:b", "c", EncPrefixV3+base64.RawStdEncoding.EncodeToString(make([]byte, 12))); err == nil || !strings.Contains(err.Error(), "length") {
		t.Fatalf("expected v3 exact-nonce-length error, got %v", err)
	}
	encV3, err := v.Encrypt("a:b", "c:d", "v3-edge-secret")
	if err != nil {
		t.Fatalf("Encrypt v3: %v", err)
	}
	rawV3, err := base64.RawStdEncoding.DecodeString(strings.TrimPrefix(encV3, EncPrefixV3))
	if err != nil {
		t.Fatalf("DecodeString v3: %v", err)
	}
	rawV3[0] ^= 0x80 // flip nonce bit
	if _, err := v.Decrypt("a:b", "c:d", EncPrefixV3+base64.RawStdEncoding.EncodeToString(rawV3)); err == nil {
		t.Fatal("expected v3 nonce-tampered ciphertext to fail")
	}

	// RawStdEncoding rejects '=' padding and embedded spaces, while Go's stdlib ignores '\n'.
	padded := EncPrefixV2 + base64.StdEncoding.EncodeToString(make([]byte, 31))
	if !strings.Contains(padded, "=") {
		t.Fatal("test setup expected '=' padding")
	}
	if _, err := v.Decrypt("u", "p", padded); err == nil || !strings.Contains(err.Error(), "corrupt") {
		t.Fatalf("expected padded base64 rejected as corrupt, got %v", err)
	}
	withSpace := encV2[:15] + " " + encV2[15:]
	if _, err := v.Decrypt("tenant-a", "gemini_key", withSpace); err == nil || !strings.Contains(err.Error(), "corrupt") {
		t.Fatalf("expected base64 with space rejected as corrupt, got %v", err)
	}
	withNewline := encV2[:15] + "\n" + encV2[15:]
	if got, err := v.Decrypt("tenant-a", "gemini_key", withNewline); err != nil || got != legacyPlain {
		t.Fatalf("expected Go base64 decoder to ignore newline, got (%q, %v)", got, err)
	}

	// Unknown version prefixes fail closed when Required=true and pass through when Required=false.
	for _, unknown := range []string{"enc:v0:AAAA", "enc:v9:AAAA", "enc:v99:payload"} {
		if _, err := v.Decrypt("u", "p", unknown); err == nil {
			t.Fatalf("expected required vault to reject unknown prefix %q", unknown)
		}
	}

	// Truncated payloads at or below nonce+GCM-tag (12+16=28 bytes) fail as corrupt length across v1/v2/v3.
	for _, prefix := range []string{EncPrefixV1, EncPrefixV2, EncPrefixV3} {
		for _, sz := range []int{13, 27, 28} {
			tok := prefix + base64.RawStdEncoding.EncodeToString(make([]byte, sz))
			if _, err := v.Decrypt("u", "p", tok); err == nil || !strings.Contains(err.Error(), "length") {
				t.Fatalf("expected length error for prefix=%q size=%d, got %v", prefix, sz, err)
			}
		}
	}

	// Uninitialized zero-key struct literal fails closed on Encrypt and Decrypt.
	zeroKeyVault := &KeyVault{hasKey: true, Required: true}
	if _, err := zeroKeyVault.Encrypt("u", "p", "secret"); err == nil {
		t.Fatal("expected zero-key vault Encrypt to fail closed")
	}
	for _, prefix := range []string{EncPrefixV1, EncPrefixV2, EncPrefixV3} {
		if _, err := zeroKeyVault.Decrypt("u", "p", prefix+base64.RawStdEncoding.EncodeToString(make([]byte, 32))); err == nil {
			t.Fatalf("expected zero-key vault Decrypt(%q) to fail closed", prefix)
		}
	}

	opt, err := NewKeyVault("", false)
	if err != nil {
		t.Fatalf("NewKeyVault optional: %v", err)
	}
	if got, err := opt.Decrypt("u", "p", "enc:v9:plain"); err != nil || got != "enc:v9:plain" {
		t.Fatalf("optional vault unknown prefix = (%q, %v), want passthrough", got, err)
	}
}

func TestKeyVaultConcurrentEncryptDecrypt(t *testing.T) {
	v, err := NewKeyVault(strings.Repeat("c", MinVaultSecretBytes), true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}

	const workers = 12
	const iters = 25
	seen := sync.Map{}
	errCh := make(chan error, workers)
	var wg sync.WaitGroup

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			uid := fmt.Sprintf("user-%d", id)
			purpose := "gemini_key"
			if id%2 == 1 {
				uid = fmt.Sprintf("org:%d:user", id)
				purpose = "scope:key"
			}
			for i := 0; i < iters; i++ {
				plain := fmt.Sprintf("payload-%d-%d", id, i)
				enc, err := v.Encrypt(uid, purpose, plain)
				if err != nil {
					errCh <- fmt.Errorf("Encrypt(%d,%d): %w", id, i, err)
					return
				}
				if _, dup := seen.LoadOrStore(enc, struct{}{}); dup {
					errCh <- fmt.Errorf("duplicate ciphertext generated for (%d,%d)", id, i)
					return
				}
				dec, err := v.Decrypt(uid, purpose, enc)
				if err != nil || dec != plain {
					errCh <- fmt.Errorf("Decrypt(%d,%d) = (%q, %v), want %q", id, i, dec, err, plain)
					return
				}
				if _, err := v.Decrypt(uid+"-other", purpose, enc); err == nil {
					errCh <- fmt.Errorf("cross-tenant decrypt unexpectedly succeeded for (%d,%d)", id, i)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}

func TestKeyVaultPrefixConfusionAndSingleByteCiphertext(t *testing.T) {
	v, err := NewKeyVault(strings.Repeat("p", MinVaultSecretBytes), true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}

	// Prefix-only strings must fail length validation across all supported versions.
	for _, prefix := range []string{EncPrefixV1, EncPrefixV2, EncPrefixV3} {
		if _, err := v.Decrypt("u", "p", prefix); err == nil || !strings.Contains(err.Error(), "length") {
			t.Fatalf("expected length error for bare prefix %q, got %v", prefix, err)
		}
	}

	// Single-byte plaintext produces 12 (nonce) + 1 (ciphertext) + 16 (tag) = 29 raw bytes and round-trips cleanly.
	encOne, err := v.Encrypt("uid-one", "purpose-one", "x")
	if err != nil {
		t.Fatalf("Encrypt single byte: %v", err)
	}
	rawOne, err := base64.RawStdEncoding.DecodeString(strings.TrimPrefix(encOne, EncPrefixV2))
	if err != nil {
		t.Fatalf("DecodeString single byte: %v", err)
	}
	if len(rawOne) != 29 {
		t.Fatalf("expected 29 raw bytes for 1-byte plaintext, got %d", len(rawOne))
	}
	decOne, err := v.Decrypt("uid-one", "purpose-one", encOne)
	if err != nil || decOne != "x" {
		t.Fatalf("Decrypt single byte = (%q, %v), want ('x', nil)", decOne, err)
	}

	// Swapping any version prefix on a valid ciphertext must fail authentication.
	v2Body := strings.TrimPrefix(encOne, EncPrefixV2)
	for _, wrongPrefix := range []string{EncPrefixV1, EncPrefixV3} {
		if _, err := v.Decrypt("uid-one", "purpose-one", wrongPrefix+v2Body); err == nil {
			t.Fatalf("expected v2 ciphertext relabeled as %q to fail authentication", wrongPrefix)
		}
	}

	// Flipping nonce, ciphertext body, or tag bit on v2 ciphertext must fail authentication.
	for _, tc := range []struct {
		name string
		idx  int
	}{
		{"nonce", 0},
		{"ciphertext", 12},
		{"tag", len(rawOne) - 1},
	} {
		mut := append([]byte(nil), rawOne...)
		mut[tc.idx] ^= 0x01
		tok := EncPrefixV2 + base64.RawStdEncoding.EncodeToString(mut)
		if _, err := v.Decrypt("uid-one", "purpose-one", tok); err == nil {
			t.Fatalf("expected bit-flip in %s to fail authentication", tc.name)
		}
	}

	// Concurrent mixed-version (v1/v2/v3) decrypts and tamper rejections must be race-free.
	v1Enc := sealLegacyV1(t, v, "uid-mix", "gemini_key", "legacy-mix-val")
	v2Enc, err := v.Encrypt("uid-mix", "gemini_key", "v2-mix-val")
	if err != nil {
		t.Fatalf("Encrypt v2: %v", err)
	}
	v3Enc, err := v.Encrypt("org:uid-mix", "scope:key", "v3-mix-val")
	if err != nil {
		t.Fatalf("Encrypt v3: %v", err)
	}
	tamperedV2 := v2Enc[:len(v2Enc)-1] + "!"

	var wg sync.WaitGroup
	errCh := make(chan error, 16)
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				if got, err := v.Decrypt("uid-mix", "gemini_key", v1Enc); err != nil || got != "legacy-mix-val" {
					errCh <- fmt.Errorf("v1 decrypt = (%q, %v)", got, err)
					return
				}
				if got, err := v.Decrypt("uid-mix", "gemini_key", v2Enc); err != nil || got != "v2-mix-val" {
					errCh <- fmt.Errorf("v2 decrypt = (%q, %v)", got, err)
					return
				}
				if got, err := v.Decrypt("org:uid-mix", "scope:key", v3Enc); err != nil || got != "v3-mix-val" {
					errCh <- fmt.Errorf("v3 decrypt = (%q, %v)", got, err)
					return
				}
				if _, err := v.Decrypt("uid-mix", "gemini_key", tamperedV2); err == nil {
					errCh <- fmt.Errorf("expected tampered v2 decrypt to fail")
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}

package crypto

import (
	"encoding/base64"
	"strings"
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

package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
)

func TestVaultHardenR138_NewKeyVaultBoundariesAndNilReceiver(t *testing.T) {
	t.Parallel()

	// Vertical tab and form feed at edges are NOT trimmed by strings.Trim(" \t\r\n") and must be rejected.
	base32 := strings.Repeat("s", MinVaultSecretBytes)
	for name, bad := range map[string]string{
		"leading_vtab":   "\v" + base32,
		"trailing_vtab":  base32 + "\v",
		"leading_ff":     "\f" + base32,
		"trailing_ff":    base32 + "\f",
		"optional_short": strings.Repeat("s", MinVaultSecretBytes-1),
		"optional_ctrl":  strings.Repeat("s", 16) + "\x01" + strings.Repeat("s", 16),
		"utf8_31_bytes":  strings.Repeat("é", 15) + "a", // 31 bytes
	} {
		req := !strings.HasPrefix(name, "optional_")
		if _, err := NewKeyVault(bad, req); err == nil {
			t.Errorf("NewKeyVault(%s, req=%v) unexpectedly succeeded", name, req)
		}
	}

	// Exactly 32 bytes using multi-byte UTF-8 runes (16 runes) must succeed.
	utf8_32 := strings.Repeat("é", 16)
	if len(utf8_32) != MinVaultSecretBytes {
		t.Fatalf("test setup error: len=%d", len(utf8_32))
	}
	v, err := NewKeyVault(utf8_32, true)
	if err != nil {
		t.Fatalf("32-byte UTF-8 secret rejected: %v", err)
	}
	ct, err := v.Encrypt("u", "p", "dummy-utf8-val-r138")
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	if pt, err := v.Decrypt("u", "p", ct); err != nil || pt != "dummy-utf8-val-r138" {
		t.Fatalf("Decrypt = (%q, %v)", pt, err)
	}

	// Nil *KeyVault receiver: passthrough plaintext, refuse encrypted payloads.
	var nilVault *KeyVault
	if out, err := nilVault.Encrypt("u", "p", "  dummy-plain-r138  "); err != nil || out != "dummy-plain-r138" {
		t.Fatalf("nilVault.Encrypt = (%q, %v)", out, err)
	}
	if out, err := nilVault.Encrypt("u", "p", "   "); err != nil || out != "" {
		t.Fatalf("nilVault.Encrypt empty = (%q, %v)", out, err)
	}
	if out, err := nilVault.Decrypt("u", "p", "  dummy-plain-r138  "); err != nil || out != "dummy-plain-r138" {
		t.Fatalf("nilVault.Decrypt plaintext = (%q, %v)", out, err)
	}
	for _, enc := range []string{EncPrefixV1 + "AAAA", EncPrefixV2 + "AAAA", EncPrefixV3 + "AAAA"} {
		if _, err := nilVault.Decrypt("u", "p", enc); err == nil {
			t.Errorf("nilVault.Decrypt(%s) must fail", enc)
		}
	}

	// NeedsReencrypt whitespace and case sensitivity.
	if !NeedsReencrypt("  \t" + EncPrefixV1 + "abc\n") {
		t.Fatal("NeedsReencrypt must accept surrounding whitespace on enc:v1:")
	}
	for _, notV1 := range []string{"", "ENC:V1:abc", EncPrefixV2 + "abc", EncPrefixV3 + "abc"} {
		if NeedsReencrypt(notV1) {
			t.Errorf("NeedsReencrypt(%q) = true, want false", notV1)
		}
	}
}

func TestVaultHardenR138_BitFlipTamperingAndMultiColonAAD(t *testing.T) {
	t.Parallel()

	secret1 := strings.Repeat("a", MinVaultSecretBytes+4)
	secret2 := strings.Repeat("b", MinVaultSecretBytes+4)
	v1, err := NewKeyVault(secret1, true)
	if err != nil {
		t.Fatalf("NewKeyVault v1: %v", err)
	}
	v2, err := NewKeyVault(secret2, true)
	if err != nil {
		t.Fatalf("NewKeyVault v2: %v", err)
	}

	// Purpose containing ':' must also select enc:v3:.
	ctPurposeColon, err := v1.Encrypt("user-r138", "scope:gemini", "dummy-secret-r138")
	if err != nil || !strings.HasPrefix(ctPurposeColon, EncPrefixV3) {
		t.Fatalf("purpose colon Encrypt = (%q, %v)", ctPurposeColon, err)
	}
	if pt, err := v1.Decrypt(" user-r138 ", " scope:gemini ", "  "+ctPurposeColon+"  "); err != nil || pt != "dummy-secret-r138" {
		t.Fatalf("purpose colon Decrypt = (%q, %v)", pt, err)
	}

	// Multi-colon AAD ambiguity must fail authentication.
	ctMulti, err := v1.Encrypt("a:b:c", "d", "dummy-multi-r138")
	if err != nil || !strings.HasPrefix(ctMulti, EncPrefixV3) {
		t.Fatalf("multi-colon Encrypt = (%q, %v)", ctMulti, err)
	}
	for _, wrong := range [][2]string{{"a:b", "c:d"}, {"a", "b:c:d"}, {"a:b:c", "d:x"}} {
		if _, err := v1.Decrypt(wrong[0], wrong[1], ctMulti); err == nil {
			t.Errorf("multi-colon mismatch (%q, %q) unexpectedly decrypted", wrong[0], wrong[1])
		}
	}

	// Empty uid and purpose round-trip under enc:v2: and reject wrong master key.
	ctEmpty, err := v1.Encrypt("", "", "dummy-empty-aad-r138")
	if err != nil || !strings.HasPrefix(ctEmpty, EncPrefixV2) {
		t.Fatalf("empty AAD Encrypt = (%q, %v)", ctEmpty, err)
	}
	if pt, err := v1.Decrypt("", "", ctEmpty); err != nil || pt != "dummy-empty-aad-r138" {
		t.Fatalf("empty AAD Decrypt = (%q, %v)", pt, err)
	}
	if _, err := v2.Decrypt("", "", ctEmpty); err == nil {
		t.Fatal("wrong master secret must fail Decrypt")
	}

	// Single-bit flips across nonce, ciphertext, and GCM tag must all fail for v2 and v3.
	for _, tc := range []struct {
		prefix string
		uid    string
		purp   string
	}{
		{EncPrefixV2, "u-r138", "p-r138"},
		{EncPrefixV3, "u:r138", "p:r138"},
	} {
		ct, err := v1.Encrypt(tc.uid, tc.purp, "dummy-payload-for-bitflip")
		if err != nil {
			t.Fatalf("Encrypt %s: %v", tc.prefix, err)
		}
		raw, err := base64.RawStdEncoding.Strict().DecodeString(strings.TrimPrefix(ct, tc.prefix))
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		for _, pos := range []int{0, 12, len(raw) - 1} {
			tampered := append([]byte(nil), raw...)
			tampered[pos] ^= 0x01
			tamperedCT := tc.prefix + base64.RawStdEncoding.EncodeToString(tampered)
			if _, err := v1.Decrypt(tc.uid, tc.purp, tamperedCT); err == nil {
				t.Errorf("%s bit-flip at offset %d unexpectedly succeeded", tc.prefix, pos)
			}
		}
	}
}

func TestVaultHardenR138_FormatFingerprintAndRedactionEdgesRace(t *testing.T) {
	t.Parallel()

	// ValidateGeminiKeyFormat exact length boundaries (30 and 64).
	pfx := "AI" + "za"
	for _, tc := range []struct {
		name string
		in   string
		ok   bool
	}{
		{"len_29", pfx + strings.Repeat("a", 25), false},
		{"len_30", pfx + strings.Repeat("a", 26), true},
		{"len_64", pfx + strings.Repeat("Z", 60), true},
		{"len_65", pfx + strings.Repeat("Z", 61), false},
		{"trimmed_30", "  " + pfx + strings.Repeat("0", 26) + "\n", true},
		{"bad_char_plus", pfx + strings.Repeat("a", 25) + "+", false},
		{"bad_char_dot", pfx + strings.Repeat("a", 25) + ".", false},
		{"bad_char_space", pfx + strings.Repeat("a", 12) + " " + strings.Repeat("a", 13), false},
	} {
		err := ValidateGeminiKeyFormat(tc.in)
		if (err == nil) != tc.ok {
			t.Errorf("ValidateGeminiKeyFormat(%s): err=%v, wantOK=%v", tc.name, err, tc.ok)
		}
	}

	// Fingerprint exact rune boundaries.
	if got := Fingerprint("1234567"); got != "" {
		t.Fatalf("7 runes = %q, want empty", got)
	}
	if got := Fingerprint("  12345678  "); got != "1234…5678" {
		t.Fatalf("8 runes = %q, want 1234…5678", got)
	}
	if got := Fingerprint("123456789"); got != "1234…6789" {
		t.Fatalf("9 runes = %q, want 1234…6789", got)
	}
	if got := Fingerprint("1234\x7f5678"); got != "" {
		t.Fatalf("DEL control char = %q, want empty", got)
	}

	// RedactSecrets boundary cases with dynamically assembled dummy patterns.
	dummyBearer := "bearerDummyTokR138_" + strings.Repeat("B", 10)
	dummyKey := pfx + "UpperEnc%2D1234%5F567890123456"
	dummyOAuth := "ya" + "29%2E" + "abcd%2Defgh%5F1234567890"
	dummyRefresh := "1%2F%2F" + strings.Repeat("R", 22) + "%2D1"
	pemCertHdr := "-----" + "BEGIN CERTIFICATE" + "-----"
	pemCertEnd := "-----" + "END CERTIFICATE" + "-----"
	pemPrivHdr := "-----" + "BEGIN EC PRIVATE KEY" + "-----"

	cases := []struct {
		name   string
		in     string
		want   string
		forbid string
	}{
		{"uppercase_pct_api_key", "k=" + dummyKey, "[REDACTED_API_KEY]", "%2D1234"},
		{"uppercase_pct_oauth", "t=" + dummyOAuth, "[REDACTED_TOKEN]", "%2Defgh"},
		{"uppercase_pct_refresh", "r=" + dummyRefresh, "[REDACTED_TOKEN]", "%2F%2F"},
		{"bearer_after_delim", "auth%3aBearer%20" + dummyBearer + "%3D", "Bearer [REDACTED_TOKEN]", dummyBearer},
		{"bearer_word_prefix_kept", "xBearer " + dummyBearer, "xBearer " + dummyBearer, "REDACTED"},
		{"session_upper_pct3d", "shelfbox_session%3DsecretTok.99&ok=1", "shelfbox_session=[REDACTED_SESSION]&ok=1", "secretTok.99"},
		{"session_single_quoted", "c='shelfbox_session=\\'sq.val.123\\''", "[REDACTED_SESSION]", "sq.val.123"},
		{"session_word_prefix_kept", "my_shelfbox_session=keep.val", "my_shelfbox_session=keep.val", "REDACTED"},
		{"non_private_pem_kept", pemCertHdr + "\nPUBLIC_CERT_BODY\n" + pemCertEnd, "PUBLIC_CERT_BODY", "REDACTED"},
		{"truncated_ec_pem", "err=" + pemPrivHdr + "\nEC_DUMMY_BODY", "[REDACTED_PRIVATE_KEY]", "EC_DUMMY_BODY"},
	}
	for _, tc := range cases {
		got := RedactSecrets(tc.in)
		if !strings.Contains(got, tc.want) {
			t.Errorf("%s: got %q, missing %q", tc.name, got, tc.want)
		}
		if tc.forbid != "" && strings.Contains(got, tc.forbid) {
			t.Errorf("%s: leaked %q in %q", tc.name, tc.forbid, got)
		}
	}

	// Build a legacy enc:v1: ciphertext and exercise concurrent v1/v2/v3 + nil vault + redaction under -race.
	secret := strings.Repeat("c", MinVaultSecretBytes+6)
	vault, err := NewKeyVault(secret, true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}
	sum := sha256.Sum256([]byte(secret))
	blk, err := aes.NewCipher(sum[:])
	if err != nil {
		t.Fatalf("aes.NewCipher: %v", err)
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		t.Fatalf("cipher.NewGCM: %v", err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		t.Fatalf("rand: %v", err)
	}
	ctV1 := EncPrefixV1 + base64.RawStdEncoding.EncodeToString(gcm.Seal(nonce, nonce, []byte("legacy-r138"), []byte("u1:gemini")))

	var nilVault *KeyVault
	var wg sync.WaitGroup
	for g := 0; g < 10; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				if pt, err := vault.Decrypt("u1", "gemini", ctV1); err != nil || pt != "legacy-r138" {
					t.Errorf("Decrypt v1: (%q, %v)", pt, err)
					return
				}
				uid := fmt.Sprintf("t:%d", id)
				if i%2 == 0 {
					uid = fmt.Sprintf("t%d", id)
				}
				ct, err := vault.Encrypt(uid, "p", "val-r138")
				if err != nil {
					t.Errorf("Encrypt: %v", err)
					return
				}
				if pt, err := vault.Decrypt(uid, "p", ct); err != nil || pt != "val-r138" {
					t.Errorf("Decrypt: (%q, %v)", pt, err)
					return
				}
				if _, err := nilVault.Decrypt(uid, "p", ct); err == nil {
					t.Errorf("nilVault unexpectedly decrypted %q", ct)
					return
				}
				if out := RedactSecrets("Bearer " + dummyBearer); strings.Contains(out, dummyBearer) {
					t.Errorf("concurrent RedactSecrets leaked bearer")
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

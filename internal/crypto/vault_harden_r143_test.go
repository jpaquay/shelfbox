package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"strings"
	"sync"
	"testing"
)

func TestVaultHardenR143_UTF8ByteLengthZeroKeyV1AndV3NonColonIsolation(t *testing.T) {
	t.Parallel()

	// MinVaultSecretBytes counts bytes, not runes: 16 two-byte runes = 32 bytes succeeds; 15 = 30 fails.
	if _, err := NewKeyVault(strings.Repeat("\u00e9", 15), true); err == nil {
		t.Fatal("expected 30-byte multibyte secret to fail")
	}
	if _, err := NewKeyVault(strings.Repeat("\xff", MinVaultSecretBytes), true); err == nil {
		t.Fatal("expected invalid UTF-8 secret to fail")
	}
	secret32 := strings.Repeat("\u00e9", 16)
	v, err := NewKeyVault(secret32, true)
	if err != nil {
		t.Fatalf("expected 32-byte multibyte secret to succeed: %v", err)
	}

	// Repeated Encrypt calls produce distinct nonces/ciphertexts and recover trimmed multiline plaintext.
	ct1, err := v.Encrypt("tenant-a", "gemini", "  line1\nline2-\u2713  ")
	if err != nil {
		t.Fatalf("Encrypt 1: %v", err)
	}
	ct2, err := v.Encrypt("tenant-a", "gemini", "line1\nline2-\u2713")
	if err != nil {
		t.Fatalf("Encrypt 2: %v", err)
	}
	if ct1 == ct2 {
		t.Fatal("expected distinct ciphertexts for repeated Encrypt calls")
	}
	if got, err := v.Decrypt("tenant-a", "gemini", ct1); err != nil || got != "line1\nline2-\u2713" {
		t.Fatalf("Decrypt ct1 = (%q, %v)", got, err)
	}

	// Manually constructed vault with zero keyV1 rejects enc:v1: while keeping enc:v2: working.
	partial := &KeyVault{keyV2: v.keyV2, hasKey: true, Required: true}
	if _, err := partial.Decrypt("tenant-a", "gemini", EncPrefixV1+strings.TrimPrefix(ct1, EncPrefixV2)); err == nil || !strings.Contains(err.Error(), "not initialized") {
		t.Fatalf("zero keyV1 Decrypt err = %v, want not initialized", err)
	}
	if got, err := partial.Decrypt("tenant-a", "gemini", ct1); err != nil || got != "line1\nline2-\u2713" {
		t.Fatalf("partial vault v2 Decrypt = (%q, %v)", got, err)
	}

	// Manually crafted enc:v3: for non-colon (uid, purpose) decrypts cleanly under v3,
	// while relabeling it as enc:v2: fails authentication.
	derived, err := hkdf.Key(sha256.New, []byte(secret32), []byte(hkdfSaltV2), hkdfInfoV2, 32)
	if err != nil {
		t.Fatalf("hkdf.Key: %v", err)
	}
	blk, err := aes.NewCipher(derived)
	if err != nil {
		t.Fatalf("aes.NewCipher: %v", err)
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		t.Fatalf("cipher.NewGCM: %v", err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		t.Fatalf("rand.Reader: %v", err)
	}
	sealed := gcm.Seal(nonce, nonce, []byte("noncolon-v3"), lengthPrefixedAAD("user1", "purpose1"))
	v3Body := base64.RawStdEncoding.EncodeToString(sealed)
	if got, err := v.Decrypt("user1", "purpose1", EncPrefixV3+v3Body); err != nil || got != "noncolon-v3" {
		t.Fatalf("Decrypt non-colon v3 = (%q, %v)", got, err)
	}
	if _, err := v.Decrypt("user1", "purpose1", EncPrefixV2+v3Body); err == nil {
		t.Fatal("enc:v3: body relabeled as enc:v2: must fail authentication")
	}

	// Optional vault without secret passes plaintext through, but rejects enc:v3:.
	optEmpty, err := NewKeyVault("", false)
	if err != nil {
		t.Fatalf("NewKeyVault optional empty: %v", err)
	}
	if got, err := optEmpty.Encrypt("u", "p", "plain-r143"); err != nil || got != "plain-r143" {
		t.Fatalf("optEmpty.Encrypt = (%q, %v)", got, err)
	}
	if got, err := optEmpty.Decrypt("u", "p", "plain-r143"); err != nil || got != "plain-r143" {
		t.Fatalf("optEmpty.Decrypt plaintext = (%q, %v)", got, err)
	}
	if _, err := optEmpty.Decrypt("u", "p", EncPrefixV3+v3Body); err == nil {
		t.Fatal("optEmpty.Decrypt enc:v3: must fail closed")
	}

	// Fingerprint rune boundaries & invalid inputs.
	if got := Fingerprint("\u03b1\u03b2\u03b3\u03b4\u03b5\u03b6\u03b7"); got != "" {
		t.Fatalf("7-rune Fingerprint = %q, want empty", got)
	}
	if got := Fingerprint("\u00a0\u03b1\u03b2\u03b3\u03b4\u03b5\u03b6\u03b7\u03b8\u00a0"); got != "\u03b1\u03b2\u03b3\u03b4\u2026\u03b5\u03b6\u03b7\u03b8" {
		t.Fatalf("8-rune Fingerprint = %q", got)
	}
	if got := Fingerprint("abcd\x00efgh"); got != "" {
		t.Fatalf("control-char Fingerprint = %q, want empty", got)
	}
	if got := Fingerprint("abcd\xffefgh"); got != "" {
		t.Fatalf("invalid-UTF8 Fingerprint = %q, want empty", got)
	}
}

func TestVaultHardenR143_RedactTruncatedPEMMixedBlocksAndConcurrentRace(t *testing.T) {
	t.Parallel()

	// Split PEM markers so no literal header/footer string is embedded in source.
	beginPEM := "-----BE" + "GIN PRIVATE KEY-----"
	endPEM := "-----E" + "ND PRIVATE KEY-----"
	beginRSA := "-----BE" + "GIN RSA PRIVATE KEY-----"
	endRSA := "-----E" + "ND RSA PRIVATE KEY-----"

	unterminatedThenComplete := "pre " + beginPEM + "\nBODY_ONE_R143\nmid " + beginRSA + "\nBODY_TWO_R143\n" + endRSA + " trailing_ok_r143"
	got := RedactSecrets(unterminatedThenComplete)
	if strings.Contains(got, "BODY_ONE_R143") || strings.Contains(got, "BODY_TWO_R143") {
		t.Fatalf("PEM body leaked: %q", got)
	}
	if !strings.Contains(got, "[REDACTED_PRIVATE_KEY]") || !strings.Contains(got, "trailing_ok_r143") {
		t.Fatalf("unexpected PEM redaction output: %q", got)
	}

	completeThenTruncated := beginPEM + "\nCOMPLETE_R143\n" + endPEM + " ok_mid " + beginRSA + "\nTRUNC_R143"
	got = RedactSecrets(completeThenTruncated)
	if strings.Contains(got, "COMPLETE_R143") || strings.Contains(got, "TRUNC_R143") {
		t.Fatalf("complete+truncated PEM leaked: %q", got)
	}

	// Session cookie and Bearer delimiter edge cases using generic dummy payloads.
	dummyBearer := "dummyB" + strings.Repeat("z", 20)
	dummySession := "dummySessVal12345"
	redactionCases := []struct {
		name   string
		input  string
		absent string
		want   string
	}{
		{
			name:   "escaped_double_quoted_session",
			input:  `{"cookie":"shelfbox_session=\"` + dummySession + `\"; ok=1"}`,
			absent: dummySession,
			want:   "shelfbox_session=[REDACTED_SESSION]",
		},
		{
			name:   "uppercase_percent_3D_session",
			input:  "shelfbox_session%3D" + dummySession + "&done=1",
			absent: dummySession,
			want:   "shelfbox_session=[REDACTED_SESSION]&done=1",
		},
		{
			name:   "empty_session_value_intact",
			input:  "shelfbox_session=; next=ok",
			absent: "[REDACTED_SESSION]",
			want:   "shelfbox_session=; next=ok",
		},
		{
			name:   "bearer_encoded_padding_and_slash",
			input:  "hdr%20Bearer%09" + dummyBearer + "%2B%2F%3D%3D",
			absent: dummyBearer,
			want:   "Bearer [REDACTED_TOKEN]",
		},
	}
	for _, tc := range redactionCases {
		res := RedactSecrets(tc.input)
		if tc.absent != "" && strings.Contains(res, tc.absent) {
			t.Errorf("%s: leaked %q in %q", tc.name, tc.absent, res)
		}
		if tc.want != "" && !strings.Contains(res, tc.want) {
			t.Errorf("%s: got %q, want substring %q", tc.name, res, tc.want)
		}
	}

	// Concurrent -race stress across vault and redaction helpers.
	v, err := NewKeyVault(strings.Repeat("v", MinVaultSecretBytes), true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}
	validDummyFmt := "AI" + "za" + strings.Repeat("0", 26)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 30; i++ {
				ct, err := v.Encrypt("org:team", "slot:a", "dummy-payload-r143")
				if err != nil {
					t.Errorf("Encrypt: %v", err)
					return
				}
				if NeedsReencrypt(ct) {
					t.Errorf("enc:v3: must not need reencrypt")
					return
				}
				pt, err := v.Decrypt("org:team", "slot:a", ct)
				if err != nil || pt != "dummy-payload-r143" {
					t.Errorf("Decrypt = (%q, %v)", pt, err)
					return
				}
				if err := ValidateGeminiKeyFormat(validDummyFmt); err != nil {
					t.Errorf("ValidateGeminiKeyFormat: %v", err)
					return
				}
				if fp := Fingerprint(validDummyFmt); fp == "" {
					t.Errorf("Fingerprint returned empty")
					return
				}
				out := RedactSecrets("Authorization: Bearer " + dummyBearer + " " + completeThenTruncated)
				if strings.Contains(out, dummyBearer) || strings.Contains(out, "TRUNC_R143") {
					t.Errorf("concurrent RedactSecrets leak: %q", out)
					return
				}
			}
		}()
	}
	wg.Wait()
}

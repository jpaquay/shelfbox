package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"strings"
	"sync"
	"testing"
)

func TestVaultHardenR147_UTF8SecretKeyV1ZeroAndCrossVersionEdges(t *testing.T) {
	t.Parallel()

	// Optional vault with empty/whitespace secret passes plaintext through trimmed,
	// yet rejects any enc:v* prefixed ciphertext.
	optVault, err := NewKeyVault("  \t\r\n  ", false)
	if err != nil {
		t.Fatalf("NewKeyVault optional empty: %v", err)
	}
	if got, err := optVault.Encrypt("u", "p", "  dummy-plain-r147  "); err != nil || got != "dummy-plain-r147" {
		t.Fatalf("optVault.Encrypt = (%q, %v)", got, err)
	}
	for _, pref := range []string{EncPrefixV1, EncPrefixV2, EncPrefixV3} {
		if _, err := optVault.Decrypt("u", "p", pref+"AAAA"); err == nil {
			t.Errorf("optVault.Decrypt(%s) must fail without key", pref)
		}
	}

	// Control characters and non-ASCII edge spaces must fail even when required=false.
	for _, bad := range []string{"\x00", "\u00a0", strings.Repeat("a", MinVaultSecretBytes) + "\xff"} {
		if _, err := NewKeyVault(bad, false); err == nil {
			t.Errorf("expected invalid optional secret %q to fail", bad)
		}
	}

	// UTF-8 byte length boundary: 16 two-byte runes = 32 bytes (accepted); 31 bytes (rejected).
	if _, err := NewKeyVault(strings.Repeat("é", 15)+"a", true); err == nil {
		t.Fatal("expected 31-byte UTF-8 secret to be rejected")
	}
	utf8Secret := strings.Repeat("é", 16)
	v, err := NewKeyVault(utf8Secret, true)
	if err != nil {
		t.Fatalf("expected 32-byte UTF-8 secret to succeed: %v", err)
	}

	// Encrypt trims plaintext whitespace; Decrypt trims ciphertext whitespace.
	ctV2, err := v.Encrypt("tenant-r147", "slot-r147", "  dummy-val-r147  ")
	if err != nil {
		t.Fatalf("Encrypt v2: %v", err)
	}
	if !strings.HasPrefix(ctV2, EncPrefixV2) {
		t.Fatalf("expected enc:v2: prefix, got %q", ctV2)
	}
	if pt, err := v.Decrypt("tenant-r147", "slot-r147", "  "+ctV2+" \n "); err != nil || pt != "dummy-val-r147" {
		t.Fatalf("Decrypt trimmed v2 = (%q, %v)", pt, err)
	}

	// Cross-version prefix swapping must fail authentication/decryption.
	rawV2Payload := strings.TrimPrefix(ctV2, EncPrefixV2)
	for _, swapped := range []string{EncPrefixV1 + rawV2Payload, EncPrefixV3 + rawV2Payload} {
		if _, err := v.Decrypt("tenant-r147", "slot-r147", swapped); err == nil {
			t.Errorf("expected swapped prefix ciphertext to fail: %q", swapped[:10])
		}
	}

	// Empty payload, nonce-only payload, and bit-flipped ciphertext must all fail.
	for _, pref := range []string{EncPrefixV1, EncPrefixV2, EncPrefixV3} {
		if _, err := v.Decrypt("tenant-r147", "slot-r147", pref); err == nil {
			t.Errorf("empty payload for %s must fail", pref)
		}
	}
	decoded, err := base64.RawStdEncoding.Strict().DecodeString(rawV2Payload)
	if err != nil {
		t.Fatalf("decode rawV2Payload: %v", err)
	}
	nonceOnly := EncPrefixV2 + base64.RawStdEncoding.EncodeToString(decoded[:12])
	if _, err := v.Decrypt("tenant-r147", "slot-r147", nonceOnly); err == nil {
		t.Fatal("expected nonce-only ciphertext to fail")
	}
	decoded[len(decoded)-1] ^= 0x01
	flipped := EncPrefixV2 + base64.RawStdEncoding.EncodeToString(decoded)
	if _, err := v.Decrypt("tenant-r147", "slot-r147", flipped); err == nil {
		t.Fatal("expected bit-flipped ciphertext to fail")
	}

	// Zero keyV1 rejects enc:v1: while keyV2 remains functional for enc:v2:.
	zeroV1 := &KeyVault{keyV2: v.keyV2, hasKey: true, Required: true}
	if _, err := zeroV1.Decrypt("tenant-r147", "slot-r147", EncPrefixV1+"AAAA"); err == nil || !strings.Contains(err.Error(), "not initialized") {
		t.Fatalf("zeroV1.Decrypt err = %v, want not initialized", err)
	}
	if pt, err := zeroV1.Decrypt("tenant-r147", "slot-r147", ctV2); err != nil || pt != "dummy-val-r147" {
		t.Fatalf("zeroV1.Decrypt v2 = (%q, %v)", pt, err)
	}

	// Legacy enc:v1: ciphertext round-trips and reports NeedsReencrypt == true.
	blk, err := aes.NewCipher(v.keyV1[:])
	if err != nil {
		t.Fatalf("aes.NewCipher: %v", err)
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		t.Fatalf("cipher.NewGCM: %v", err)
	}
	nonce := []byte("0123456789ab")
	sealedV1 := gcm.Seal(nonce, nonce, []byte("legacy-dummy-r147"), []byte("tenant-r147:slot-r147"))
	ctV1 := EncPrefixV1 + base64.RawStdEncoding.EncodeToString(sealedV1)
	if !NeedsReencrypt(ctV1) {
		t.Fatal("expected enc:v1: ciphertext to require re-encryption")
	}
	if pt, err := v.Decrypt("tenant-r147", "slot-r147", ctV1); err != nil || pt != "legacy-dummy-r147" {
		t.Fatalf("Decrypt v1 = (%q, %v)", pt, err)
	}

	// Required vault rejects unencrypted values.
	if _, err := v.Decrypt("tenant-r147", "slot-r147", "plain-not-encrypted"); err == nil {
		t.Fatal("expected required vault to reject plaintext stored secret")
	}
	// Verify v.keyV1 matches SHA-256 of secret.
	if v.keyV1 != sha256.Sum256([]byte(utf8Secret)) {
		t.Fatal("unexpected keyV1 derivation")
	}
}

func TestVaultHardenR147_RedactDelimitersMultiPEMAndFingerprintRace(t *testing.T) {
	t.Parallel()

	pRef := "1/" + "/"
	pRefEnc := "1%2F%2F"
	pKey := "AI" + "za"
	beginRSA := "-----be" + "gin rsa private key-----"
	endRSA := "-----e" + "nd rsa private key-----"
	beginPK := "-----BE" + "GIN PRIVATE KEY-----"
	endPK := "-----E" + "ND PRIVATE KEY-----"

	dummyBearer := "tokR147" + strings.Repeat("x", 18) + "%3d"
	dummySessA := "sessAlpha147"
	dummySessB := "sessBeta147"
	dummyRef19 := pRef + strings.Repeat("r", 19)
	dummyRef20 := pRef + strings.Repeat("r", 20)
	dummyRefEnc := pRefEnc + strings.Repeat("q", 16) + "%2D%5F" + "zz"

	cases := []struct {
		name   string
		in     string
		absent string
		want   string
	}{
		{
			name:   "refresh_19_chars_not_redacted",
			in:     "rt=" + dummyRef19,
			absent: "[REDACTED_TOKEN]",
			want:   dummyRef19,
		},
		{
			name:   "refresh_20_chars_redacted",
			in:     "rt=" + dummyRef20,
			absent: dummyRef20,
			want:   "[REDACTED_TOKEN]",
		},
		{
			name:   "refresh_encoded_slashes_redacted",
			in:     "rt=" + dummyRefEnc + "&x=1",
			absent: dummyRefEnc,
			want:   "[REDACTED_TOKEN]&x=1",
		},
		{
			name:   "bearer_tab_encoded_and_delim",
			in:     "a%26Bearer%09" + dummyBearer + "&ok=1",
			absent: dummyBearer,
			want:   "Bearer [REDACTED_TOKEN]&ok=1",
		},
		{
			name:   "bearer_prefixed_ident_not_redacted",
			in:     "myBearer " + dummyBearer,
			absent: "[REDACTED_TOKEN]",
			want:   "myBearer " + dummyBearer,
		},
		{
			name:   "two_session_cookies_both_redacted",
			in:     "a=1; shelfbox_session=" + dummySessA + "; b=2; shelfbox_session=\"" + dummySessB + "\"",
			absent: dummySessA,
			want:   "a=1; shelfbox_session=[REDACTED_SESSION]; b=2; shelfbox_session=[REDACTED_SESSION]",
		},
		{
			name:   "two_pem_blocks_preserve_middle",
			in:     beginRSA + "\nONE_R147\n" + endRSA + " MID " + beginPK + "\nTWO_R147\n" + endPK,
			absent: "ONE_R147",
			want:   "[REDACTED_PRIVATE_KEY] MID [REDACTED_PRIVATE_KEY]",
		},
		{
			name:   "complete_then_truncated_pem_preserves_middle",
			in:     beginPK + "\nFIRST_R147\n" + endPK + " KEEP " + beginRSA + "\nTRUNC_R147",
			absent: "TRUNC_R147",
			want:   "[REDACTED_PRIVATE_KEY] KEEP [REDACTED_PRIVATE_KEY]",
		},
	}
	for _, tc := range cases {
		out := RedactSecrets(tc.in)
		if tc.absent != "" && strings.Contains(out, tc.absent) {
			t.Errorf("%s: leaked %q in %q", tc.name, tc.absent, out)
		}
		if tc.want != "" && !strings.Contains(out, tc.want) {
			t.Errorf("%s: got %q, want substring %q", tc.name, out, tc.want)
		}
	}

	// Fingerprint counts Unicode runes (7 -> "", 8 -> first4…last4).
	if got := Fingerprint("αβγδεζη"); got != "" {
		t.Fatalf("7-rune Fingerprint = %q, want empty", got)
	}
	if got := Fingerprint("αβγδεζηθ"); got != "αβγδ…εζηθ" {
		t.Fatalf("8-rune Fingerprint = %q, want αβγδ…εζηθ", got)
	}

	// ValidateGeminiKeyFormat trims whitespace and accepts 30-char dummy format.
	dummyKey := pKey + strings.Repeat("k", 26)
	if err := ValidateGeminiKeyFormat("\n  " + dummyKey + " \t "); err != nil {
		t.Fatalf("ValidateGeminiKeyFormat trimmed valid key failed: %v", err)
	}

	// Concurrent -race stress across vault and helpers.
	v, err := NewKeyVault(strings.Repeat("v", MinVaultSecretBytes), true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				ct, err := v.Encrypt("org:a", "svc:b", "dummy-race-r147")
				if err != nil {
					t.Errorf("Encrypt: %v", err)
					return
				}
				pt, err := v.Decrypt("org:a", "svc:b", ct)
				if err != nil || pt != "dummy-race-r147" {
					t.Errorf("Decrypt = (%q, %v)", pt, err)
					return
				}
				out := RedactSecrets("shelfbox_session=" + dummySessA + " " + beginPK + "\nHIDE")
				if strings.Contains(out, dummySessA) || strings.Contains(out, "HIDE") {
					t.Errorf("concurrent RedactSecrets leak: %q", out)
					return
				}
				if got := Fingerprint(dummyKey); got == "" {
					t.Errorf("unexpected empty Fingerprint")
					return
				}
			}
		}()
	}
	wg.Wait()
}

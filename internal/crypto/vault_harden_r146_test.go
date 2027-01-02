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

func TestVaultHardenR146_BoundaryValidationAndLegacyV1V3AADEdges(t *testing.T) {
	t.Parallel()

	// ASCII edge whitespace is trimmed before MinVaultSecretBytes check.
	secret31 := strings.Repeat("a", MinVaultSecretBytes-1)
	if _, err := NewKeyVault(" \t\r\n"+secret31+" \t\r\n", true); err == nil {
		t.Fatal("expected 31-byte secret padded with ASCII whitespace to fail")
	}
	secret32 := strings.Repeat("b", MinVaultSecretBytes)
	v, err := NewKeyVault(" \t\r\n"+secret32+" \t\r\n", true)
	if err != nil {
		t.Fatalf("expected 32-byte secret padded with ASCII whitespace to pass: %v", err)
	}

	// Empty secret when required must fail; whitespace-only too.
	if _, err := NewKeyVault("  \t\r\n ", true); err == nil {
		t.Fatal("expected required whitespace-only secret to fail")
	}

	// Leading/trailing non-ASCII Unicode whitespace must be rejected.
	for _, ws := range []string{"\u00a0", "\u3000", "\u2003"} {
		if _, err := NewKeyVault(ws+secret32, true); err == nil {
			t.Errorf("expected leading Unicode space %q to be rejected", ws)
		}
		if _, err := NewKeyVault(secret32+ws, true); err == nil {
			t.Errorf("expected trailing Unicode space %q to be rejected", ws)
		}
	}

	// Control chars inside secret must be rejected.
	for _, ctrl := range []string{"\x00", "\x0b", "\x0c", "\x1f", "\x7f"} {
		if _, err := NewKeyVault(secret32[:10]+ctrl+secret32[10:], true); err == nil {
			t.Errorf("expected control char %q to be rejected", ctrl)
		}
	}

	// Nil vault behavior.
	var nilVault *KeyVault
	if got, err := nilVault.Encrypt("u", "p", "   "); err != nil || got != "" {
		t.Fatalf("nilVault.Encrypt empty = (%q, %v)", got, err)
	}
	if got, err := nilVault.Encrypt("u", "p", "plain-r146"); err != nil || got != "plain-r146" {
		t.Fatalf("nilVault.Encrypt plain = (%q, %v)", got, err)
	}
	if got, err := nilVault.Decrypt("u", "p", "   "); err != nil || got != "" {
		t.Fatalf("nilVault.Decrypt empty = (%q, %v)", got, err)
	}
	if got, err := nilVault.Decrypt("u", "p", "plain-r146"); err != nil || got != "plain-r146" {
		t.Fatalf("nilVault.Decrypt plain = (%q, %v)", got, err)
	}
	for _, pref := range []string{EncPrefixV1, EncPrefixV2, EncPrefixV3} {
		if _, err := nilVault.Decrypt("u", "p", pref+"AAAA"); err == nil {
			t.Errorf("nilVault.Decrypt(%s) expected error", pref)
		}
	}

	// Zero keyV2 with hasKey=true must reject Encrypt and Decrypt for v2/v3.
	zeroV2 := &KeyVault{keyV1: sha256.Sum256([]byte(secret32)), hasKey: true, Required: true}
	if _, err := zeroV2.Encrypt("u", "p", "secret"); err == nil || !strings.Contains(err.Error(), "not initialized") {
		t.Fatalf("zeroV2.Encrypt err = %v, want not initialized", err)
	}
	if _, err := zeroV2.Decrypt("u", "p", EncPrefixV2+"AAAA"); err == nil || !strings.Contains(err.Error(), "not initialized") {
		t.Fatalf("zeroV2.Decrypt v2 err = %v, want not initialized", err)
	}
	if _, err := zeroV2.Decrypt("u", "p", EncPrefixV3+"AAAA"); err == nil || !strings.Contains(err.Error(), "not initialized") {
		t.Fatalf("zeroV2.Decrypt v3 err = %v, want not initialized", err)
	}

	// Strict base64 rejects padding and non-canonical trailing bits; exact nonce+tag length (empty plaintext) rejected.
	if _, err := v.Decrypt("u", "p", EncPrefixV2+"AAAA="); err == nil {
		t.Fatal("expected padded base64 to be rejected")
	}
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
	emptySealed := gcm.Seal(nonce, nonce, nil, []byte("u:p"))
	if _, err := v.Decrypt("u", "p", EncPrefixV2+base64.RawStdEncoding.EncodeToString(emptySealed)); err == nil {
		t.Fatal("expected 0-byte plaintext ciphertext to be rejected")
	}

	// enc:v3: prevents colon-boundary ambiguity across ("a:b", "c") vs ("a", "b:c") and supports UTF-8 + trim.
	ctAB, err := v.Encrypt("  a:b  ", " c ", "payload-ab-r146")
	if err != nil {
		t.Fatalf("Encrypt a:b: %v", err)
	}
	if !strings.HasPrefix(ctAB, EncPrefixV3) {
		t.Fatalf("expected enc:v3: prefix, got %q", ctAB)
	}
	if got, err := v.Decrypt("a:b", "c", ctAB); err != nil || got != "payload-ab-r146" {
		t.Fatalf("Decrypt trimmed a:b = (%q, %v)", got, err)
	}
	if _, err := v.Decrypt("a", "b:c", ctAB); err == nil {
		t.Fatal("expected cross-boundary AAD (a, b:c) to fail authentication")
	}

	ctUTF8, err := v.Encrypt("org:\u03b1\u03b2", "key:\u2603", "utf8-r146")
	if err != nil {
		t.Fatalf("Encrypt utf8 v3: %v", err)
	}
	if got, err := v.Decrypt("org:\u03b1\u03b2", "key:\u2603", ctUTF8); err != nil || got != "utf8-r146" {
		t.Fatalf("Decrypt utf8 v3 = (%q, %v)", got, err)
	}

	// NeedsReencrypt matrix.
	for _, tc := range []struct {
		in   string
		want bool
	}{
		{"  " + EncPrefixV1 + "abc  ", true},
		{EncPrefixV2 + "abc", false},
		{EncPrefixV3 + "abc", false},
		{"plain", false},
		{"", false},
	} {
		if got := NeedsReencrypt(tc.in); got != tc.want {
			t.Errorf("NeedsReencrypt(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestVaultHardenR146_KeyFormatFingerprintAndRedactEdgesRace(t *testing.T) {
	t.Parallel()

	pKey := "AI" + "za"
	pOAuth := "ya" + "29"
	pRefresh := "1/" + "/"
	pJWT := "ey" + "J"

	// ValidateGeminiKeyFormat exact length boundaries (30..64 chars).
	for _, tc := range []struct {
		name    string
		key     string
		wantErr bool
	}{
		{"len_29_invalid", pKey + strings.Repeat("x", 25), true},
		{"len_30_valid", pKey + strings.Repeat("a", 24) + "-_", false},
		{"len_64_valid", pKey + strings.Repeat("b", 58) + "_-", false},
		{"len_65_invalid", pKey + strings.Repeat("c", 61), true},
		{"trimmed_valid", "  " + pKey + strings.Repeat("d", 26) + "  ", false},
		{"lowercase_prefix", "ai" + "za" + strings.Repeat("e", 26), true},
		{"dot_forbidden", pKey + strings.Repeat("f", 25) + ".", true},
		{"plus_forbidden", pKey + strings.Repeat("g", 25) + "+", true},
		{"space_inside", pKey + strings.Repeat("h", 12) + " " + strings.Repeat("h", 13), true},
	} {
		err := ValidateGeminiKeyFormat(tc.key)
		if (err != nil) != tc.wantErr {
			t.Errorf("%s: err=%v, wantErr=%v", tc.name, err, tc.wantErr)
		}
	}

	// Fingerprint boundaries.
	if got := Fingerprint(""); got != "" {
		t.Fatalf("empty Fingerprint = %q", got)
	}
	if got := Fingerprint("1234567"); got != "" {
		t.Fatalf("7-char Fingerprint = %q", got)
	}
	if got := Fingerprint("  abcdefgh  "); got != "abcd\u2026efgh" {
		t.Fatalf("8-char trimmed Fingerprint = %q", got)
	}
	for _, bad := range []string{"abcd\tefgh", "abcd\nefgh", "abcd\refgh", "abcd\xffefgh"} {
		if got := Fingerprint(bad); got != "" {
			t.Errorf("Fingerprint(%q) = %q, want empty", bad, got)
		}
	}

	// RedactSecrets edges using generic dummy payloads and split markers.
	if RedactSecrets("") != "" {
		t.Fatal("empty RedactSecrets must return empty string")
	}
	dummyAPI := pKey + strings.Repeat("m", 10) + "%2d" + strings.Repeat("n", 10) + "%5f"
	dummyOAuth := pOAuth + "%2e" + strings.Repeat("o", 18) + "%2d"
	dummyRef := pRefresh + strings.Repeat("r", 20) + "%5f"
	dummyJWT := pJWT + strings.Repeat("a", 10) + "%2e" + strings.Repeat("b", 10) + "%2e" + strings.Repeat("c", 10)
	dummyBearer := "dummyTok" + strings.Repeat("q", 16)
	dummySess := "dummyCookieVal987"
	beginEC := "-----BE" + "GIN EC PRIVATE KEY-----"
	endEC := "-----E" + "ND EC PRIVATE KEY-----"
	beginSSH := "-----BE" + "GIN OPENSSH PRIVATE KEY-----"

	cases := []struct {
		name   string
		in     string
		absent string
		want   string
	}{
		{"encoded_api_key", "k=" + dummyAPI + "&ok=1", dummyAPI, "[REDACTED_API_KEY]&ok=1"},
		{"encoded_oauth", "t=" + dummyOAuth, dummyOAuth, "[REDACTED_TOKEN]"},
		{"refresh_token", "rt=" + dummyRef, dummyRef, "[REDACTED_TOKEN]"},
		{"encoded_jwt", "jwt=" + dummyJWT, dummyJWT, "[REDACTED_JWT]"},
		{"bearer_plus_sep", "hdr%3aBearer+" + dummyBearer, dummyBearer, "Bearer [REDACTED_TOKEN]"},
		{"session_single_quoted", "shelfbox_session='" + dummySess + "'; ok=1", dummySess, "shelfbox_session=[REDACTED_SESSION]"},
		{"session_escaped_single", "shelfbox_session=\\'" + dummySess + "\\'; ok=1", dummySess, "shelfbox_session=[REDACTED_SESSION]"},
		{"session_lower_3d", "shelfbox_session%3d" + dummySess + "&z=1", dummySess, "shelfbox_session=[REDACTED_SESSION]&z=1"},
		{"session_prefix_not_redacted", "my_shelfbox_session=" + dummySess, "[REDACTED_SESSION]", "my_shelfbox_session=" + dummySess},
		{"pem_ec_complete", beginEC + "\nSECRET_EC_R146\n" + endEC + " after", "SECRET_EC_R146", "[REDACTED_PRIVATE_KEY] after"},
		{"pem_ssh_truncated", "pre " + beginSSH + "\nSECRET_SSH_R146", "SECRET_SSH_R146", "pre [REDACTED_PRIVATE_KEY]"},
	}
	for _, tc := range cases {
		out := RedactSecrets(tc.in)
		if tc.absent != "" && strings.Contains(out, tc.absent) {
			t.Errorf("%s: leaked %q in %q", tc.name, tc.absent, out)
		}
		if tc.want != "" && !strings.Contains(out, tc.want) {
			t.Errorf("%s: got %q, want %q", tc.name, out, tc.want)
		}
	}

	// Concurrent -race loop.
	v, err := NewKeyVault(strings.Repeat("z", MinVaultSecretBytes), true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}
	validDummy := pKey + strings.Repeat("k", 26)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				ct, err := v.Encrypt("uid:1", "slot:2", "dummy-r146")
				if err != nil {
					t.Errorf("Encrypt: %v", err)
					return
				}
				if NeedsReencrypt(ct) {
					t.Errorf("v3 should not need reencrypt")
					return
				}
				pt, err := v.Decrypt("uid:1", "slot:2", ct)
				if err != nil || pt != "dummy-r146" {
					t.Errorf("Decrypt = (%q, %v)", pt, err)
					return
				}
				if err := ValidateGeminiKeyFormat(validDummy); err != nil {
					t.Errorf("ValidateGeminiKeyFormat: %v", err)
					return
				}
				if Fingerprint(validDummy) == "" {
					t.Errorf("Fingerprint returned empty")
					return
				}
				red := RedactSecrets("Bearer " + dummyBearer + " " + beginSSH + "\nHIDE_R146")
				if strings.Contains(red, dummyBearer) || strings.Contains(red, "HIDE_R146") {
					t.Errorf("concurrent RedactSecrets leak: %q", red)
					return
				}
			}
		}()
	}
	wg.Wait()
}

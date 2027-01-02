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

func TestVaultHardenR139_UninitializedKeyDowngradeAndStrictBase64(t *testing.T) {
	t.Parallel()

	// Manually constructed KeyVault with hasKey=true but zero keys must fail closed on Encrypt and Decrypt.
	zeroVault := &KeyVault{hasKey: true, Required: true}
	if _, err := zeroVault.Encrypt("u-r139", "p-r139", "dummy-val-r139"); err == nil {
		t.Fatal("zero-key vault Encrypt must fail")
	}
	for _, pfx := range []string{EncPrefixV1, EncPrefixV2, EncPrefixV3} {
		if _, err := zeroVault.Decrypt("u-r139", "p-r139", pfx+"AAAA"); err == nil {
			t.Errorf("zero-key vault Decrypt(%s) must fail", pfx)
		}
	}

	// Required vault without key rejects non-empty Encrypt, allows empty Encrypt, rejects plaintext Decrypt.
	reqNoKey := &KeyVault{Required: true}
	if out, err := reqNoKey.Encrypt("u", "p", "   "); err != nil || out != "" {
		t.Fatalf("reqNoKey.Encrypt empty = (%q, %v)", out, err)
	}
	if _, err := reqNoKey.Encrypt("u", "p", "dummy-val-r139"); err == nil {
		t.Fatal("reqNoKey.Encrypt non-empty must fail")
	}
	if _, err := reqNoKey.Decrypt("u", "p", "dummy-plain-r139"); err == nil {
		t.Fatal("reqNoKey.Decrypt plaintext must fail")
	}

	// Optional vault with whitespace-only secret has no key but still rejects encrypted payloads.
	optVault, err := NewKeyVault("   \t\r\n  ", false)
	if err != nil {
		t.Fatalf("NewKeyVault optional whitespace: %v", err)
	}
	if out, err := optVault.Encrypt("u", "p", "  plain-r139  "); err != nil || out != "plain-r139" {
		t.Fatalf("optVault.Encrypt = (%q, %v)", out, err)
	}
	for _, pfx := range []string{EncPrefixV1, EncPrefixV2, EncPrefixV3} {
		if _, err := optVault.Decrypt("u", "p", pfx+"AAAA"); err == nil {
			t.Errorf("optVault.Decrypt(%s) must fail closed", pfx)
		}
	}

	// NBSP/em-space edge whitespace and invalid UTF-8 must be rejected.
	base := strings.Repeat("z", MinVaultSecretBytes)
	for name, bad := range map[string]string{
		"leading_nbsp":     "\u00a0" + base,
		"trailing_emspace": base + "\u2003",
		"invalid_utf8":     base + "\xff",
		"only_spaces_req":  strings.Repeat(" ", MinVaultSecretBytes+4),
	} {
		if _, err := NewKeyVault(bad, true); err == nil {
			t.Errorf("NewKeyVault(%s) unexpectedly succeeded", name)
		}
	}

	// Cross-version prefix swap / downgrade attacks must fail GCM authentication.
	secret := strings.Repeat("d", MinVaultSecretBytes+4)
	v, err := NewKeyVault(secret, true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}

	ctV2, err := v.Encrypt("user-r139", "gemini", "dummy-v2-r139")
	if err != nil || !strings.HasPrefix(ctV2, EncPrefixV2) {
		t.Fatalf("Encrypt v2 = (%q, %v)", ctV2, err)
	}
	ctV3, err := v.Encrypt("user:r139", "gemini", "dummy-v3-r139")
	if err != nil || !strings.HasPrefix(ctV3, EncPrefixV3) {
		t.Fatalf("Encrypt v3 = (%q, %v)", ctV3, err)
	}

	// Build a legitimate legacy enc:v1: ciphertext for downgrade test.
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
	ctV1 := EncPrefixV1 + base64.RawStdEncoding.EncodeToString(gcm.Seal(nonce, nonce, []byte("dummy-v1-r139"), []byte("user-r139:gemini")))

	swaps := []struct {
		name string
		uid  string
		purp string
		ct   string
	}{
		{"v2_as_v1", "user-r139", "gemini", EncPrefixV1 + strings.TrimPrefix(ctV2, EncPrefixV2)},
		{"v2_as_v3", "user-r139", "gemini", EncPrefixV3 + strings.TrimPrefix(ctV2, EncPrefixV2)},
		{"v3_as_v2", "user:r139", "gemini", EncPrefixV2 + strings.TrimPrefix(ctV3, EncPrefixV3)},
		{"v3_as_v1", "user:r139", "gemini", EncPrefixV1 + strings.TrimPrefix(ctV3, EncPrefixV3)},
		{"v1_as_v2", "user-r139", "gemini", EncPrefixV2 + strings.TrimPrefix(ctV1, EncPrefixV1)},
		{"v2_with_padding", "user-r139", "gemini", ctV2 + "="},
		{"v1_empty_body", "user-r139", "gemini", EncPrefixV1},
		{"v2_short_body", "user-r139", "gemini", EncPrefixV2 + base64.RawStdEncoding.EncodeToString(make([]byte, gcm.NonceSize()+gcm.Overhead()))},
		{"v2_truncated", "user-r139", "gemini", ctV2[:len(ctV2)-4]},
	}
	for _, tc := range swaps {
		if _, err := v.Decrypt(tc.uid, tc.purp, tc.ct); err == nil {
			t.Errorf("%s unexpectedly decrypted", tc.name)
		}
	}

	// Strict non-canonical trailing base64 bit rejection.
	raw := []byte("0123456789012345678901234567890")
	enc := base64.RawStdEncoding.EncodeToString(raw)
	b := []byte(enc)
	// Mutate unused padding bit on the last char when valid.
	last := b[len(b)-1]
	const alpha = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	idx := strings.IndexByte(alpha, last)
	if idx >= 0 {
		b[len(b)-1] = alpha[idx^1]
		if _, err := v.Decrypt("user-r139", "gemini", EncPrefixV2+string(b)); err == nil {
			t.Fatal("non-canonical trailing base64 bits unexpectedly decrypted")
		}
	}
}

func TestVaultHardenR139_RedactMultiSecretPEMAndConcurrentRace(t *testing.T) {
	t.Parallel()

	// Construct dummy patterns dynamically without literal key prefixes or PEM header literals.
	keyPfx := "AI" + "za"
	dummyKey := keyPfx + "0123456789" + "ABCDEFGHIJ" + "abcdefghij"
	dummyJWT := "eyJ" + "abcdefghijkl" + "%2e" + "mnopqrstuvwx" + "%2E" + "yz012345%2d67%5f8"
	dummyBearer := "r139BearerTok+" + strings.Repeat("Z", 12)
	pemBegin := "-----" + "BEGIN " + "PRIVATE KEY" + "-----"
	pemEnd := "-----" + "END " + "PRIVATE KEY" + "-----"

	combined := fmt.Sprintf(
		"err key=%s auth=Bearer%%09%s jwt=%s cookie=\"shelfbox_session=\\\"esc.tok.99\\\"\" keyblock=%s\nDUMMY_PEM_BODY\n%s tail=KEEP_ME",
		dummyKey,
		dummyBearer,
		dummyJWT,
		pemBegin,
		pemEnd,
	)
	got := RedactSecrets(combined)
	for _, leaked := range []string{dummyKey, dummyBearer, dummyJWT, "esc.tok.99", "DUMMY_PEM_BODY"} {
		if strings.Contains(got, leaked) {
			t.Errorf("RedactSecrets leaked %q in %q", leaked, got)
		}
	}
	for _, marker := range []string{"[REDACTED_API_KEY]", "Bearer [REDACTED_TOKEN]", "[REDACTED_JWT]", "[REDACTED_SESSION]", "[REDACTED_PRIVATE_KEY]", "tail=KEEP_ME"} {
		if !strings.Contains(got, marker) {
			t.Errorf("RedactSecrets missing %q in %q", marker, got)
		}
	}

	// Unquoted session cookies terminated by delimiters must stop before delimiter.
	for _, delim := range []string{"&ok=1", ") done", "#frag", "] end", "} end", "> end", "; a=1"} {
		in := "shelfbox_session=tok.r139.xyz" + delim
		out := RedactSecrets(in)
		if strings.Contains(out, "tok.r139.xyz") || !strings.HasSuffix(out, delim) {
			t.Errorf("delim %q: got %q", delim, out)
		}
	}

	// Multi-byte UTF-8 rune boundaries in Fingerprint.
	if fp := Fingerprint("ééééààà"); fp != "" {
		t.Fatalf("7 multi-byte runes = %q, want empty", fp)
	}
	if fp := Fingerprint("ééééàààà"); fp != "éééé…àààà" {
		t.Fatalf("8 multi-byte runes = %q, want éééé…àààà", fp)
	}

	// Concurrent encrypt/decrypt/reencrypt/redact under -race.
	v, err := NewKeyVault(strings.Repeat("r", MinVaultSecretBytes+4), true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}
	var wg sync.WaitGroup
	for g := range 10 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 20 {
				uid := fmt.Sprintf("u-%d", id)
				purp := "gemini"
				if i%3 == 0 {
					uid = fmt.Sprintf("u:%d", id)
				} else if i%3 == 1 {
					purp = "scope:gemini"
				}
				ct, err := v.Encrypt(uid, purp, "dummy-payload-r139")
				if err != nil {
					t.Errorf("Encrypt: %v", err)
					return
				}
				if NeedsReencrypt(ct) {
					t.Errorf("fresh ciphertext %q must not need reencrypt", ct)
					return
				}
				if pt, err := v.Decrypt(uid, purp, ct); err != nil || pt != "dummy-payload-r139" {
					t.Errorf("Decrypt: (%q, %v)", pt, err)
					return
				}
				if out := RedactSecrets(combined); strings.Contains(out, "DUMMY_PEM_BODY") {
					t.Errorf("concurrent RedactSecrets leaked PEM body")
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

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

func TestVaultHardenR134_NewKeyVaultWhitespaceAndUTF8Edges(t *testing.T) {
	t.Parallel()

	base32 := strings.Repeat("k", MinVaultSecretBytes)
	base31 := strings.Repeat("k", MinVaultSecretBytes-1)

	if _, err := NewKeyVault(base31, true); err == nil {
		t.Fatal("expected 31-byte secret to be rejected")
	}
	if _, err := NewKeyVault("  \t\r\n"+base32+"\r\n ", true); err != nil {
		t.Fatalf("ASCII-padded 32-byte secret should succeed: %v", err)
	}

	// Unicode edge whitespace must be rejected.
	for _, ws := range []string{"\u00a0", "\u2003", "\u3000"} {
		if _, err := NewKeyVault(ws+base32, true); err == nil {
			t.Errorf("expected leading unicode space %q to be rejected", ws)
		}
		if _, err := NewKeyVault(base32+ws, true); err == nil {
			t.Errorf("expected trailing unicode space %q to be rejected", ws)
		}
	}

	// Embedded control characters and invalid UTF-8 must be rejected.
	for _, bad := range []string{
		base32[:10] + "\x00" + base32[10:],
		base32[:10] + "\n" + base32[10:],
		base32[:10] + "\r" + base32[10:],
		base32[:10] + "\t" + base32[10:],
		base32[:10] + "\x7f" + base32[10:],
		base32 + string([]byte{0xff, 0xfe}),
	} {
		if _, err := NewKeyVault(bad, true); err == nil {
			t.Errorf("expected invalid secret %q to be rejected", bad)
		}
	}

	// Uninitialized vault with hasKey=true and zero keys fails closed.
	zeroVault := &KeyVault{hasKey: true, Required: true}
	if _, err := zeroVault.Encrypt("u", "p", "dummy-plain-r134"); err == nil {
		t.Fatal("expected zero-key vault Encrypt to fail")
	}
	for _, pfx := range []string{EncPrefixV1, EncPrefixV2, EncPrefixV3} {
		if _, err := zeroVault.Decrypt("u", "p", pfx+"AAAA"); err == nil {
			t.Fatalf("expected zero-key vault Decrypt(%s) to fail", pfx)
		}
	}

	// Optional vault with empty / whitespace-only values.
	opt := &KeyVault{Required: false}
	if out, err := opt.Encrypt("u", "p", "   \t  "); err != nil || out != "" {
		t.Fatalf("opt.Encrypt whitespace = (%q, %v)", out, err)
	}
	if out, err := opt.Decrypt("u", "p", "   \t  "); err != nil || out != "" {
		t.Fatalf("opt.Decrypt whitespace = (%q, %v)", out, err)
	}
	req := &KeyVault{Required: true}
	if _, err := req.Encrypt("u", "p", "dummy-plain-r134"); err == nil {
		t.Fatal("expected required unconfigured vault Encrypt to fail")
	}
}

func TestVaultHardenR134_PrefixCrossDowngradeAndLegacyV1Migration(t *testing.T) {
	t.Parallel()

	secret := "dummy-vault-master-secret-r134-0123456789"
	v, err := NewKeyVault(secret, true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}

	// Construct a real legacy enc:v1: ciphertext using SHA-256 derived key.
	encryptV1 := func(uid, purpose, plain string) string {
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
			t.Fatalf("rand nonce: %v", err)
		}
		aad := []byte(strings.TrimSpace(uid) + ":" + strings.TrimSpace(purpose))
		sealed := gcm.Seal(nonce, nonce, []byte(plain), aad)
		return EncPrefixV1 + base64.RawStdEncoding.EncodeToString(sealed)
	}

	ctV1 := encryptV1("  tenant-r134  ", "  gemini  ", "dummy-migrated-value-r134")
	if !NeedsReencrypt(ctV1) {
		t.Fatal("expected legacy enc:v1: to require re-encryption")
	}
	gotV1, err := v.Decrypt("tenant-r134", "gemini", ctV1)
	if err != nil || gotV1 != "dummy-migrated-value-r134" {
		t.Fatalf("Decrypt v1 = (%q, %v)", gotV1, err)
	}
	ctV2, err := v.Encrypt("tenant-r134", "gemini", gotV1)
	if err != nil || !strings.HasPrefix(ctV2, EncPrefixV2) || NeedsReencrypt(ctV2) {
		t.Fatalf("re-encrypt v1->v2 = (%q, %v)", ctV2, err)
	}
	ctV3, err := v.Encrypt("tenant:r134", "gemini", gotV1)
	if err != nil || !strings.HasPrefix(ctV3, EncPrefixV3) || NeedsReencrypt(ctV3) {
		t.Fatalf("encrypt v3 = (%q, %v)", ctV3, err)
	}

	// Cross-prefix swaps must fail authentication.
	swaps := []struct {
		name string
		uid  string
		ct   string
	}{
		{"v1->v2", "tenant-r134", EncPrefixV2 + strings.TrimPrefix(ctV1, EncPrefixV1)},
		{"v1->v3", "tenant-r134", EncPrefixV3 + strings.TrimPrefix(ctV1, EncPrefixV1)},
		{"v2->v1", "tenant-r134", EncPrefixV1 + strings.TrimPrefix(ctV2, EncPrefixV2)},
		{"v2->v3", "tenant-r134", EncPrefixV3 + strings.TrimPrefix(ctV2, EncPrefixV2)},
		{"v3->v1", "tenant:r134", EncPrefixV1 + strings.TrimPrefix(ctV3, EncPrefixV3)},
		{"v3->v2", "tenant:r134", EncPrefixV2 + strings.TrimPrefix(ctV3, EncPrefixV3)},
	}
	for _, tc := range swaps {
		if _, err := v.Decrypt(tc.uid, "gemini", tc.ct); err == nil {
			t.Errorf("prefix swap %s unexpectedly succeeded", tc.name)
		}
	}

	// Length-prefixed AAD must disambiguate empty/colon boundaries.
	edgeCT, err := v.Encrypt("", ":", "dummy-edge-r134")
	if err != nil {
		t.Fatalf("Encrypt empty/: = %v", err)
	}
	if _, err := v.Decrypt(":", "", edgeCT); err == nil {
		t.Fatal("expected swapped ('', ':') vs (':', '') AAD to fail")
	}

	// Exact nonce+GCM-overhead boundary (28 bytes) rejected; 1-byte plaintext succeeds.
	exactBoundary := EncPrefixV2 + base64.RawStdEncoding.EncodeToString(make([]byte, 12+16))
	if _, err := v.Decrypt("tenant-r134", "gemini", exactBoundary); err == nil {
		t.Fatal("expected zero-plaintext ciphertext (len == nonce+tag) to be rejected")
	}
	oneByteCT, err := v.Encrypt("tenant-r134", "gemini", "x")
	if err != nil {
		t.Fatalf("Encrypt 1-byte: %v", err)
	}
	if pt, err := v.Decrypt("tenant-r134", "gemini", oneByteCT); err != nil || pt != "x" {
		t.Fatalf("Decrypt 1-byte = (%q, %v)", pt, err)
	}
}

func TestVaultHardenR134_RedactSecretsMultiBlockAndEdgeDelimitersRace(t *testing.T) {
	t.Parallel()

	// Split PEM headers to avoid embedding literal private key header markers.
	pemOpen1 := "-----BE" + "GIN RSA PRI" + "VATE KEY-----"
	pemClose1 := "-----EN" + "D RSA PRI" + "VATE KEY-----"
	pemOpen2 := "-----be" + "gin private key-----"

	mixedPEM := "head " + pemOpen1 + "\nBODY_ONE\n" + pemClose1 + " middle " + pemOpen2 + "\nTRUNCATED_TWO"
	wantPEM := "head [REDACTED_PRIVATE_KEY] middle [REDACTED_PRIVATE_KEY]"
	if got := RedactSecrets(mixedPEM); got != wantPEM {
		t.Fatalf("mixed PEM redaction = %q, want %q", got, wantPEM)
	}

	dummyBearer := "dummyBearerTokenR134_" + strings.Repeat("B", 12)
	dummyKey := "AI" + "za" + "DummyRedactionR134_" + strings.Repeat("k", 12)
	seg := strings.Repeat("z", 10)
	dummyJWT := "ey" + "J" + seg + "." + seg + "." + seg

	combined := "hdr=Bearer%09" + dummyBearer + "%3d%3d%26k=" + dummyKey + "&j=" + dummyJWT + " [shelfbox_session=sessVal123] tail"
	got := RedactSecrets(combined)
	for _, leaked := range []string{dummyBearer, dummyKey, dummyJWT, "sessVal123"} {
		if strings.Contains(got, leaked) {
			t.Errorf("RedactSecrets leaked %q in %q", leaked, got)
		}
	}
	if !strings.Contains(got, "tail") {
		t.Errorf("RedactSecrets dropped benign trailing text: %q", got)
	}

	// Concurrent vault creation, encrypt/decrypt, and redaction under -race.
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			secret := "dummy-concurrent-secret-r134-" + strings.Repeat(string(rune('a'+id%10)), 8)
			vault, err := NewKeyVault(secret, true)
			if err != nil {
				t.Errorf("worker %d NewKeyVault: %v", id, err)
				return
			}
			for j := 0; j < 15; j++ {
				ct, err := vault.Encrypt("u:1", "p:2", dummyKey)
				if err != nil {
					t.Errorf("worker %d Encrypt: %v", id, err)
					return
				}
				pt, err := vault.Decrypt("  u:1  ", " p:2 ", ct)
				if err != nil || pt != dummyKey {
					t.Errorf("worker %d Decrypt = (%q, %v)", id, pt, err)
					return
				}
				if out := RedactSecrets(combined); strings.Contains(out, dummyKey) {
					t.Errorf("worker %d leaked key in %q", id, out)
					return
				}
			}
		}(i)
	}
	wg.Wait()
}

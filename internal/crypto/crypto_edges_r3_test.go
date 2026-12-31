package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func r3SyntheticAPIKey(n int) string {
	return "AIza" + strings.Repeat("B", n)
}

func r3SyntheticOAuth() string {
	return "ya29." + strings.Repeat("C", 24)
}

func r3SyntheticRefresh() string {
	return "1//" + strings.Repeat("D", 24)
}

func r3SyntheticJWT() string {
	return "eyJ" + strings.Repeat("E", 10) + ".eyJ" + strings.Repeat("F", 10) + "." + strings.Repeat("G", 12)
}

func r3SyntheticPEM() string {
	return "-----BEGIN " + "PRIVATE KEY-----\n" + strings.Repeat("M", 24) + "\n-----END " + "PRIVATE KEY-----"
}

func r3EncryptLegacyV1(tb testing.TB, vault *KeyVault, uid, purpose, plaintext string) string {
	tb.Helper()
	block, err := aes.NewCipher(vault.keyV1[:])
	if err != nil {
		tb.Fatalf("aes.NewCipher: %v", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		tb.Fatalf("cipher.NewGCM: %v", err)
	}
	nonce := make([]byte, gcm.NonceSize())
	for i := range nonce {
		nonce[i] = byte(i + 1)
	}
	aad := []byte(strings.TrimSpace(uid) + ":" + strings.TrimSpace(purpose))
	sealed := gcm.Seal(nonce, nonce, []byte(strings.TrimSpace(plaintext)), aad)
	return EncPrefixV1 + base64.RawStdEncoding.EncodeToString(sealed)
}

func r3FlipByte(tb testing.TB, ct, prefix string, offset int) string {
	tb.Helper()
	raw, err := base64.RawStdEncoding.DecodeString(strings.TrimPrefix(ct, prefix))
	if err != nil {
		tb.Fatalf("decode ciphertext: %v", err)
	}
	if offset < 0 || offset >= len(raw) {
		tb.Fatalf("offset %d out of range [0,%d)", offset, len(raw))
	}
	raw[offset] ^= 0x01
	return prefix + base64.RawStdEncoding.EncodeToString(raw)
}

func BenchmarkKeyVaultNewR3(b *testing.B) {
	secret := strings.Repeat("s", MinVaultSecretBytes)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		v, err := NewKeyVault(secret, true)
		if err != nil || v == nil {
			b.Fatalf("NewKeyVault: %v", err)
		}
	}
}

func BenchmarkKeyVaultEncryptV3R3(b *testing.B) {
	vault, err := NewKeyVault(strings.Repeat("k", MinVaultSecretBytes), true)
	if err != nil {
		b.Fatalf("NewKeyVault: %v", err)
	}
	sample := r3SyntheticAPIKey(30)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := vault.Encrypt("tenant:42", "api:key", sample); err != nil {
			b.Fatalf("Encrypt v3: %v", err)
		}
	}
}

func BenchmarkKeyVaultDecryptV3R3(b *testing.B) {
	vault, err := NewKeyVault(strings.Repeat("k", MinVaultSecretBytes), true)
	if err != nil {
		b.Fatalf("NewKeyVault: %v", err)
	}
	ct, err := vault.Encrypt("tenant:42", "api:key", r3SyntheticAPIKey(30))
	if err != nil {
		b.Fatalf("Encrypt v3: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := vault.Decrypt("tenant:42", "api:key", ct); err != nil {
			b.Fatalf("Decrypt v3: %v", err)
		}
	}
}

func BenchmarkKeyVaultDecryptLegacyV1R3(b *testing.B) {
	vault, err := NewKeyVault(strings.Repeat("k", MinVaultSecretBytes), true)
	if err != nil {
		b.Fatalf("NewKeyVault: %v", err)
	}
	ct := r3EncryptLegacyV1(b, vault, "user-v1", "gemini", r3SyntheticAPIKey(30))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := vault.Decrypt("user-v1", "gemini", ct); err != nil {
			b.Fatalf("Decrypt v1: %v", err)
		}
	}
}

func BenchmarkValidateGeminiKeyFormatR3(b *testing.B) {
	valid := r3SyntheticAPIKey(30)
	invalid := "bad-key"
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if i&1 == 0 {
			_ = ValidateGeminiKeyFormat(valid)
		} else {
			_ = ValidateGeminiKeyFormat(invalid)
		}
	}
}

func BenchmarkFingerprintR3(b *testing.B) {
	sample := r3SyntheticAPIKey(30)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = Fingerprint(sample)
	}
}

func BenchmarkRedactSecretsCleanR3(b *testing.B) {
	msg := "request completed with status 200 for collection books"
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = RedactSecrets(msg)
	}
}

func BenchmarkRedactSecretsMultiR3(b *testing.B) {
	msg := fmt.Sprintf(
		"err pem=%s key=%s oauth=%s refresh=%s Authorization: Bearer %s jwt=%s shelfbox_session=abc.def",
		r3SyntheticPEM(),
		r3SyntheticAPIKey(24),
		r3SyntheticOAuth(),
		r3SyntheticRefresh(),
		strings.Repeat("T", 20),
		r3SyntheticJWT(),
	)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = RedactSecrets(msg)
	}
}

func TestCryptoErrorPathsR3(t *testing.T) {
	t.Run("NewKeyVault boundaries", func(t *testing.T) {
		if _, err := NewKeyVault("", true); err == nil {
			t.Fatal("expected error for empty required secret")
		}
		if _, err := NewKeyVault("   ", true); err == nil {
			t.Fatal("expected error for whitespace required secret")
		}
		if _, err := NewKeyVault(strings.Repeat("x", MinVaultSecretBytes-1), false); err == nil {
			t.Fatal("expected error for 31-byte optional secret")
		}
		if _, err := NewKeyVault("  "+strings.Repeat("x", MinVaultSecretBytes-1)+"  ", true); err == nil {
			t.Fatal("expected error for trimmed 31-byte required secret")
		}
		opt, err := NewKeyVault("", false)
		if err != nil || opt == nil || opt.Required || opt.hasKey {
			t.Fatalf("unexpected optional vault: v=%+v err=%v", opt, err)
		}
		req, err := NewKeyVault(strings.Repeat("x", MinVaultSecretBytes), true)
		if err != nil || req == nil || !req.Required || !req.hasKey {
			t.Fatalf("unexpected required vault: v=%+v err=%v", req, err)
		}
	})

	t.Run("uninitialized and unconfigured vault guards", func(t *testing.T) {
		uninit := &KeyVault{hasKey: true, Required: true}
		if _, err := uninit.Encrypt("u", "p", "secret"); err == nil {
			t.Fatal("expected error encrypting with zero keyV2")
		}
		for _, prefix := range []string{EncPrefixV1, EncPrefixV2, EncPrefixV3} {
			if _, err := uninit.Decrypt("u", "p", prefix+"AAAA"); err == nil {
				t.Fatalf("expected error decrypting %s with zero key", prefix)
			}
		}

		noKeyReq := &KeyVault{hasKey: false, Required: true}
		if got, err := noKeyReq.Encrypt("u", "p", "   "); err != nil || got != "" {
			t.Fatalf("expected empty passthrough on whitespace plaintext, got got=%q err=%v", got, err)
		}
		if _, err := noKeyReq.Encrypt("u", "p", "secret"); err == nil {
			t.Fatal("expected error encrypting without configured required vault")
		}
		if _, err := noKeyReq.Decrypt("u", "p", "plaintext"); err == nil {
			t.Fatal("expected error decrypting unencrypted secret when Required=true")
		}
		for _, prefix := range []string{EncPrefixV1, EncPrefixV2, EncPrefixV3} {
			if _, err := noKeyReq.Decrypt("u", "p", prefix+"AAAA"); err == nil {
				t.Fatalf("expected error decrypting %s without key", prefix)
			}
		}

		noKeyOpt := &KeyVault{hasKey: false, Required: false}
		for _, prefix := range []string{EncPrefixV1, EncPrefixV2, EncPrefixV3} {
			if _, err := noKeyOpt.Decrypt("u", "p", prefix+"AAAA"); err == nil {
				t.Fatalf("expected error decrypting %s on optional vault without key", prefix)
			}
		}
		if got, err := noKeyOpt.Decrypt("u", "p", "  plain  "); err != nil || got != "plain" {
			t.Fatalf("expected trimmed passthrough, got got=%q err=%v", got, err)
		}
	})

	t.Run("v1 v2 v3 prefix tamper and aad errors", func(t *testing.T) {
		vaultA, err := NewKeyVault(strings.Repeat("a", MinVaultSecretBytes), true)
		if err != nil {
			t.Fatalf("NewKeyVault A: %v", err)
		}
		vaultB, err := NewKeyVault(strings.Repeat("b", MinVaultSecretBytes), true)
		if err != nil {
			t.Fatalf("NewKeyVault B: %v", err)
		}

		secret := "synthetic-secret-value"
		ctV1 := r3EncryptLegacyV1(t, vaultA, "u1", "p1", secret)
		ctV2, err := vaultA.Encrypt("  u1  ", "  p1  ", "  "+secret+"  ")
		if err != nil {
			t.Fatalf("Encrypt v2: %v", err)
		}
		if !strings.HasPrefix(ctV2, EncPrefixV2) {
			t.Fatalf("expected v2 prefix, got %q", ctV2)
		}
		ctV3, err := vaultA.Encrypt("a:b", "c", secret)
		if err != nil {
			t.Fatalf("Encrypt v3: %v", err)
		}
		if !strings.HasPrefix(ctV3, EncPrefixV3) {
			t.Fatalf("expected v3 prefix, got %q", ctV3)
		}

		// Purpose containing ':' also selects enc:v3:.
		ctV3Purpose, err := vaultA.Encrypt("u1", "p:1", secret)
		if err != nil || !strings.HasPrefix(ctV3Purpose, EncPrefixV3) {
			t.Fatalf("expected v3 prefix for colon in purpose, got %q err=%v", ctV3Purpose, err)
		}

		// Valid round-trips and NeedsReencrypt.
		if !NeedsReencrypt("  " + ctV1 + "  ") {
			t.Fatal("expected NeedsReencrypt=true for enc:v1:")
		}
		for _, nonLegacy := range []string{ctV2, ctV3, "plain", ""} {
			if NeedsReencrypt(nonLegacy) {
				t.Fatalf("expected NeedsReencrypt=false for %q", nonLegacy)
			}
		}
		if got, err := vaultA.Decrypt("u1", "p1", ctV1); err != nil || got != secret {
			t.Fatalf("v1 round-trip failed: got=%q err=%v", got, err)
		}
		if got, err := vaultA.Decrypt("u1", "p1", ctV2); err != nil || got != secret {
			t.Fatalf("v2 round-trip failed: got=%q err=%v", got, err)
		}
		if got, err := vaultA.Decrypt("a:b", "c", ctV3); err != nil || got != secret {
			t.Fatalf("v3 round-trip failed: got=%q err=%v", got, err)
		}

		// AAD collision resistance under v3.
		if _, err := vaultA.Decrypt("a", "b:c", ctV3); err == nil {
			t.Fatal("expected v3 AAD collision rejection for ('a','b:c')")
		}

		// Wrong vault key fails for all versions.
		for _, tc := range []struct {
			name, uid, purpose, ct string
		}{
			{"v1", "u1", "p1", ctV1},
			{"v2", "u1", "p1", ctV2},
			{"v3", "a:b", "c", ctV3},
		} {
			if _, err := vaultB.Decrypt(tc.uid, tc.purpose, tc.ct); err == nil {
				t.Fatalf("expected wrong-key decrypt failure for %s", tc.name)
			}
		}

		// Cross-version prefix relabeling fails.
		relabel := []struct {
			name, uid, purpose, ct string
		}{
			{"v2_as_v3", "u1", "p1", EncPrefixV3 + strings.TrimPrefix(ctV2, EncPrefixV2)},
			{"v3_as_v2", "a:b", "c", EncPrefixV2 + strings.TrimPrefix(ctV3, EncPrefixV3)},
			{"v1_as_v2", "u1", "p1", EncPrefixV2 + strings.TrimPrefix(ctV1, EncPrefixV1)},
			{"v2_as_v1", "u1", "p1", EncPrefixV1 + strings.TrimPrefix(ctV2, EncPrefixV2)},
		}
		for _, tc := range relabel {
			if _, err := vaultA.Decrypt(tc.uid, tc.purpose, tc.ct); err == nil {
				t.Fatalf("expected error for relabeled ciphertext %s", tc.name)
			}
		}

		// Single-bit flips across nonce, ciphertext body, and GCM tag fail for all versions.
		for _, tc := range []struct {
			name, uid, purpose, ct, prefix string
		}{
			{"v1", "u1", "p1", ctV1, EncPrefixV1},
			{"v2", "u1", "p1", ctV2, EncPrefixV2},
			{"v3", "a:b", "c", ctV3, EncPrefixV3},
		} {
			raw, err := base64.RawStdEncoding.DecodeString(strings.TrimPrefix(tc.ct, tc.prefix))
			if err != nil {
				t.Fatalf("decode %s: %v", tc.name, err)
			}
			for _, off := range []int{0, 12, len(raw) - 1} {
				flipped := r3FlipByte(t, tc.ct, tc.prefix, off)
				if _, err := vaultA.Decrypt(tc.uid, tc.purpose, flipped); err == nil {
					t.Fatalf("expected auth error for %s flipped offset %d", tc.name, off)
				}
			}
			// Exact min-overhead length (nonce + tag, 0 ciphertext bytes) must be rejected.
			tooShort := tc.prefix + base64.RawStdEncoding.EncodeToString(make([]byte, 12+16))
			if _, err := vaultA.Decrypt(tc.uid, tc.purpose, tooShort); err == nil {
				t.Fatalf("expected length error for %s 28-byte payload", tc.name)
			}
			// Corrupt base64.
			if _, err := vaultA.Decrypt(tc.uid, tc.purpose, tc.prefix+"***"); err == nil {
				t.Fatalf("expected base64 error for %s", tc.name)
			}
		}
	})

	t.Run("format fingerprint and redaction", func(t *testing.T) {
		if err := ValidateGeminiKeyFormat("  " + r3SyntheticAPIKey(26) + "  "); err != nil {
			t.Fatalf("expected 30-char trimmed key valid: %v", err)
		}
		if err := ValidateGeminiKeyFormat(r3SyntheticAPIKey(60)); err != nil {
			t.Fatalf("expected 64-char key valid: %v", err)
		}
		for _, bad := range []string{"", r3SyntheticAPIKey(25), r3SyntheticAPIKey(61), "AIzb" + strings.Repeat("A", 30), "AIza" + strings.Repeat("!", 30)} {
			if err := ValidateGeminiKeyFormat(bad); err == nil {
				t.Fatalf("expected invalid format error for %q", bad)
			}
		}

		if got := Fingerprint(""); got != "" {
			t.Fatalf("Fingerprint empty = %q", got)
		}
		if got := Fingerprint("1234567"); got != "" {
			t.Fatalf("Fingerprint 7 chars = %q", got)
		}
		if got := Fingerprint("  abcd1234  "); got != "abcd…1234" {
			t.Fatalf("Fingerprint trimmed 8 chars = %q", got)
		}
		if got := Fingerprint("αβγδεζηθ"); got != "αβγδ…εζηθ" {
			t.Fatalf("Fingerprint unicode = %q", got)
		}

		if got := RedactSecrets(""); got != "" {
			t.Fatalf("RedactSecrets empty = %q", got)
		}
		clean := "normal diagnostic message without credentials"
		if got := RedactSecrets(clean); got != clean {
			t.Fatalf("RedactSecrets modified clean input: %q", got)
		}

		pemVal := r3SyntheticPEM()
		apiVal := r3SyntheticAPIKey(24)
		oauthVal := r3SyntheticOAuth()
		refreshVal := r3SyntheticRefresh()
		bearerVal := strings.Repeat("T", 20)
		jwtVal := r3SyntheticJWT()
		cookieVal := "sess-value-123"
		combined := fmt.Sprintf("pem=%s api=%s oauth=%s ref=%s bearer %s jwt=%s shelfbox_session=%s",
			pemVal, apiVal, oauthVal, refreshVal, bearerVal, jwtVal, cookieVal)
		redacted := RedactSecrets(combined)
		for _, leak := range []string{pemVal, apiVal, oauthVal, refreshVal, bearerVal, jwtVal, cookieVal} {
			if strings.Contains(redacted, leak) {
				t.Fatalf("redacted output leaked sensitive fragment: %q", redacted)
			}
		}
		for _, marker := range []string{"[REDACTED_PRIVATE_KEY]", "[REDACTED_API_KEY]", "[REDACTED_TOKEN]", "[REDACTED_JWT]", "shelfbox_session=[REDACTED_SESSION]"} {
			if !strings.Contains(redacted, marker) {
				t.Fatalf("expected marker %s in %q", marker, redacted)
			}
		}
	})
}

func TestCryptoConcurrentRaceR3(t *testing.T) {
	vault, err := NewKeyVault(strings.Repeat("r", MinVaultSecretBytes), true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}
	v1CT := r3EncryptLegacyV1(t, vault, "legacy:u", "gemini", "legacy-val")
	sampleKey := r3SyntheticAPIKey(30)
	redactionInput := fmt.Sprintf("key=%s jwt=%s shelfbox_session=xyz", sampleKey, r3SyntheticJWT())

	var wg sync.WaitGroup
	var fail atomic.Int64
	const workers = 16
	const iters = 30
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < iters; j++ {
				uid := "user-r3"
				purpose := "gemini"
				if (id+j)%2 == 0 {
					uid = "tenant:a:b"
					purpose = "key:v3"
				}
				ct, err := vault.Encrypt(uid, purpose, sampleKey)
				if err != nil {
					fail.Add(1)
					continue
				}
				if NeedsReencrypt(ct) {
					fail.Add(1)
					continue
				}
				pt, err := vault.Decrypt(uid, purpose, ct)
				if err != nil || pt != sampleKey {
					fail.Add(1)
					continue
				}
				if _, err := vault.Decrypt(uid, "wrong-purpose", ct); err == nil {
					fail.Add(1)
				}
				if !NeedsReencrypt(v1CT) {
					fail.Add(1)
				}
				if got, err := vault.Decrypt("legacy:u", "gemini", v1CT); err != nil || got != "legacy-val" {
					fail.Add(1)
				}
				if ValidateGeminiKeyFormat(sampleKey) != nil || Fingerprint(sampleKey) == "" {
					fail.Add(1)
				}
				if strings.Contains(RedactSecrets(redactionInput), sampleKey) {
					fail.Add(1)
				}
			}
		}(i)
	}
	wg.Wait()
	if fail.Load() != 0 {
		t.Fatalf("encountered %d failures during concurrent crypto race test", fail.Load())
	}
}

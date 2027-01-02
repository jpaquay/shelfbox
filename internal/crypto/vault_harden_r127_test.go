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

func sealV1ForR127(t *testing.T, secret, uid, purpose, plaintext string) string {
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

func TestKeyVaultCrossVersionAndLengthBoundariesR127(t *testing.T) {
	secretA := "dummy-vault-secret-alpha-r127-0123456789"
	secretB := "dummy-vault-secret-bravo-r127-0123456789"

	// 31 real bytes plus surrounding ASCII spaces still rejected after Trim.
	if _, err := NewKeyVault("  \t"+secretA[:MinVaultSecretBytes-1]+"\r\n  ", true); err == nil {
		t.Fatal("expected padded 31-byte secret to be rejected")
	}
	if _, err := NewKeyVault("secret-"+string([]byte{0xff})+strings.Repeat("a", 32), true); err == nil {
		t.Fatal("expected invalid UTF-8 secret to be rejected")
	}

	vaultA, err := NewKeyVault(secretA, true)
	if err != nil {
		t.Fatalf("NewKeyVault A: %v", err)
	}
	vaultB, err := NewKeyVault(secretB, true)
	if err != nil {
		t.Fatalf("NewKeyVault B: %v", err)
	}

	// Zero-key struct with hasKey=true fails closed on Encrypt and Decrypt (v1/v2/v3).
	zeroKeyVault := &KeyVault{hasKey: true, Required: true}
	if _, err := zeroKeyVault.Encrypt("u", "p", "val"); err == nil || !strings.Contains(err.Error(), "not initialized") {
		t.Fatalf("zeroKeyVault.Encrypt err = %v", err)
	}
	for _, pfx := range []string{EncPrefixV1, EncPrefixV2, EncPrefixV3} {
		if _, err := zeroKeyVault.Decrypt("u", "p", pfx+"AAAA"); err == nil || !strings.Contains(err.Error(), "not initialized") {
			t.Fatalf("zeroKeyVault.Decrypt(%s) err = %v", pfx, err)
		}
	}

	// Required vault without key still returns empty for whitespace-only inputs, fails closed on non-empty.
	unconfiguredReq := &KeyVault{Required: true}
	if out, err := unconfiguredReq.Encrypt("u", "p", " \t\n "); err != nil || out != "" {
		t.Fatalf("unconfiguredReq.Encrypt empty = (%q, %v)", out, err)
	}
	if out, err := unconfiguredReq.Decrypt("u", "p", " \t\n "); err != nil || out != "" {
		t.Fatalf("unconfiguredReq.Decrypt empty = (%q, %v)", out, err)
	}
	if _, err := unconfiguredReq.Encrypt("u", "p", "dummy"); err == nil {
		t.Fatal("unconfiguredReq.Encrypt non-empty must fail")
	}
	if _, err := unconfiguredReq.Decrypt("u", "p", "enc:v4:unknown"); err == nil {
		t.Fatal("unconfiguredReq.Decrypt unknown prefix must fail")
	}

	// Optional vault without key passes through unknown prefix unchanged.
	unconfiguredOpt := &KeyVault{Required: false}
	if out, err := unconfiguredOpt.Decrypt("u", "p", "enc:v4:unknown"); err != nil || out != "enc:v4:unknown" {
		t.Fatalf("unconfiguredOpt.Decrypt unknown prefix = (%q, %v)", out, err)
	}

	// Cross-version prefix confusion must fail GCM authentication.
	v1 := sealV1ForR127(t, secretA, "u-r127", "p-r127", "val-v1-r127")
	v2, err := vaultA.Encrypt("u-r127", "p-r127", "val-v2-r127")
	if err != nil || !strings.HasPrefix(v2, EncPrefixV2) {
		t.Fatalf("Encrypt v2 = (%q, %v)", v2, err)
	}
	v3, err := vaultA.Encrypt("", ":p-r127", "val-v3-r127")
	if err != nil || !strings.HasPrefix(v3, EncPrefixV3) {
		t.Fatalf("Encrypt v3 = (%q, %v)", v3, err)
	}
	v1Body := strings.TrimPrefix(v1, EncPrefixV1)
	v2Body := strings.TrimPrefix(v2, EncPrefixV2)
	v3Body := strings.TrimPrefix(v3, EncPrefixV3)
	for _, tc := range []struct {
		name string
		uid  string
		purp string
		ct   string
	}{
		{"v1 as v2", "u-r127", "p-r127", EncPrefixV2 + v1Body},
		{"v2 as v1", "u-r127", "p-r127", EncPrefixV1 + v2Body},
		{"v2 as v3", "u-r127", "p-r127", EncPrefixV3 + v2Body},
		{"v3 as v2", "", ":p-r127", EncPrefixV2 + v3Body},
		{"v3 ambiguous split", ":", "p-r127", v3},
	} {
		if _, err := vaultA.Decrypt(tc.uid, tc.purp, tc.ct); err == nil {
			t.Fatalf("cross-version case %s unexpectedly decrypted", tc.name)
		}
	}
	if pt, err := vaultA.Decrypt("", ":p-r127", v3); err != nil || pt != "val-v3-r127" {
		t.Fatalf("v3 empty-uid decrypt = (%q, %v)", pt, err)
	}

	// Cross-key decryption fails for v1, v2, and v3.
	if _, err := vaultB.Decrypt("u-r127", "p-r127", v1); err == nil {
		t.Fatal("vaultB decrypted vaultA v1")
	}
	if _, err := vaultB.Decrypt("u-r127", "p-r127", v2); err == nil {
		t.Fatal("vaultB decrypted vaultA v2")
	}
	if _, err := vaultB.Decrypt("", ":p-r127", v3); err == nil {
		t.Fatal("vaultB decrypted vaultA v3")
	}

	// Empty uid and purpose round-trip on v2.
	v2Empty, err := vaultA.Encrypt("", "", "val-empty-aad")
	if err != nil || !strings.HasPrefix(v2Empty, EncPrefixV2) {
		t.Fatalf("Encrypt empty aad = (%q, %v)", v2Empty, err)
	}
	if pt, err := vaultA.Decrypt("", "", v2Empty); err != nil || pt != "val-empty-aad" {
		t.Fatalf("Decrypt empty aad = (%q, %v)", pt, err)
	}
	if _, err := vaultA.Decrypt("a", "", v2Empty); err == nil {
		t.Fatal("empty aad cross-decrypted with non-empty uid")
	}

	// Exact raw length boundary: 28 bytes (nonce 12 + tag 16) rejected; 29 bytes (1-byte plaintext) accepted.
	raw28 := EncPrefixV2 + base64.RawStdEncoding.EncodeToString(make([]byte, 28))
	if _, err := vaultA.Decrypt("u-r127", "p-r127", raw28); err == nil || !strings.Contains(err.Error(), "length") {
		t.Fatalf("28-byte raw ciphertext err = %v, want length error", err)
	}
	ct1, err := vaultA.Encrypt("u-r127", "p-r127", "x")
	if err != nil {
		t.Fatalf("Encrypt 1-byte plaintext: %v", err)
	}
	if pt, err := vaultA.Decrypt("u-r127", "p-r127", ct1); err != nil || pt != "x" {
		t.Fatalf("Decrypt 1-byte plaintext = (%q, %v)", pt, err)
	}

	// Invalid base64 rejected.
	if _, err := vaultA.Decrypt("u-r127", "p-r127", EncPrefixV2+"!@#$"); err == nil || !strings.Contains(err.Error(), "corrupt") {
		t.Fatalf("invalid base64 err = %v", err)
	}

	// NeedsReencrypt trims whitespace around enc:v1: prefix.
	if !NeedsReencrypt("  \t" + EncPrefixV1 + "abc\n ") {
		t.Fatal("expected NeedsReencrypt true for trimmed enc:v1:")
	}

	// Multi-byte UTF-8 rune boundaries in Fingerprint.
	if got := Fingerprint("αβγδεζη"); got != "" {
		t.Fatalf("Fingerprint(7 multi-byte runes) = %q, want empty", got)
	}
	if got := Fingerprint(" αβγδεζηθ "); got != "αβγδ…εζηθ" {
		t.Fatalf("Fingerprint(8 multi-byte runes) = %q, want αβγδ…εζηθ", got)
	}
	if got := Fingerprint("abcd\x00efgh"); got != "" {
		t.Fatalf("Fingerprint with control char = %q, want empty", got)
	}
	if got := Fingerprint("abcd" + string([]byte{0xff}) + "efgh"); got != "" {
		t.Fatalf("Fingerprint with invalid UTF-8 = %q, want empty", got)
	}
}

func TestRedactSecretsThresholdBoundariesR127(t *testing.T) {
	if RedactSecrets("") != "" {
		t.Fatal("empty string should stay empty")
	}

	// Exact length thresholds assembled dynamically without literal key prefixes.
	apiPfx := "AI" + "za"
	apiShort := apiPfx + strings.Repeat("a", 19)
	apiMin := apiPfx + strings.Repeat("a", 20)
	if RedactSecrets(apiShort) != apiShort {
		t.Fatalf("short api string unexpectedly redacted")
	}
	if got := RedactSecrets(apiMin); got != "[REDACTED_API_KEY]" {
		t.Fatalf("min api string = %q, want [REDACTED_API_KEY]", got)
	}
	apiEncoded := apiPfx + strings.Repeat("b", 18) + "%2D%5f"
	if got := RedactSecrets(apiEncoded); got != "[REDACTED_API_KEY]" {
		t.Fatalf("url-encoded api string = %q, want [REDACTED_API_KEY]", got)
	}

	oauthPfx := "ya" + "29."
	oauthShort := oauthPfx + strings.Repeat("c", 15)
	oauthMin := oauthPfx + strings.Repeat("c", 16)
	if RedactSecrets(oauthShort) != oauthShort {
		t.Fatalf("short oauth token unexpectedly redacted")
	}
	if got := RedactSecrets(oauthMin); got != "[REDACTED_TOKEN]" {
		t.Fatalf("min oauth token = %q, want [REDACTED_TOKEN]", got)
	}
	if got := RedactSecrets("ya" + "29%2E" + strings.Repeat("c", 15) + "%5f"); got != "[REDACTED_TOKEN]" {
		t.Fatalf("encoded oauth token = %q", got)
	}

	refShort := "1/" + "/" + strings.Repeat("d", 19)
	refMin := "1/" + "/" + strings.Repeat("d", 20)
	if RedactSecrets(refShort) != refShort {
		t.Fatalf("short refresh token unexpectedly redacted")
	}
	if got := RedactSecrets(refMin); got != "[REDACTED_TOKEN]" {
		t.Fatalf("min refresh token = %q, want [REDACTED_TOKEN]", got)
	}
	if got := RedactSecrets("1%2F%2F" + strings.Repeat("d", 20)); got != "[REDACTED_TOKEN]" {
		t.Fatalf("encoded refresh token = %q", got)
	}

	bearerShort := "Bearer " + strings.Repeat("e", 15)
	bearerMin := "Bearer+" + strings.Repeat("e", 16) + "%3D"
	if RedactSecrets(bearerShort) != bearerShort {
		t.Fatalf("short bearer token unexpectedly redacted")
	}
	if got := RedactSecrets(bearerMin); got != "Bearer [REDACTED_TOKEN]" {
		t.Fatalf("min bearer token = %q, want Bearer [REDACTED_TOKEN]", got)
	}

	jwtPfx := "ey" + "J"
	jwtShort := jwtPfx + strings.Repeat("f", 8) + "." + strings.Repeat("g", 8) + "." + strings.Repeat("h", 7)
	jwtMin := jwtPfx + strings.Repeat("f", 8) + "." + strings.Repeat("g", 8) + "." + strings.Repeat("h", 8)
	if RedactSecrets(jwtShort) != jwtShort {
		t.Fatalf("short jwt unexpectedly redacted")
	}
	if got := RedactSecrets(jwtMin); got != "[REDACTED_JWT]" {
		t.Fatalf("min jwt = %q, want [REDACTED_JWT]", got)
	}

	// Session cookie boundary cases.
	for _, keep := range []string{
		"shelfbox_session=; Max-Age=0",
		"my_shelfbox_session=dummy_keep_r127",
	} {
		if got := RedactSecrets(keep); got != keep {
			t.Fatalf("RedactSecrets(%q) = %q, want unchanged", keep, got)
		}
	}
	if got := RedactSecrets("shelfbox_session='dummy_sq_r127'; next=1"); got != "shelfbox_session=[REDACTED_SESSION]; next=1" {
		t.Fatalf("single-quoted cookie = %q", got)
	}
	if got := RedactSecrets(`{"c":"shelfbox_session=\"dummy_jq_r127\"; HttpOnly"}`); strings.Contains(got, "dummy_jq_r127") || !strings.Contains(got, "HttpOnly") {
		t.Fatalf("json-escaped cookie = %q", got)
	}
	if got := RedactSecrets("shelfbox_session=dummy_nl_r127\nnext=ok"); got != "shelfbox_session=[REDACTED_SESSION]\nnext=ok" {
		t.Fatalf("newline cookie = %q", got)
	}

	// Lowercase generic PEM and truncated EC PEM using split headers.
	beginGeneric := "-----be" + "gin private key-----"
	endGeneric := "-----en" + "d private key-----"
	beginEC := "-----BE" + "GIN EC PRIVATE KEY-----"
	in := "a " + beginGeneric + "\nline1\n" + endGeneric + " b " + beginEC + "\nline2\nline3"
	if got := RedactSecrets(in); got != "a [REDACTED_PRIVATE_KEY] b [REDACTED_PRIVATE_KEY]" {
		t.Fatalf("PEM redaction = %q", got)
	}
}

func TestKeyVaultR127ConcurrentRace(t *testing.T) {
	secret := "dummy-vault-secret-r127-race-0123456789"
	vault, err := NewKeyVault(secret, true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}
	legacyV1 := sealV1ForR127(t, secret, "u-r127", "p-r127", "legacy-r127")
	apiPfx := "AI" + "za"

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				uid, purpose := "u-r127", "p-r127"
				if (id+j)%2 == 1 {
					uid, purpose = "", ":p-r127"
				}
				ct, eErr := vault.Encrypt(uid, purpose, "dummy-r127-val")
				if eErr != nil {
					t.Errorf("Encrypt: %v", eErr)
					return
				}
				if pt, dErr := vault.Decrypt(uid, purpose, ct); dErr != nil || pt != "dummy-r127-val" {
					t.Errorf("Decrypt = (%q, %v)", pt, dErr)
				}
				if pt1, err1 := vault.Decrypt("u-r127", "p-r127", legacyV1); err1 != nil || pt1 != "legacy-r127" {
					t.Errorf("Decrypt v1 = (%q, %v)", pt1, err1)
				}
				_ = Fingerprint("αβγδεζηθ")
				_ = RedactSecrets(apiPfx + strings.Repeat("Z", 20))
				_ = RedactSecrets("shelfbox_session='dummy_race_r127'; ok=1")
			}
		}(i)
	}
	wg.Wait()
}

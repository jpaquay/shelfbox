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

func TestVaultHardenR142_OptionalPlaintextUnknownVersionAndTrimmedV3AAD(t *testing.T) {
	t.Parallel()

	// Exact 31 vs 32 trimmed bytes and interior Unicode spaces in NewKeyVault.
	pad31 := " \t\r\n" + strings.Repeat("m", MinVaultSecretBytes-1) + "\n\t "
	if _, err := NewKeyVault(pad31, true); err == nil {
		t.Fatal("expected 31 trimmed bytes to be rejected")
	}
	pad32 := " \t\r\n" + strings.Repeat("m", MinVaultSecretBytes-2) + "\u00a0x" + "\r\n "
	optVault, err := NewKeyVault(pad32, false)
	if err != nil {
		t.Fatalf("expected 32 trimmed bytes with interior NBSP to succeed: %v", err)
	}
	reqVault, err := NewKeyVault(pad32, true)
	if err != nil {
		t.Fatalf("NewKeyVault required: %v", err)
	}

	// Optional vault with key decrypts plaintext and unknown version prefixes unchanged;
	// required vault rejects unknown prefix as unencrypted.
	const unknownCT = "enc:v4:opaque-payload-r142"
	if got, err := optVault.Decrypt("u1", "p1", "legacy-plain-r142"); err != nil || got != "legacy-plain-r142" {
		t.Fatalf("optVault.Decrypt plaintext = (%q, %v)", got, err)
	}
	if got, err := optVault.Decrypt("u1", "p1", unknownCT); err != nil || got != unknownCT {
		t.Fatalf("optVault.Decrypt unknown prefix = (%q, %v)", got, err)
	}
	if _, err := reqVault.Decrypt("u1", "p1", unknownCT); err == nil {
		t.Fatal("reqVault.Decrypt unknown prefix must fail closed")
	}

	// enc:v3: trims whitespace around colon-bearing uid/purpose and separates 3-colon tuples.
	ct3, err := reqVault.Encrypt("  a:b:c  ", "  d  ", "  dummy-secret-r142  ")
	if err != nil || !strings.HasPrefix(ct3, EncPrefixV3) {
		t.Fatalf("Encrypt v3 = (%q, %v)", ct3, err)
	}
	if NeedsReencrypt(ct3) {
		t.Fatal("enc:v3: must not report NeedsReencrypt")
	}
	if got, err := reqVault.Decrypt("a:b:c", "d", ct3); err != nil || got != "dummy-secret-r142" {
		t.Fatalf("Decrypt v3 trimmed = (%q, %v)", got, err)
	}
	for _, pair := range [][2]string{
		{"a:b", "c:d"},
		{"a", "b:c:d"},
		{"a:b:c", "d " + "x"},
	} {
		if _, err := reqVault.Decrypt(pair[0], pair[1], ct3); err == nil {
			t.Errorf("enc:v3: decrypted under colliding tuple (%q, %q)", pair[0], pair[1])
		}
	}

	// Legacy enc:v1: with colon-bearing uid/purpose remains decryptable and upgrades to enc:v3:.
	trimmedSecret := strings.Trim(pad32, " \t\r\n")
	sum := sha256.Sum256([]byte(trimmedSecret))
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
	v1CT := EncPrefixV1 + base64.RawStdEncoding.EncodeToString(
		gcm.Seal(nonce, nonce, []byte("legacy-val-r142"), []byte("org:team:api:key")),
	)
	if !NeedsReencrypt("  " + v1CT + "  ") {
		t.Fatal("legacy enc:v1: must report NeedsReencrypt")
	}
	plainV1, err := reqVault.Decrypt("org:team", "api:key", v1CT)
	if err != nil || plainV1 != "legacy-val-r142" {
		t.Fatalf("Decrypt legacy v1 = (%q, %v)", plainV1, err)
	}
	upgraded, err := reqVault.Encrypt("org:team", "api:key", plainV1)
	if err != nil || !strings.HasPrefix(upgraded, EncPrefixV3) || NeedsReencrypt(upgraded) {
		t.Fatalf("upgraded ciphertext = (%q, %v)", upgraded, err)
	}

	// ValidateGeminiKeyFormat exact length bounds (built dynamically to avoid literal key prefixes).
	pfx := "AI" + "za"
	for _, tc := range []struct {
		name    string
		key     string
		wantErr bool
	}{
		{"len_29", pfx + strings.Repeat("x", 25), true},
		{"len_30", "  " + pfx + strings.Repeat("x", 26) + "  ", false},
		{"len_64", pfx + strings.Repeat("y", 60), false},
		{"len_65", pfx + strings.Repeat("y", 61), true},
		{"bad_char", pfx + strings.Repeat("x", 25) + "!", true},
		{"wrong_pfx", "XXyy" + strings.Repeat("x", 26), true},
	} {
		err := ValidateGeminiKeyFormat(tc.key)
		if (err != nil) != tc.wantErr {
			t.Errorf("ValidateGeminiKeyFormat(%s) err=%v, wantErr=%v", tc.name, err, tc.wantErr)
		}
	}

	// Fingerprint Unicode rune boundaries and invalid inputs.
	if got := Fingerprint("1234567"); got != "" {
		t.Fatalf("Fingerprint 7 runes = %q, want empty", got)
	}
	if got := Fingerprint("  αβγδεζηθ  "); got != "αβγδ…εζηθ" {
		t.Fatalf("Fingerprint 8 unicode runes = %q", got)
	}
	if got := Fingerprint("abcd\x00efgh"); got != "" {
		t.Fatalf("Fingerprint control char = %q, want empty", got)
	}
	if got := Fingerprint("abcd\xffefgh"); got != "" {
		t.Fatalf("Fingerprint invalid UTF-8 = %q, want empty", got)
	}
}

func TestVaultHardenR142_RedactSecretsFormEncodedDelimitersAndConcurrentRace(t *testing.T) {
	t.Parallel()

	// Construct synthetic test tokens dynamically (no literal secret prefixes or PEM headers).
	keyPfx := "AI" + "za"
	dynAPIKey := keyPfx + "0123456789%2dabcdef%5fXYZ123"
	dynOAuth := "ya29%2e0123456789abcdef%2dxyz"
	dynRefresh := "1%2F%2F0123456789abcdef%5fXYZ123"
	dynJWT := "eyJ01234567%2eeyJ89abcdef%2esig01234567"
	dynBearer := "Bearer+AbCdEfGhIjKlMnOpQrStUvWx%3d%3d"
	dynHeaderBearer := "Authorization%3ABearer%20ZzYyXxWwVvUuTtSsRrQqPp"
	dynCookieEsc := `shelfbox_session%3d"abc\"def"; other=1`
	dynCookieSingle := `shelfbox_session%3d'xyz\'uvw'; next=2`

	pemOpen := "-----BE" + "GIN RSA PRIVATE KEY-----"
	pemClose := "-----E" + "ND RSA PRIVATE KEY-----"
	certOpen := "-----BE" + "GIN CERTIFICATE-----"
	certClose := "-----E" + "ND CERTIFICATE-----"

	cases := []struct {
		name     string
		in       string
		mustHave string
		mustHide string
	}{
		{"pct_api_key", "err key=" + dynAPIKey + " end", "[REDACTED_API_KEY]", "0123456789"},
		{"pct_oauth", "tok=" + dynOAuth, "[REDACTED_TOKEN]", "0123456789abcdef"},
		{"pct_refresh", "rt=" + dynRefresh, "[REDACTED_TOKEN]", "0123456789abcdef"},
		{"pct_jwt", "jwt=" + dynJWT, "[REDACTED_JWT]", "eyJ89abcdef"},
		{"form_bearer", dynBearer, "Bearer [REDACTED_TOKEN]", "AbCdEfGhIjKlMnOp"},
		{"hdr_pct_bearer", dynHeaderBearer, "Authorization%3ABearer [REDACTED_TOKEN]", "ZzYyXxWwVvUuTtSs"},
		{"cookie_esc_dq", dynCookieEsc, "shelfbox_session=[REDACTED_SESSION]; other=1", `abc\"def`},
		{"cookie_esc_sq", dynCookieSingle, "shelfbox_session=[REDACTED_SESSION]; next=2", `xyz\'uvw`},
		{"pem_closed", "pre " + pemOpen + "\nBODY\n" + pemClose + " post", "pre [REDACTED_PRIVATE_KEY] post", "BODY"},
		{"pem_truncated", "pre " + pemOpen + "\nCUTOFF_BODY", "pre [REDACTED_PRIVATE_KEY]", "CUTOFF_BODY"},
		{"non_private_cert", certOpen + "\nPUBLIC_DATA\n" + certClose, "PUBLIC_DATA", ""},
		{"non_delim_bearer", "my_Bearer 1234567890abcdef1234", "1234567890abcdef1234", ""},
		{"non_delim_cookie", "my_shelfbox_session=keepme123", "keepme123", ""},
		{"empty", "", "", ""},
	}

	for _, tc := range cases {
		got := RedactSecrets(tc.in)
		if tc.mustHave != "" && !strings.Contains(got, tc.mustHave) {
			t.Errorf("%s: got %q, want substring %q", tc.name, got, tc.mustHave)
		}
		if tc.mustHide != "" && strings.Contains(got, tc.mustHide) {
			t.Errorf("%s: leaked %q in %q", tc.name, tc.mustHide, got)
		}
	}

	// Concurrent vault operations + redaction under -race.
	v, err := NewKeyVault(strings.Repeat("q", MinVaultSecretBytes+8), true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}
	var wg sync.WaitGroup
	errs := make(chan string, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			uid := "tenant:sub"
			if id%2 == 0 {
				uid = "tenant-plain"
			}
			ct, err := v.Encrypt(uid, "api:key", "dummy-concurrent-r142")
			if err != nil {
				errs <- "encrypt failed: " + err.Error()
				return
			}
			pt, err := v.Decrypt(uid, "api:key", ct)
			if err != nil || pt != "dummy-concurrent-r142" {
				errs <- "decrypt mismatch"
				return
			}
			_ = NeedsReencrypt(ct)
			_ = Fingerprint("1234567890abcdef")
			redacted := RedactSecrets(dynHeaderBearer + " " + dynAPIKey)
			if strings.Contains(redacted, "ZzYyXxWwVvUuTtSs") || strings.Contains(redacted, "0123456789") {
				errs <- "redaction leaked secret"
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Fatal(msg)
	}
}

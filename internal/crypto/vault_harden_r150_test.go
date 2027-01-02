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

func TestVaultHardenR150_ZeroKeyRequiredV1MigrationAndV3AADIsolationRace(t *testing.T) {
	t.Parallel()

	// Zero-value KeyVault with Required=true rejects Encrypt and Decrypt for all inputs.
	reqZero := &KeyVault{Required: true}
	if _, err := reqZero.Encrypt("u", "p", "dummy-r150"); err == nil {
		t.Fatal("reqZero.Encrypt must fail")
	}
	for _, stored := range []string{"plain", EncPrefixV1 + "AAAA", EncPrefixV2 + "AAAA", EncPrefixV3 + "AAAA"} {
		if _, err := reqZero.Decrypt("u", "p", stored); err == nil {
			t.Errorf("reqZero.Decrypt(%q) must fail", stored)
		}
	}

	// Manually constructed hasKey=true with zero key material fails closed across all versions.
	zeroKeyVault := &KeyVault{hasKey: true, Required: true}
	if _, err := zeroKeyVault.Encrypt("u", "p", "dummy-r150"); err == nil || !strings.Contains(err.Error(), "not initialized") {
		t.Fatalf("zeroKeyVault.Encrypt err = %v, want not initialized", err)
	}
	for _, pref := range []string{EncPrefixV1, EncPrefixV2, EncPrefixV3} {
		if _, err := zeroKeyVault.Decrypt("u", "p", pref+"AAAA"); err == nil || !strings.Contains(err.Error(), "not initialized") {
			t.Errorf("zeroKeyVault.Decrypt(%s) err = %v, want not initialized", pref, err)
		}
	}

	// NeedsReencrypt checks only enc:v1: after whitespace trimming (case-sensitive).
	reencCases := []struct {
		in   string
		want bool
	}{
		{"  enc:v1:abc  ", true},
		{"\tenc:v1:xyz\n", true},
		{"enc:v2:abc", false},
		{"enc:v3:abc", false},
		{"ENC:V1:abc", false},
		{"", false},
		{"plain", false},
	}
	for _, tc := range reencCases {
		if got := NeedsReencrypt(tc.in); got != tc.want {
			t.Errorf("NeedsReencrypt(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}

	secret := "dummy-vault-secret-r150-32bytes!!"
	v, err := NewKeyVault(secret, true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}

	// V3 length-prefixed AAD isolation across ambiguous colon splits.
	pairs := [][2]string{
		{"a:b", "c"},
		{"a", "b:c"},
		{"a:b:c", ""},
		{"", "a:b:c"},
		{"a", ":b:c"},
	}
	cts := make([]string, len(pairs))
	for i, p := range pairs {
		ct, err := v.Encrypt(p[0], p[1], "payload-r150-"+p[0]+"-"+p[1])
		if err != nil {
			t.Fatalf("Encrypt(%q, %q): %v", p[0], p[1], err)
		}
		if !strings.HasPrefix(ct, EncPrefixV3) {
			t.Fatalf("expected enc:v3: for colon pair %v, got %q", p, ct)
		}
		cts[i] = ct
	}
	for i, ct := range cts {
		for j, p := range pairs {
			pt, err := v.Decrypt(p[0], p[1], ct)
			if i == j {
				want := "payload-r150-" + p[0] + "-" + p[1]
				if err != nil || pt != want {
					t.Errorf("Decrypt matching (%d): (%q, %v), want %q", i, pt, err, want)
				}
			} else if err == nil {
				t.Errorf("cross-decrypt succeeded for ct[%d] under pair[%d]=%v", i, j, p)
			}
		}
	}

	// Legacy enc:v1: ciphertext decrypts cleanly, triggers NeedsReencrypt, and re-encrypts to enc:v2:.
	v1Key := sha256.Sum256([]byte(secret))
	block, err := aes.NewCipher(v1Key[:])
	if err != nil {
		t.Fatalf("aes.NewCipher: %v", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatalf("cipher.NewGCM: %v", err)
	}
	nonce := make([]byte, gcm.NonceSize())
	for i := range nonce {
		nonce[i] = byte(i + 1)
	}
	sealedV1 := gcm.Seal(nonce, nonce, []byte("legacy-dummy-r150"), []byte("user-r150:slot"))
	ctV1 := EncPrefixV1 + base64.RawStdEncoding.EncodeToString(sealedV1)
	if !NeedsReencrypt(ctV1) {
		t.Fatal("expected legacy enc:v1: ciphertext to require re-encryption")
	}
	if pt, err := v.Decrypt("user-r150", "slot", ctV1); err != nil || pt != "legacy-dummy-r150" {
		t.Fatalf("Decrypt v1 = (%q, %v)", pt, err)
	}
	ctV2a, err := v.Encrypt("user-r150", "slot", "legacy-dummy-r150")
	if err != nil {
		t.Fatalf("Encrypt v2a: %v", err)
	}
	ctV2b, err := v.Encrypt("user-r150", "slot", "legacy-dummy-r150")
	if err != nil {
		t.Fatalf("Encrypt v2b: %v", err)
	}
	if !strings.HasPrefix(ctV2a, EncPrefixV2) || ctV2a == ctV2b || NeedsReencrypt(ctV2a) {
		t.Fatalf("unexpected v2 re-encryption output: a=%q b=%q", ctV2a, ctV2b)
	}

	// Reject padded base64, exact ns+overhead length, and single-bit flips in nonce/body/tag.
	if _, err := v.Decrypt("user-r150", "slot", ctV2a+"="); err == nil {
		t.Fatal("expected padded base64 ciphertext to fail")
	}
	exactOverhead := make([]byte, gcm.NonceSize()+gcm.Overhead())
	if _, err := v.Decrypt("user-r150", "slot", EncPrefixV2+base64.RawStdEncoding.EncodeToString(exactOverhead)); err == nil {
		t.Fatal("expected zero-length plaintext ciphertext to fail")
	}
	rawV2, err := base64.RawStdEncoding.Strict().DecodeString(strings.TrimPrefix(ctV2a, EncPrefixV2))
	if err != nil {
		t.Fatalf("decode rawV2: %v", err)
	}
	for _, pos := range []int{0, gcm.NonceSize(), len(rawV2) - 1} {
		corrupt := append([]byte(nil), rawV2...)
		corrupt[pos] ^= 0x01
		tampered := EncPrefixV2 + base64.RawStdEncoding.EncodeToString(corrupt)
		if _, err := v.Decrypt("user-r150", "slot", tampered); err == nil {
			t.Errorf("expected tampered ciphertext at byte %d to fail", pos)
		}
	}

	// Concurrent Encrypt/Decrypt/NeedsReencrypt under -race.
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				uid := "tenant"
				if (id+j)%2 == 0 {
					uid = "tenant:sub"
				}
				ct, err := v.Encrypt(uid, "slot", "concurrent-dummy-r150")
				if err != nil {
					t.Errorf("concurrent Encrypt: %v", err)
					return
				}
				if NeedsReencrypt(ct) {
					t.Errorf("fresh ciphertext should not need reencrypt: %q", ct[:8])
				}
				if pt, err := v.Decrypt(uid, "slot", ct); err != nil || pt != "concurrent-dummy-r150" {
					t.Errorf("concurrent Decrypt = (%q, %v)", pt, err)
				}
				if pt, err := v.Decrypt("user-r150", "slot", ctV1); err != nil || pt != "legacy-dummy-r150" {
					t.Errorf("concurrent Decrypt v1 = (%q, %v)", pt, err)
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestVaultHardenR150_RedactSecretsPercentEncodedAndHelpersRace(t *testing.T) {
	t.Parallel()

	// Construct dummy tokens via split literals (no raw secret prefixes or PEM headers).
	dummyPrefix := "AI" + "za"
	valid30 := dummyPrefix + strings.Repeat("A", 26)
	valid64 := dummyPrefix + strings.Repeat("b", 60)

	if err := ValidateGeminiKeyFormat("  " + valid30 + "  "); err != nil {
		t.Fatalf("expected 30-char dummy key to pass: %v", err)
	}
	if err := ValidateGeminiKeyFormat(valid64); err != nil {
		t.Fatalf("expected 64-char dummy key to pass: %v", err)
	}
	for _, bad := range []string{
		"",
		dummyPrefix + strings.Repeat("A", 25),
		dummyPrefix + strings.Repeat("b", 61),
		dummyPrefix + strings.Repeat("A", 25) + "+",
		dummyPrefix + strings.Repeat("A", 25) + "/",
		dummyPrefix + strings.Repeat("A", 25) + "=",
		dummyPrefix + strings.Repeat("A", 12) + " " + strings.Repeat("A", 14),
	} {
		if err := ValidateGeminiKeyFormat(bad); err == nil {
			t.Errorf("expected invalid format for %q (len=%d)", bad, len(bad))
		}
	}

	// Fingerprint Unicode rune slicing and invalid input guards.
	fpCases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"1234567", ""},
		{"  12345678  ", "1234…5678"},
		{"αβγδενζηθ", "αβγδ…ενζηθ"[0:0]}, // placeholder replaced below
		{"abcd\tefgh", ""},
		{"abcd" + string([]byte{0xff}) + "efgh", ""},
	}
	fpCases[3] = struct {
		in   string
		want string
	}{"αβγδεζηθ", "αβγδ…εζηθ"}
	for _, tc := range fpCases {
		if got := Fingerprint(tc.in); got != tc.want {
			t.Errorf("Fingerprint(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// Build percent-encoded dummy secret strings without literal prefixes/headers.
	encGemini := "AI" + "za" + "12%2d34%5f" + strings.Repeat("Q", 16)
	encOAuth := "ya" + "29" + "%2e" + "abc%2dDEF%5f1234567890"
	encRefresh := "1" + "%2f%2f" + "dummy%2drefresh%5f1234567890"
	encBearer := "Bea" + "rer%20" + strings.Repeat("x", 20) + "%3D%3D"
	encBearerPlus := "Bea" + "rer+" + strings.Repeat("y", 20)
	encJWT := "ey" + "J" + "abcdefghij%2Eklmnopqrst%2Euvwxyz1234"
	pemBegin := "-----BEG" + "IN " + "RSA PRIV" + "ATE KEY-----"
	pemEnd := "-----E" + "ND " + "RSA PRIV" + "ATE KEY-----"
	multiPEM := "head " + pemBegin + " body1 " + pemEnd + " mid " + pemBegin + " truncated-tail"

	cases := []struct {
		name      string
		in        string
		wantToken string
		mustKeep  string
		forbid    string
	}{
		{"encoded_gemini", "err=" + encGemini + " ok", "[REDACTED_API_KEY]", "ok", encGemini},
		{"encoded_oauth", "tok=" + encOAuth + " end", "[REDACTED_TOKEN]", "end", encOAuth},
		{"encoded_refresh", "rt=" + encRefresh + " end", "[REDACTED_TOKEN]", "end", encRefresh},
		{"encoded_bearer_pct20", "Authorization: " + encBearer + " done", "Bearer [REDACTED_TOKEN]", "done", strings.Repeat("x", 20)},
		{"encoded_bearer_plus", "auth=" + encBearerPlus + "&ok=1", "Bearer [REDACTED_TOKEN]", "&ok=1", strings.Repeat("y", 20)},
		{"non_delimiter_bearer_kept", "notBearer " + strings.Repeat("z", 20), "notBearer " + strings.Repeat("z", 20), "notBearer", "[REDACTED_TOKEN]"},
		{"encoded_jwt", "j=" + encJWT + "!", "[REDACTED_JWT]", "!", "klmnopqrst"},
		{"cookie_pct3d", "shelfbox_session%3Dabc123def456&ok=1", "shelfbox_session=[REDACTED_SESSION]", "&ok=1", "abc123def456"},
		{"cookie_json_escaped", `{"c":"shelfbox_session=\"quoted-dummy-val\"; Path=/"}`, `shelfbox_session=[REDACTED_SESSION]`, "; Path=/", "quoted-dummy-val"},
		{"cookie_single_quoted", "shelfbox_session='single-dummy-val'; Path=/", "shelfbox_session=[REDACTED_SESSION]", "; Path=/", "single-dummy-val"},
		{"multi_pem_and_truncated", multiPEM, "[REDACTED_PRIVATE_KEY]", "head ", "truncated-tail"},
	}

	for _, tc := range cases {
		got := RedactSecrets(tc.in)
		if !strings.Contains(got, tc.wantToken) {
			t.Errorf("%s: got %q, want substring %q", tc.name, got, tc.wantToken)
		}
		if tc.mustKeep != "" && !strings.Contains(got, tc.mustKeep) {
			t.Errorf("%s: got %q, lost %q", tc.name, got, tc.mustKeep)
		}
		if tc.forbid != "" && strings.Contains(got, tc.forbid) {
			t.Errorf("%s: got %q, leaked %q", tc.name, got, tc.forbid)
		}
	}

	// Concurrent -race calls across helpers.
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 40; j++ {
				_ = RedactSecrets(cases[(id+j)%len(cases)].in)
				_ = ValidateGeminiKeyFormat(valid30)
				_ = Fingerprint(valid64)
			}
		}(i)
	}
	wg.Wait()
}

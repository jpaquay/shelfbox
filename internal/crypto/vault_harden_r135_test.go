package crypto

import (
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestVaultHardenR135_RedactSecretsCoverage(t *testing.T) {
	// Construct test patterns dynamically so no literal key/PEM headers appear in source.
	dummyAPIKey := "AI" + "za" + strings.Repeat("Q", 18) + "0123456789"
	dummyAPIKeyEnc := "AI" + "za" + "abcdef%2d1234%5f5678901234"
	dummyOAuth := "ya" + "29." + strings.Repeat("x", 24)
	dummyOAuthEnc := "ya" + "29%2e" + "abcd%2defgh%5f1234567890"
	dummyRefresh := "1" + "//" + strings.Repeat("r", 24)
	dummyRefreshEnc := "1%2f%2f" + strings.Repeat("r", 22) + "%2d1"
	dummyBearerVal := "tok_dummy_0123456789abcdef"
	dummyJWT := "eyJ" + "header012345" + "." + "payload012345" + "." + "signature0123"
	dummyJWTEnc := "eyJ" + "header012345" + "%2e" + "payload012345" + "%2e" + "signature0123"
	pemBegin := "-----" + "BEGIN RSA PRIVATE KEY" + "-----"
	pemEnd := "-----" + "END RSA PRIVATE KEY" + "-----"
	dummyPEM := pemBegin + "\nMIIE_DUMMY_BODY_NOT_REAL\n" + pemEnd
	dummyPEMTrunc := pemBegin + "\nMIIE_TRUNCATED_DUMMY_BODY"

	cases := []struct {
		name      string
		in        string
		wantSub   string
		forbidSub string
	}{
		{"empty", "", "", ""},
		{"clean", "request completed in 12ms", "request completed in 12ms", "REDACTED"},
		{"api_key_plain", "err key=" + dummyAPIKey, "[REDACTED_API_KEY]", dummyAPIKey},
		{"api_key_encoded", "url?k=" + dummyAPIKeyEnc, "[REDACTED_API_KEY]", "abcdef%2d"},
		{"oauth_plain", "hdr=" + dummyOAuth, "[REDACTED_TOKEN]", dummyOAuth},
		{"oauth_encoded", "hdr=" + dummyOAuthEnc, "[REDACTED_TOKEN]", "abcd%2defgh"},
		{"refresh_plain", "rt=" + dummyRefresh, "[REDACTED_TOKEN]", dummyRefresh},
		{"refresh_encoded", "rt=" + dummyRefreshEnc, "[REDACTED_TOKEN]", "1%2f%2f"},
		{"bearer_space", "Authorization: Bearer " + dummyBearerVal, "Bearer [REDACTED_TOKEN]", dummyBearerVal},
		{"bearer_pct20", "auth=Bearer%20" + dummyBearerVal + "%3d", "Bearer [REDACTED_TOKEN]", dummyBearerVal},
		{"bearer_plus", "auth=Bearer+" + dummyBearerVal, "Bearer [REDACTED_TOKEN]", dummyBearerVal},
		{"bearer_word_boundary", "notBearer " + dummyBearerVal, "notBearer " + dummyBearerVal, "REDACTED"},
		{"jwt_plain", "tok=" + dummyJWT, "[REDACTED_JWT]", "payload012345"},
		{"jwt_encoded", "tok=" + dummyJWTEnc, "[REDACTED_JWT]", "payload012345"},
		{"session_plain", "Cookie: shelfbox_session=abc.def; path=/", "shelfbox_session=[REDACTED_SESSION]; path=/", "abc.def"},
		{"session_encoded", "raw=shelfbox_session%3dxyz.123&next=1", "shelfbox_session=[REDACTED_SESSION]&next=1", "xyz.123"},
		{"session_quoted", `{"cookie":"shelfbox_session=\"quoted.val\""}`, `[REDACTED_SESSION]`, "quoted.val"},
		{"pem_full", "loaded " + dummyPEM + " ok", "[REDACTED_PRIVATE_KEY]", "MIIE_DUMMY_BODY_NOT_REAL"},
		{"pem_truncated", "loaded " + dummyPEMTrunc, "[REDACTED_PRIVATE_KEY]", "MIIE_TRUNCATED_DUMMY_BODY"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactSecrets(tc.in)
			if tc.in == "" && got != "" {
				t.Fatalf("expected empty string, got %q", got)
			}
			if tc.wantSub != "" && !strings.Contains(got, tc.wantSub) {
				t.Fatalf("RedactSecrets(%q) = %q, missing %q", tc.name, got, tc.wantSub)
			}
			if tc.forbidSub != "" && strings.Contains(got, tc.forbidSub) {
				t.Fatalf("RedactSecrets(%q) leaked %q in %q", tc.name, tc.forbidSub, got)
			}
		})
	}

	// Mixed multi-secret line must redact every secret class.
	mixed := fmt.Sprintf("key=%s Bearer %s jwt=%s shelfbox_session=s1.s2 %s", dummyAPIKey, dummyBearerVal, dummyJWT, dummyPEM)
	redacted := RedactSecrets(mixed)
	for _, leak := range []string{dummyAPIKey, dummyBearerVal, "payload012345", "s1.s2", "MIIE_DUMMY_BODY_NOT_REAL"} {
		if strings.Contains(redacted, leak) {
			t.Fatalf("mixed redaction leaked %q: %q", leak, redacted)
		}
	}
}

func TestVaultHardenR135_AADLengthPrefixAndV2V3Isolation(t *testing.T) {
	secret := strings.Repeat("v", MinVaultSecretBytes+4)
	vault, err := NewKeyVault(secret, true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}

	// Colon in uid/purpose must select enc:v3: with length-prefixed AAD so boundaries cannot collide.
	ctV3, err := vault.Encrypt("a:b", "c", "dummy-secret-val")
	if err != nil {
		t.Fatalf("Encrypt v3: %v", err)
	}
	if !strings.HasPrefix(ctV3, EncPrefixV3) {
		t.Fatalf("expected %s prefix, got %q", EncPrefixV3, ctV3)
	}
	if plain, err := vault.Decrypt("a:b", "c", ctV3); err != nil || plain != "dummy-secret-val" {
		t.Fatalf("Decrypt v3 failed: plain=%q err=%v", plain, err)
	}
	if _, err := vault.Decrypt("a", "b:c", ctV3); err == nil {
		t.Fatal("expected AAD boundary mismatch failure for enc:v3:")
	}

	// Normal uid/purpose must select enc:v2:.
	ctV2, err := vault.Encrypt("user1", "gemini", "dummy-secret-val-2")
	if err != nil {
		t.Fatalf("Encrypt v2: %v", err)
	}
	if !strings.HasPrefix(ctV2, EncPrefixV2) {
		t.Fatalf("expected %s prefix, got %q", EncPrefixV2, ctV2)
	}
	if NeedsReencrypt(ctV2) || NeedsReencrypt(ctV3) {
		t.Fatal("v2/v3 ciphertexts must not report NeedsReencrypt")
	}
	if !NeedsReencrypt(EncPrefixV1 + "abc") {
		t.Fatal("v1 ciphertext must report NeedsReencrypt")
	}
	if _, err := vault.Decrypt("user2", "gemini", ctV2); err == nil {
		t.Fatal("expected decrypt failure for wrong uid")
	}
	if _, err := vault.Decrypt("user1", "other", ctV2); err == nil {
		t.Fatal("expected decrypt failure for wrong purpose")
	}
	if _, err := vault.Decrypt("user1", "gemini", ctV2+"="); err == nil {
		t.Fatal("expected decrypt failure for padded base64")
	}
	if _, err := vault.Decrypt("user1", "gemini", EncPrefixV2+"AAAA"); err == nil {
		t.Fatal("expected decrypt failure for truncated ciphertext")
	}
	if _, err := vault.Decrypt("user1", "gemini", "plaintext-value"); err == nil {
		t.Fatal("required vault must reject unencrypted stored secret")
	}

	// Optional vault without key passes through plaintext but refuses encrypted payloads.
	optVault, err := NewKeyVault("", false)
	if err != nil {
		t.Fatalf("NewKeyVault optional: %v", err)
	}
	if got, err := optVault.Encrypt("u", "p", "plain"); err != nil || got != "plain" {
		t.Fatalf("optional Encrypt: got=%q err=%v", got, err)
	}
	for _, ct := range []string{ctV2, ctV3, EncPrefixV1 + "AAAA"} {
		if _, err := optVault.Decrypt("u", "p", ct); err == nil {
			t.Fatalf("optional vault without key must refuse decrypt of %q", ct)
		}
	}

	// NewKeyVault invalid secrets.
	for name, bad := range map[string]string{
		"empty_required": "",
		"short":          strings.Repeat("x", MinVaultSecretBytes-1),
		"control_char":   strings.Repeat("x", 16) + "\x00" + strings.Repeat("x", 16),
		"invalid_utf8":   strings.Repeat("x", 16) + "\xff" + strings.Repeat("x", 16),
		"edge_nbsp":      "\u00a0" + strings.Repeat("x", MinVaultSecretBytes),
	} {
		if _, err := NewKeyVault(bad, true); err == nil {
			t.Fatalf("NewKeyVault(%s) unexpectedly succeeded", name)
		}
	}

	// Format validator and Fingerprint edge cases.
	validFmt := "AI" + "za" + strings.Repeat("9", 30)
	if err := ValidateGeminiKeyFormat(validFmt); err != nil {
		t.Fatalf("ValidateGeminiKeyFormat valid: %v", err)
	}
	if err := ValidateGeminiKeyFormat("not-a-valid-key"); err == nil {
		t.Fatal("expected error for invalid key format")
	}
	if got := Fingerprint("short"); got != "" {
		t.Fatalf("expected empty fingerprint for short input, got %q", got)
	}
	if got := Fingerprint("abcd\x00efgh"); got != "" {
		t.Fatalf("expected empty fingerprint for control char, got %q", got)
	}
	if got := Fingerprint("abcd\xffefgh"); got != "" {
		t.Fatalf("expected empty fingerprint for invalid UTF-8, got %q", got)
	}
	if got := Fingerprint("αβγδεζηθ"); got != "αβγδ…εζηθ" {
		t.Fatalf("unexpected UTF-8 fingerprint: %q", got)
	}
}

func TestVaultHardenR135_ConcurrentVaultAndRedactRace(t *testing.T) {
	vault, err := NewKeyVault(strings.Repeat("r", MinVaultSecretBytes+8), true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}
	dummyAPIKey := "AI" + "za" + strings.Repeat("Z", 30)
	dummyFmt := "AI" + "za" + strings.Repeat("7", 30)
	pemHdr := "-----" + "BEGIN PRIVATE KEY" + "-----"

	var wg sync.WaitGroup
	for g := range 12 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 25 {
				uid := "user"
				if (id+i)%2 == 0 {
					uid = "tenant:sub"
				}
				plain := fmt.Sprintf("dummy-secret-%d-%d", id, i)
				ct, err := vault.Encrypt(uid, "gemini", plain)
				if err != nil {
					t.Errorf("Encrypt: %v", err)
					return
				}
				got, err := vault.Decrypt(uid, "gemini", ct)
				if err != nil || got != plain {
					t.Errorf("Decrypt mismatch: got=%q want=%q err=%v", got, plain, err)
					return
				}
				_ = NeedsReencrypt(ct)
				_ = Fingerprint(dummyFmt)
				_ = ValidateGeminiKeyFormat(dummyFmt)
				out := RedactSecrets("k=" + dummyAPIKey + " " + pemHdr + "\nFAKE")
				if strings.Contains(out, dummyAPIKey) || strings.Contains(out, "FAKE") {
					t.Errorf("leak in concurrent RedactSecrets: %q", out)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

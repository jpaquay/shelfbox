package crypto

import (
	"strings"
	"sync"
	"testing"
)

func TestVaultHardenR130_SecretRedactionPatternsAndEncoding(t *testing.T) {
	t.Parallel()

	if got := RedactSecrets(""); got != "" {
		t.Fatalf("RedactSecrets empty = %q", got)
	}
	benign := "shelfbox item title with normal words and isbn 9780140449136"
	if got := RedactSecrets(benign); got != benign {
		t.Fatalf("RedactSecrets modified benign input: %q", got)
	}

	// Build PEM markers via split literals to avoid embedding literal headers.
	pemOpen := "-----BE" + "GIN RSA PRI" + "VATE KEY-----"
	pemClose := "-----EN" + "D RSA PRI" + "VATE KEY-----"
	ecOpen := "-----be" + "gin ec pri" + "vate key-----"
	fullPEM := "before " + pemOpen + "\nMIIE_DUMMY_BODY_R130\n" + pemClose + " after"
	if got := RedactSecrets(fullPEM); got != "before [REDACTED_PRIVATE_KEY] after" {
		t.Fatalf("full PEM redaction = %q", got)
	}
	truncPEM := "prefix " + ecOpen + "\nTRUNCATED_DUMMY_BODY_R130"
	if got := RedactSecrets(truncPEM); got != "prefix [REDACTED_PRIVATE_KEY]" {
		t.Fatalf("truncated PEM redaction = %q", got)
	}

	// Dummy API key constructed dynamically (no literal restricted prefixes).
	dummyKey := "AI" + "za" + "DummyKeyMaterialR130_" + strings.Repeat("x", 12)
	encodedKey := "AI" + "za" + "Dummy%2dKey%5fMaterial" + strings.Repeat("z", 12)
	shortKey := "AI" + "za" + "TooShort123"
	if got := RedactSecrets("key=" + dummyKey + "&ok=1"); got != "key=[REDACTED_API_KEY]&ok=1" {
		t.Fatalf("API key redaction = %q", got)
	}
	if got := RedactSecrets("key=" + encodedKey); got != "key=[REDACTED_API_KEY]" {
		t.Fatalf("encoded API key redaction = %q", got)
	}
	if got := RedactSecrets("note=" + shortKey); got != "note="+shortKey {
		t.Fatalf("short key below threshold must stay intact, got %q", got)
	}

	// OAuth and refresh tokens (plain + percent-encoded).
	dummyOAuth := "ya" + "29.dummy_oauth_token_" + strings.Repeat("a", 12)
	encodedOAuth := "ya" + "29%2edummy%5foauth%2d" + strings.Repeat("b", 12)
	dummyRefresh := "1" + "//" + "dummyRefreshTokenR130_" + strings.Repeat("c", 10)
	encodedRefresh := "1" + "%2f%2f" + "dummyRefresh%2dR130%5f" + strings.Repeat("d", 10)
	for _, tc := range []struct {
		name string
		in   string
		want string
	}{
		{"oauth plain", "tok=" + dummyOAuth, "tok=[REDACTED_TOKEN]"},
		{"oauth encoded", "tok=" + encodedOAuth, "tok=[REDACTED_TOKEN]"},
		{"refresh plain", "rt=" + dummyRefresh, "rt=[REDACTED_TOKEN]"},
		{"refresh encoded", "rt=" + encodedRefresh, "rt=[REDACTED_TOKEN]"},
	} {
		if got := RedactSecrets(tc.in); got != tc.want {
			t.Fatalf("%s: got %q want %q", tc.name, got, tc.want)
		}
	}

	// Bearer token delimiter and encoding rules.
	dummyBearerTok := "dummyBearerPayloadR130" + strings.Repeat("Q", 10)
	if got := RedactSecrets("Authorization: Bearer " + dummyBearerTok + "=="); got != "Authorization: Bearer [REDACTED_TOKEN]" {
		t.Fatalf("bearer plain = %q", got)
	}
	if got := RedactSecrets("hdr%3aBearer%20" + dummyBearerTok + "%3d"); got != "hdr%3aBearer [REDACTED_TOKEN]" {
		t.Fatalf("bearer percent-encoded = %q", got)
	}
	if got := RedactSecrets("Bearer+" + dummyBearerTok); got != "Bearer [REDACTED_TOKEN]" {
		t.Fatalf("bearer plus-sep = %q", got)
	}
	nonDelim := "myBearer " + dummyBearerTok
	if got := RedactSecrets(nonDelim); got != nonDelim {
		t.Fatalf("non-delimited Bearer must not match, got %q", got)
	}

	// JWT plain and percent-encoded.
	seg := strings.Repeat("a", 12)
	dummyJWT := "ey" + "J" + seg + "." + seg + "." + seg
	encJWT := "ey" + "J" + seg + "%2e" + seg + "%2d1%2e" + seg + "%5f2"
	if got := RedactSecrets("jwt=" + dummyJWT); got != "jwt=[REDACTED_JWT]" {
		t.Fatalf("jwt plain = %q", got)
	}
	if got := RedactSecrets("jwt=" + encJWT); got != "jwt=[REDACTED_JWT]" {
		t.Fatalf("jwt encoded = %q", got)
	}

	// Session cookies across quoting and escaping forms.
	cookieCases := []struct {
		in   string
		want string
	}{
		{"shelfbox_session=dummyCookieVal; Path=/", "shelfbox_session=[REDACTED_SESSION]; Path=/"},
		{"shelfbox_session%3ddummyCookieVal&next=1", "shelfbox_session=[REDACTED_SESSION]&next=1"},
		{`{"cookie":"shelfbox_session=\"dummyCookieVal\"; ok"}`, `{"cookie":"shelfbox_session=[REDACTED_SESSION]; ok"}`},
		{`shelfbox_session='dummy cookie val'; HttpOnly`, `shelfbox_session=[REDACTED_SESSION]; HttpOnly`},
		{`(shelfbox_session=dummyCookieVal)`, `(shelfbox_session=[REDACTED_SESSION])`},
	}
	for _, tc := range cookieCases {
		if got := RedactSecrets(tc.in); got != tc.want {
			t.Fatalf("cookie(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestVaultHardenR130_KeyVaultAADAndFormatInvariants(t *testing.T) {
	t.Parallel()

	// NeedsReencrypt checks.
	if !NeedsReencrypt(EncPrefixV1+"abc") || !NeedsReencrypt("  "+EncPrefixV1+"abc  ") {
		t.Fatal("expected enc:v1: to need reencrypt")
	}
	for _, s := range []string{"", EncPrefixV2 + "abc", EncPrefixV3 + "abc", "plain"} {
		if NeedsReencrypt(s) {
			t.Fatalf("did not expect %q to need reencrypt", s)
		}
	}

	// ValidateGeminiKeyFormat boundaries (30..64 total chars).
	if err := ValidateGeminiKeyFormat("AI" + "za" + strings.Repeat("a", 26)); err != nil {
		t.Fatalf("30-char valid format rejected: %v", err)
	}
	if err := ValidateGeminiKeyFormat("AI" + "za" + strings.Repeat("a", 60)); err != nil {
		t.Fatalf("64-char valid format rejected: %v", err)
	}
	for _, bad := range []string{
		"AI" + "za" + strings.Repeat("a", 25),
		"AI" + "za" + strings.Repeat("a", 61),
		"AI" + "za" + strings.Repeat("a", 25) + "!",
		"XX" + "za" + strings.Repeat("a", 26),
	} {
		if err := ValidateGeminiKeyFormat(bad); err == nil {
			t.Fatalf("expected %q to fail format validation", bad)
		}
	}

	// Fingerprint boundaries and invalid UTF-8/control rejection.
	if got := Fingerprint("1234567"); got != "" {
		t.Fatalf("7-rune fingerprint = %q, want empty", got)
	}
	if got := Fingerprint("12345678"); got != "1234…5678" {
		t.Fatalf("8-rune fingerprint = %q", got)
	}
	if got := Fingerprint("αβγδεζηθ"); got != "αβγδ…εζηθ" {
		t.Fatalf("multibyte fingerprint = %q", got)
	}
	if got := Fingerprint("1234\x006789"); got != "" {
		t.Fatalf("control fingerprint = %q, want empty", got)
	}
	if got := Fingerprint("1234" + string([]byte{0xff}) + "6789"); got != "" {
		t.Fatalf("invalid utf8 fingerprint = %q, want empty", got)
	}

	// Optional vault without secret passes through plaintext.
	optVault, err := NewKeyVault("", false)
	if err != nil {
		t.Fatalf("NewKeyVault optional: %v", err)
	}
	if out, err := optVault.Encrypt("u", "p", "dummy-plain"); err != nil || out != "dummy-plain" {
		t.Fatalf("optVault.Encrypt = (%q, %v)", out, err)
	}
	if out, err := optVault.Decrypt("u", "p", "dummy-plain"); err != nil || out != "dummy-plain" {
		t.Fatalf("optVault.Decrypt = (%q, %v)", out, err)
	}

	// Required vault enforces secret, length-prefixed AAD for ':' in uid/purpose, and tamper rejection.
	if _, err := NewKeyVault("", true); err == nil {
		t.Fatal("expected required vault with empty secret to fail")
	}
	v, err := NewKeyVault("dummy-vault-master-secret-r130-0123456789", true)
	if err != nil {
		t.Fatalf("NewKeyVault required: %v", err)
	}

	ctV3, err := v.Encrypt("a:b", "c", "dummy-secret-v3")
	if err != nil || !strings.HasPrefix(ctV3, EncPrefixV3) {
		t.Fatalf("Encrypt with ':' = (%q, %v)", ctV3, err)
	}
	if pt, err := v.Decrypt("a:b", "c", ctV3); err != nil || pt != "dummy-secret-v3" {
		t.Fatalf("Decrypt v3 exact = (%q, %v)", pt, err)
	}
	if _, err := v.Decrypt("a", "b:c", ctV3); err == nil {
		t.Fatal("expected ambiguous AAD split to fail authentication")
	}

	ctV2, err := v.Encrypt("uid1", "gemini", "dummy-secret-v2")
	if err != nil || !strings.HasPrefix(ctV2, EncPrefixV2) {
		t.Fatalf("Encrypt v2 = (%q, %v)", ctV2, err)
	}
	// Corrupt base64, padding, short ciphertext, tampered byte, nil vault.
	for _, bad := range []string{
		EncPrefixV2 + "!!!invalid!!!",
		ctV2 + "=",
		EncPrefixV2 + "AAAA",
		ctV2[:len(ctV2)-1] + map[bool]string{true: "B", false: "A"}[ctV2[len(ctV2)-1] == 'A'],
	} {
		if _, err := v.Decrypt("uid1", "gemini", bad); err == nil {
			t.Fatalf("expected corrupt ciphertext %q to fail", bad)
		}
	}
	var nilVault *KeyVault
	for _, pfx := range []string{EncPrefixV1, EncPrefixV2, EncPrefixV3} {
		if _, err := nilVault.Decrypt("u", "p", pfx+"AAAA"); err == nil {
			t.Fatalf("expected nil vault to reject %s", pfx)
		}
	}
	if _, err := v.Decrypt("uid1", "gemini", "unencrypted-plain"); err == nil {
		t.Fatal("expected required vault to reject unencrypted value")
	}
}

func TestVaultHardenR130_ConcurrentVaultAndRedactRace(t *testing.T) {
	t.Parallel()

	v, err := NewKeyVault("dummy-vault-race-secret-r130-01234567890", true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}
	dummyKey := "AI" + "za" + "RaceDummyKeyR130_" + strings.Repeat("k", 14)

	const workers = 12
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			uid := "tenant-r130"
			purpose := "gemini"
			if id%2 == 0 {
				uid = "tenant:r130"
			}
			for j := 0; j < 25; j++ {
				ct, eErr := v.Encrypt(uid, purpose, dummyKey)
				if eErr != nil {
					t.Errorf("worker %d Encrypt: %v", id, eErr)
					return
				}
				pt, dErr := v.Decrypt(uid, purpose, ct)
				if dErr != nil || pt != dummyKey {
					t.Errorf("worker %d Decrypt = (%q, %v)", id, pt, dErr)
					return
				}
				if NeedsReencrypt(ct) {
					t.Errorf("worker %d fresh ct must not need reencrypt", id)
				}
				if got := RedactSecrets("err=" + dummyKey); got != "err=[REDACTED_API_KEY]" {
					t.Errorf("worker %d RedactSecrets = %q", id, got)
				}
				if fp := Fingerprint(dummyKey); !strings.Contains(fp, "…") {
					t.Errorf("worker %d Fingerprint = %q", id, fp)
				}
				if fErr := ValidateGeminiKeyFormat(dummyKey); fErr != nil {
					t.Errorf("worker %d ValidateGeminiKeyFormat: %v", id, fErr)
				}
			}
		}(i)
	}
	wg.Wait()
}

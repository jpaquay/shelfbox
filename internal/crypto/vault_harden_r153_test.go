package crypto

import (
	"crypto/sha256"
	"strings"
	"sync"
	"testing"
)

func TestVaultHardenR153_RedactPercentEncodedClosingAndAngleDelimiters(t *testing.T) {
	t.Parallel()

	dummyBearer := "dummyBearerTokR153_0123456789abcdef"
	dummySess := "dummySessValR153.0123456789abcdef"
	dummyKey := "AI" + "za" + "DummyKeyR153_0123456789abcdef012"
	pemBegin := "-----BEGIN " + "RSA PRIVATE KEY-----"
	pemEnd := "-----END " + "RSA PRIVATE KEY-----"

	cases := []struct {
		name   string
		input  string
		leaked []string
		want   string
	}{
		{
			name:   "bearer after percent-encoded hash",
			input:  "frag%23Bearer%20" + dummyBearer + "&ok=1",
			leaked: []string{dummyBearer},
			want:   "frag%23Bearer [REDACTED_TOKEN]&ok=1",
		},
		{
			name:   "bearer after percent-encoded close paren",
			input:  "fn%29Bearer+" + dummyBearer + ")",
			leaked: []string{dummyBearer},
			want:   "fn%29Bearer [REDACTED_TOKEN])",
		},
		{
			name:   "bearer after percent-encoded angle bracket lower",
			input:  "tag%3cBearer%20" + dummyBearer + "%3e",
			leaked: []string{dummyBearer},
			want:   "tag%3cBearer [REDACTED_TOKEN]%3e",
		},
		{
			name:   "bearer after percent-encoded angle bracket upper",
			input:  "tag%3CBearer%09" + dummyBearer + "%3E",
			leaked: []string{dummyBearer},
			want:   "tag%3CBearer [REDACTED_TOKEN]%3E",
		},
		{
			name:   "bearer after percent-encoded close bracket",
			input:  "arr%5dBearer%20" + dummyBearer,
			leaked: []string{dummyBearer},
			want:   "arr%5dBearer [REDACTED_TOKEN]",
		},
		{
			name:   "bearer after percent-encoded close brace",
			input:  "obj%7dBearer%20" + dummyBearer,
			leaked: []string{dummyBearer},
			want:   "obj%7dBearer [REDACTED_TOKEN]",
		},
		{
			name:   "session cookie after percent-encoded angle bracket",
			input:  "x%3cshelfbox_session%3D" + dummySess + "&ok=1",
			leaked: []string{dummySess},
			want:   "x%3cshelfbox_session=[REDACTED_SESSION]&ok=1",
		},
		{
			name:   "session cookie after percent-encoded hash",
			input:  "x%23shelfbox_session%3d" + dummySess + ";path=/",
			leaked: []string{dummySess},
			want:   "x%23shelfbox_session=[REDACTED_SESSION];path=/",
		},
		{
			name:  "alphanumeric prefix before Bearer untouched",
			input: "notBearer " + dummyBearer,
			want:  "notBearer " + dummyBearer,
		},
		{
			name:   "complete pem followed by normal text and truncated pem",
			input:  pemBegin + "\ndummy-body-1\n" + pemEnd + " safe-middle " + pemBegin + "\ndummy-body-2",
			leaked: []string{"dummy-body-1", "dummy-body-2"},
			want:   "[REDACTED_PRIVATE_KEY] safe-middle [REDACTED_PRIVATE_KEY]",
		},
		{
			name:   "dummy api key redacted",
			input:  "err=" + dummyKey + " done",
			leaked: []string{dummyKey},
			want:   "err=[REDACTED_API_KEY] done",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactSecrets(tc.input)
			if got != tc.want {
				t.Fatalf("RedactSecrets(%q) =\n  %q\nwant:\n  %q", tc.input, got, tc.want)
			}
			for _, bad := range tc.leaked {
				if strings.Contains(got, bad) {
					t.Errorf("leaked substring %q in %q", bad, got)
				}
			}
		})
	}
}

func TestVaultHardenR153_NewKeyVaultEdgeWhitespaceAndCrossPrefixTampering(t *testing.T) {
	t.Parallel()

	// Exact UTF-8 byte boundary: 15 two-byte runes (30 bytes) rejected, 16 two-byte runes (32 bytes) accepted.
	secret30 := strings.Repeat("é", 15)
	if _, err := NewKeyVault(secret30, true); err == nil {
		t.Fatal("expected 30-byte multi-byte secret to fail")
	}
	secret32 := strings.Repeat("é", 16)
	v, err := NewKeyVault(" \t\r\n"+secret32+" \t\r\n", true)
	if err != nil {
		t.Fatalf("expected 32-byte multi-byte secret padded with ASCII space to pass: %v", err)
	}

	// Edge vertical tab and form feed are NOT trimmed and must be rejected as control chars.
	for _, edge := range []string{"\x0b", "\x0c"} {
		if _, err := NewKeyVault(edge+secret32, true); err == nil {
			t.Errorf("expected leading %q rejected", edge)
		}
		if _, err := NewKeyVault(secret32+edge, true); err == nil {
			t.Errorf("expected trailing %q rejected", edge)
		}
	}

	// Trimming consistency for uid, purpose, and plaintext across v2 and v3.
	ctV2, err := v.Encrypt("  user-r153  ", "  slot-a  ", "  secret-val-r153  ")
	if err != nil || !strings.HasPrefix(ctV2, EncPrefixV2) {
		t.Fatalf("Encrypt v2 = (%q, %v)", ctV2, err)
	}
	if pt, err := v.Decrypt("user-r153", "slot-a", "  "+ctV2+"\n"); err != nil || pt != "secret-val-r153" {
		t.Fatalf("Decrypt v2 trimmed = (%q, %v)", pt, err)
	}

	// Swapping prefix enc:v2: -> enc:v3: must fail authentication (different AAD format).
	swappedV3 := EncPrefixV3 + strings.TrimPrefix(ctV2, EncPrefixV2)
	if _, err := v.Decrypt("user-r153", "slot-a", swappedV3); err == nil {
		t.Fatal("expected prefix swap v2->v3 to fail")
	}
	// Double-prefixed ciphertext rejected.
	if _, err := v.Decrypt("user-r153", "slot-a", EncPrefixV2+ctV2); err == nil {
		t.Fatal("expected double-prefixed ciphertext to fail")
	}

	ctV3, err := v.Encrypt("  org:user-r153  ", "  slot:a  ", "  secret-v3-r153  ")
	if err != nil || !strings.HasPrefix(ctV3, EncPrefixV3) {
		t.Fatalf("Encrypt v3 = (%q, %v)", ctV3, err)
	}
	if pt, err := v.Decrypt("org:user-r153", "slot:a", ctV3); err != nil || pt != "secret-v3-r153" {
		t.Fatalf("Decrypt v3 trimmed = (%q, %v)", pt, err)
	}
	swappedV2 := EncPrefixV2 + strings.TrimPrefix(ctV3, EncPrefixV3)
	if _, err := v.Decrypt("org:user-r153", "slot:a", swappedV2); err == nil {
		t.Fatal("expected prefix swap v3->v2 to fail")
	}

	// Zeroed keyV1 with initialized keyV2 still rejects enc:v1: decryption.
	vOnlyV2 := &KeyVault{
		keyV2:    sha256.Sum256([]byte("other-dummy-key-r153")),
		hasKey:   true,
		Required: true,
	}
	if _, err := vOnlyV2.Decrypt("u", "p", EncPrefixV1+"AAAA"); err == nil || !strings.Contains(err.Error(), "not initialized") {
		t.Fatalf("expected zero keyV1 rejection, got %v", err)
	}

	// Fingerprint rune-based length boundary (7 runes -> empty, 8 runes -> 4…4).
	if got := Fingerprint("αβγδεζη"); got != "" {
		t.Fatalf("Fingerprint(7 runes) = %q, want empty", got)
	}
	if got := Fingerprint("  αβγδεζηθ  "); got != "αβγδ…εζηθ" {
		t.Fatalf("Fingerprint(8 runes) = %q, want αβγδ…εζηθ", got)
	}
}

func TestVaultHardenR153_ConcurrentVaultAndPercentRedactRace(t *testing.T) {
	t.Parallel()

	v, err := NewKeyVault("dummy-vault-race-r153-secret-32b!", true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}
	dummyBearer := "dummyRaceBearerR153_0123456789abcd"
	dummySess := "dummyRaceSessR153.0123456789abcdef"

	var wg sync.WaitGroup
	errCh := make(chan error, 32)
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			uid := "u-r153"
			if id%2 == 0 {
				uid = "org:u-r153"
			}
			for i := 0; i < 15; i++ {
				ct, err := v.Encrypt(uid, "p-r153", "val-r153")
				if err != nil {
					errCh <- err
					return
				}
				if NeedsReencrypt(ct) {
					errCh <- err
					return
				}
				pt, err := v.Decrypt(uid, "p-r153", ct)
				if err != nil || pt != "val-r153" {
					errCh <- err
					return
				}
				red := RedactSecrets("x%3cBearer%20" + dummyBearer + "%23shelfbox_session%3d" + dummySess)
				if strings.Contains(red, dummyBearer) || strings.Contains(red, dummySess) {
					t.Errorf("concurrent RedactSecrets leaked secret: %q", red)
				}
				_ = Fingerprint("dummykey12345678")
				_ = ValidateGeminiKeyFormat("AI" + "za" + strings.Repeat("A", 30))
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatal(err)
		}
	}
}

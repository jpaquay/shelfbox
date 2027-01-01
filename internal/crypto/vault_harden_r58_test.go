package crypto

import (
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestVaultHardenR58_V3AADUTF8ByteLengthAndDomainSeparation(t *testing.T) {
	secret := "dummy-vault-secret-r58-at-least-32-bytes"
	v, err := NewKeyVault(secret, true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}

	// Byte length (not rune length) is encoded in lengthPrefixedAAD.
	aad := string(lengthPrefixedAAD("α:1", "β"))
	if aad != "4:α:1:2:β" {
		t.Fatalf("lengthPrefixedAAD = %q, want %q", aad, "4:α:1:2:β")
	}

	encUTF8, err := v.Encrypt("α:1", "β", "dummy-secret-r58-utf8")
	if err != nil {
		t.Fatalf("Encrypt UTF-8 v3: %v", err)
	}
	if !strings.HasPrefix(encUTF8, EncPrefixV3) {
		t.Fatalf("expected enc:v3: prefix, got %q", encUTF8)
	}
	got, err := v.Decrypt("α:1", "β", encUTF8)
	if err != nil || got != "dummy-secret-r58-utf8" {
		t.Fatalf("Decrypt UTF-8 v3 = (%q, %v)", got, err)
	}
	if _, err := v.Decrypt("α", "1:β", encUTF8); err == nil {
		t.Fatal("expected UTF-8 v3 AAD mismatch across colon boundary")
	}

	// Fresh random nonces ensure identical inputs produce distinct ciphertexts.
	c1, err := v.Encrypt("tenant-r58", "purpose-r58", "dummy-secret-r58-same")
	if err != nil {
		t.Fatalf("Encrypt c1: %v", err)
	}
	c2, err := v.Encrypt("tenant-r58", "purpose-r58", "dummy-secret-r58-same")
	if err != nil {
		t.Fatalf("Encrypt c2: %v", err)
	}
	if c1 == c2 {
		t.Fatal("expected distinct ciphertexts for repeated Encrypt calls")
	}

	// Domain separation between legacy SHA-256 v1 key and HKDF-SHA256 v2 key.
	bodyV2 := strings.TrimPrefix(c1, EncPrefixV2)
	if _, err := v.Decrypt("tenant-r58", "purpose-r58", EncPrefixV1+bodyV2); err == nil {
		t.Fatal("v2 ciphertext relabeled as v1 must fail authentication")
	}
	legacyV1 := encryptLegacyV1(t, secret, "tenant-r58", "purpose-r58", "dummy-secret-r58-v1")
	bodyV1 := strings.TrimPrefix(legacyV1, EncPrefixV1)
	if _, err := v.Decrypt("tenant-r58", "purpose-r58", EncPrefixV2+bodyV1); err == nil {
		t.Fatal("v1 ciphertext relabeled as v2 must fail authentication")
	}
	if _, err := v.Decrypt("tenant-r58", "purpose-r58", EncPrefixV3+bodyV1); err == nil {
		t.Fatal("v1 ciphertext relabeled as v3 must fail authentication")
	}
}

func TestVaultHardenR58_RedactSecretsBoundaryCases(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		leaked   []string
		expected []string
	}{
		{
			name:     "truncated encrypted private key",
			input:    "err=-----BEGIN ENCRYPTED PRIVATE KEY-----\ndummy-pem-r58-enc-fragment",
			leaked:   []string{"dummy-pem-r58-enc-fragment", "BEGIN ENCRYPTED PRIVATE KEY"},
			expected: []string{"err=[REDACTED_PRIVATE_KEY]"},
		},
		{
			name:     "truncated openssh private key",
			input:    "err=-----BEGIN OPENSSH PRIVATE KEY-----\ndummy-pem-r58-ssh-fragment",
			leaked:   []string{"dummy-pem-r58-ssh-fragment", "BEGIN OPENSSH PRIVATE KEY"},
			expected: []string{"err=[REDACTED_PRIVATE_KEY]"},
		},
		{
			name:     "crlf complete pem preserves trailing text",
			input:    "k=-----BEGIN PRIVATE KEY-----\r\ndummy-pem-r58-crlf\r\n-----END PRIVATE KEY----- ok=true",
			leaked:   []string{"dummy-pem-r58-crlf"},
			expected: []string{"k=[REDACTED_PRIVATE_KEY] ok=true"},
		},
		{
			name: "two complete pems followed by truncated pem",
			input: "a=-----BEGIN PRIVATE KEY-----\ndummy-r58-1\n-----END PRIVATE KEY----- " +
				"b=-----BEGIN RSA PRIVATE KEY-----\ndummy-r58-2\n-----END RSA PRIVATE KEY----- " +
				"c=-----BEGIN EC PRIVATE KEY-----\ndummy-r58-3",
			leaked:   []string{"dummy-r58-1", "dummy-r58-2", "dummy-r58-3", "BEGIN EC PRIVATE KEY"},
			expected: []string{"a=[REDACTED_PRIVATE_KEY] b=[REDACTED_PRIVATE_KEY] c=[REDACTED_PRIVATE_KEY]"},
		},
		{
			name:     "jwt adjacent to uppercase session cookie",
			input:    `{"auth":"eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJ1c2VyLXI1OCJ9.dummySigR58_123456","cookie":"SHELFBOX_SESSION=dummy-session-r58-val; Path=/"}`,
			leaked:   []string{"dummySigR58_123456", "dummy-session-r58-val"},
			expected: []string{"[REDACTED_JWT]", "shelfbox_session=[REDACTED_SESSION]"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactSecrets(tc.input)
			for _, l := range tc.leaked {
				if strings.Contains(got, l) {
					t.Errorf("RedactSecrets leaked %q in %q", l, got)
				}
			}
			for _, want := range tc.expected {
				if !strings.Contains(got, want) {
					t.Errorf("RedactSecrets missing %q in %q", want, got)
				}
			}
		})
	}
}

func TestVaultHardenR58_ConcurrentDomainSeparationAndRedactRace(t *testing.T) {
	secret := "dummy-vault-secret-r58-concurrent-32-bytes"
	v, err := NewKeyVault(secret, true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}
	legacy := encryptLegacyV1(t, secret, "legacy-r58", "scope-r58", "dummy-val-r58-legacy")

	const workers = 12
	const iters = 20
	var wg sync.WaitGroup
	errCh := make(chan error, workers*2)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			uid := fmt.Sprintf("α:%d", id)
			purpose := "scope:r58"
			if id%2 == 0 {
				uid = fmt.Sprintf("user-r58-%02d", id)
				purpose = "scope-r58"
			}
			plain := fmt.Sprintf("dummy-val-r58-%02d", id)

			for i := 0; i < iters; i++ {
				enc, encErr := v.Encrypt(uid, purpose, plain)
				if encErr != nil {
					errCh <- encErr
					return
				}
				if NeedsReencrypt(enc) {
					errCh <- fmt.Errorf("unexpected NeedsReencrypt=true for %q", enc)
					return
				}
				got, decErr := v.Decrypt(uid, purpose, enc)
				if decErr != nil || got != plain {
					errCh <- fmt.Errorf("Decrypt(%d,%d) = (%q, %v)", id, i, got, decErr)
					return
				}
				if legGot, legErr := v.Decrypt("legacy-r58", "scope-r58", legacy); legErr != nil || legGot != "dummy-val-r58-legacy" {
					errCh <- fmt.Errorf("legacy Decrypt(%d,%d) = (%q, %v)", id, i, legGot, legErr)
					return
				}
				if !NeedsReencrypt(legacy) {
					errCh <- fmt.Errorf("expected NeedsReencrypt=true for legacy ciphertext")
					return
				}
				redacted := RedactSecrets("err=-----BEGIN OPENSSH PRIVATE KEY-----\ndummy-r58-leak")
				if strings.Contains(redacted, "dummy-r58-leak") {
					errCh <- fmt.Errorf("RedactSecrets leaked truncated openssh key: %q", redacted)
					return
				}
				if fp := Fingerprint(plain); fp == "" {
					errCh <- fmt.Errorf("Fingerprint(%q) returned empty", plain)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}

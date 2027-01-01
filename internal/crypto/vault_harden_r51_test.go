package crypto

import (
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestVaultHardenR51_TruncatedPEMRedaction(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		leaked   []string
		wantSub  []string
		unwanted []string
	}{
		{
			name:    "standalone truncated private key",
			input:   "-----BEGIN PRIVATE KEY-----\ndummy-key-r51-partial-material",
			leaked:  []string{"dummy-key-r51-partial-material", "BEGIN PRIVATE KEY"},
			wantSub: []string{"[REDACTED_PRIVATE_KEY]"},
		},
		{
			name:    "truncated rsa private key after log prefix",
			input:   "load error: -----BEGIN RSA PRIVATE KEY-----\ndummy-key-r51-rsa-fragment",
			leaked:  []string{"dummy-key-r51-rsa-fragment", "BEGIN RSA PRIVATE KEY"},
			wantSub: []string{"load error: [REDACTED_PRIVATE_KEY]"},
		},
		{
			name:    "complete private key preserves trailing text",
			input:   "k1=-----BEGIN PRIVATE KEY-----\ndummy-key-r51-full\n-----END PRIVATE KEY----- status=ok",
			leaked:  []string{"dummy-key-r51-full"},
			wantSub: []string{"k1=[REDACTED_PRIVATE_KEY] status=ok"},
		},
		{
			name:    "complete key followed by safe text and truncated key",
			input:   "k1=-----BEGIN PRIVATE KEY-----\ndummy-key-r51-a\n-----END PRIVATE KEY----- mid=ok k2=-----BEGIN EC PRIVATE KEY-----\ndummy-key-r51-b",
			leaked:  []string{"dummy-key-r51-a", "dummy-key-r51-b", "BEGIN EC PRIVATE KEY"},
			wantSub: []string{"k1=[REDACTED_PRIVATE_KEY] mid=ok k2=[REDACTED_PRIVATE_KEY]"},
		},
		{
			name:     "non-secret text untouched",
			input:    "status=ok key=dummy-key-r51",
			wantSub:  []string{"status=ok key=dummy-key-r51"},
			unwanted: []string{"REDACTED"},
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
			for _, want := range tc.wantSub {
				if !strings.Contains(got, want) {
					t.Errorf("RedactSecrets missing %q in %q", want, got)
				}
			}
			for _, unw := range tc.unwanted {
				if strings.Contains(got, unw) {
					t.Errorf("RedactSecrets unexpectedly contained %q in %q", unw, got)
				}
			}
		})
	}
}

func TestVaultHardenR51_V3AADBoundariesAndNeedsReencrypt(t *testing.T) {
	secret := "dummy-key-r51-vault-secret-at-least-32-bytes"
	v, err := NewKeyVault(secret, true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}

	encAB, err := v.Encrypt("a:b", "c", "dummy-key-r51-ab-c")
	if err != nil {
		t.Fatalf("Encrypt(a:b, c): %v", err)
	}
	if !strings.HasPrefix(encAB, EncPrefixV3) {
		t.Fatalf("expected enc:v3: prefix, got %q", encAB)
	}
	if _, err := v.Decrypt("a", "b:c", encAB); err == nil {
		t.Fatal("expected AAD mismatch between (a:b, c) and (a, b:c)")
	}

	encLen, err := v.Encrypt("1:a", "b", "dummy-key-r51-len")
	if err != nil {
		t.Fatalf("Encrypt(1:a, b): %v", err)
	}
	if _, err := v.Decrypt("1", "a:b", encLen); err == nil {
		t.Fatal("expected AAD mismatch between (1:a, b) and (1, a:b)")
	}

	encEmptyU, err := v.Encrypt("", "purpose:r51", "dummy-key-r51-empty-u")
	if err != nil {
		t.Fatalf("Encrypt empty uid: %v", err)
	}
	if got, err := v.Decrypt("   ", "  purpose:r51  ", "  "+encEmptyU+"  "); err != nil || got != "dummy-key-r51-empty-u" {
		t.Fatalf("Decrypt trimmed empty uid got (%q, %v)", got, err)
	}
	if _, err := v.Decrypt("purpose:r51", "", encEmptyU); err == nil {
		t.Fatal("expected AAD mismatch when uid and purpose are swapped")
	}

	legacy := encryptLegacyV1(t, secret, "user-r51", "purpose-r51", "dummy-key-r51-v1")
	if !NeedsReencrypt(legacy) || !NeedsReencrypt("  "+legacy+"  ") {
		t.Fatal("expected NeedsReencrypt=true for enc:v1: with or without whitespace")
	}
	for _, nonV1 := range []string{"", "   ", "dummy-key-r51", encAB, encEmptyU} {
		if NeedsReencrypt(nonV1) {
			t.Errorf("expected NeedsReencrypt=false for %q", nonV1)
		}
	}
}

func TestVaultHardenR51_ConcurrentMixedOpsRace(t *testing.T) {
	secret := "dummy-key-r51-concurrent-vault-secret-32b"
	v, err := NewKeyVault(secret, true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}
	legacy := encryptLegacyV1(t, secret, "legacy-r51", "scope-r51", "dummy-key-r51-legacy")

	const workers = 16
	const iters = 25
	var wg sync.WaitGroup
	errCh := make(chan error, workers*2)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			uid := fmt.Sprintf("tenant:%d:user", id)
			purpose := "scope:r51"
			if id%2 == 0 {
				uid = fmt.Sprintf("user-r51-%02d", id)
				purpose = "scope-r51"
			}
			plain := fmt.Sprintf("dummy-key-r51-%02d", id)

			for i := 0; i < iters; i++ {
				enc, encErr := v.Encrypt(uid, purpose, plain)
				if encErr != nil {
					errCh <- encErr
					return
				}
				got, decErr := v.Decrypt(uid, purpose, "  "+enc+"  ")
				if decErr != nil || got != plain {
					errCh <- fmt.Errorf("Decrypt(%d,%d): got=(%q,%v) want=%q", id, i, got, decErr, plain)
					return
				}
				if legGot, legErr := v.Decrypt("legacy-r51", "scope-r51", legacy); legErr != nil || legGot != "dummy-key-r51-legacy" {
					errCh <- fmt.Errorf("legacy Decrypt(%d,%d): got=(%q,%v)", id, i, legGot, legErr)
					return
				}
				redacted := RedactSecrets("err=-----BEGIN PRIVATE KEY-----\ndummy-key-r51-trunc")
				if strings.Contains(redacted, "dummy-key-r51-trunc") {
					errCh <- fmt.Errorf("truncated PEM leaked: %q", redacted)
					return
				}
				if fp := Fingerprint(plain); fp == "" {
					errCh <- fmt.Errorf("Fingerprint(%q) returned empty", plain)
					return
				}
				if err := ValidateGeminiKeyFormat("dummy-key-r51"); err == nil {
					errCh <- fmt.Errorf("expected ValidateGeminiKeyFormat to reject dummy-key-r51")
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

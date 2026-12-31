package crypto

import (
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func BenchmarkKeyVaultEncrypt(b *testing.B) {
	vault, err := NewKeyVault(strings.Repeat("k", 32), true)
	if err != nil {
		b.Fatalf("NewKeyVault: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, err := vault.Encrypt("user-bench", "gemini_api_key", "AIzaSyBenchTestKey1234567890abcdef")
		if err != nil {
			b.Fatalf("Encrypt: %v", err)
		}
	}
}

func BenchmarkKeyVaultDecrypt(b *testing.B) {
	vault, err := NewKeyVault(strings.Repeat("k", 32), true)
	if err != nil {
		b.Fatalf("NewKeyVault: %v", err)
	}
	ct, err := vault.Encrypt("user-bench", "gemini_api_key", "AIzaSyBenchTestKey1234567890abcdef")
	if err != nil {
		b.Fatalf("Encrypt: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, err := vault.Decrypt("user-bench", "gemini_api_key", ct)
		if err != nil {
			b.Fatalf("Decrypt: %v", err)
		}
	}
}

func BenchmarkRedactSecrets(b *testing.B) {
	msg := "failed API request for key=AIzaSyD1234567890abcdefghijklmnopqr and token=ya29.a0AfH6SMBxYz1234567890abcdef"
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = RedactSecrets(msg)
	}
}

func TestCryptoErrorPathAndRaceCoverage(t *testing.T) {
	vault, err := NewKeyVault(strings.Repeat("k", 32), true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}

	// Nil receiver tests
	var nilVault *KeyVault
	if got, err := nilVault.Encrypt("u", "p", "secret"); err != nil || got != "secret" {
		t.Fatalf("expected nil vault encrypt passthrough, got got=%q err=%v", got, err)
	}
	if got, err := nilVault.Decrypt("u", "p", "secret"); err != nil || got != "secret" {
		t.Fatalf("expected nil vault decrypt passthrough, got got=%q err=%v", got, err)
	}

	// Invalid / malformed ciphertext decrypt paths
	invalidCases := []string{
		"enc:v2:not-valid-base64!!!",
		"enc:v2:too-short",
		"enc:v99:unknown-version",
		"plain-without-prefix",
	}
	for _, tc := range invalidCases {
		if _, err := vault.Decrypt("u", "p", tc); err == nil {
			t.Fatalf("expected error for invalid ciphertext %q", tc)
		}
	}

	// Concurrent race tests
	var wg sync.WaitGroup
	var failCount atomic.Int64
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			uid := "user-concurrent"
			key := "AIzaSyTestKeyForRace1234567890"
			ct, err := vault.Encrypt(uid, "gemini", key)
			if err != nil {
				failCount.Add(1)
				return
			}
			pt, err := vault.Decrypt(uid, "gemini", ct)
			if err != nil || pt != key {
				failCount.Add(1)
				return
			}
			_ = RedactSecrets("Error with key AIzaSyTestKeyForRace1234567890 and jwt eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIiwibmFtZSI6IkpvaG4gRG9lIiwiaWF0IjoxNTE2MjM5MDIyfQ.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c")
		}(i)
	}
	wg.Wait()
	if failCount.Load() > 0 {
		t.Fatalf("encountered %d failures during concurrent crypto operations", failCount.Load())
	}
}

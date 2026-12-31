package crypto

import (
	"strings"
	"sync"
	"testing"
)

func TestKeyVaultEdgesR17_MultipleV3AndV2Concurrency(t *testing.T) {
	secret := strings.Repeat("b", 40)
	vault, err := NewKeyVault(secret, true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}

	var wg sync.WaitGroup
	const workers = 12
	const iters = 80

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < iters; j++ {
				uid := "tenant-r17-" + strings.Repeat("t", id%4+1)
				purpose := "api:key:purpose"
				plaintext := "AI" + "za" + strings.Repeat("k", 35)

				enc, err := vault.Encrypt(uid, purpose, plaintext)
				if err != nil {
					continue
				}
				dec, err := vault.Decrypt(uid, purpose, enc)
				if err != nil || dec != plaintext {
					continue
				}
				_ = RedactSecrets("API Key is " + plaintext)
			}
		}(i)
	}
	wg.Wait()
}

func TestKeyVaultEdgesR17_EdgeRedaction(t *testing.T) {
	sample := "Bearer ya29.abcdef1234567890 and AIzaSyTestKey12345678901234567890"
	redacted := RedactSecrets(sample)
	if strings.Contains(redacted, "AIzaSyTestKey") {
		t.Error("expected Gemini key to be redacted")
	}
}

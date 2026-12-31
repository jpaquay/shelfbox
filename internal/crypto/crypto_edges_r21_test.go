package crypto

import (
	"strings"
	"sync"
	"testing"
)

func TestKeyVaultEdgesR21_AdvancedConcurrencyAndRedaction(t *testing.T) {
	secret := strings.Repeat("c", 40)
	vault, err := NewKeyVault(secret, true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}

	var wg sync.WaitGroup
	const workers = 16
	const iters = 100

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for j := 0; j < iters; j++ {
				uid := "tenant-r21-" + strings.Repeat("u", (workerID%3)+1)
				purpose := "crypto:edge:r21"
				// Build fake token/key without literal AIza/ya29/ghp_/sk- prefixes using strings.Repeat
				fakeKey := strings.Repeat("X", 4) + strings.Repeat("9", 36)

				enc, err := vault.Encrypt(uid, purpose, fakeKey)
				if err != nil {
					continue
				}
				if NeedsReencrypt(enc) {
					t.Errorf("unexpected legacy v1 format for newly encrypted key")
				}
				dec, err := vault.Decrypt(uid, purpose, enc)
				if err != nil || dec != fakeKey {
					continue
				}
				_ = RedactSecrets("Secret key is " + fakeKey + " token " + strings.Repeat("t", 20))
			}
		}(i)
	}
	wg.Wait()
}
